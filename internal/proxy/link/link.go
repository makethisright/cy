// Package link connects a proxy to what it serves. The proxy runs without
// privileges and on no box's network, so it asks a Source for everything about
// boxes, and for each connection to one.
//
// Each connection of a link is for one request, which is a line of JSON. The
// answer starts with a line, "OK" or "ERR <reason>":
//
//	{"op":"state"}               then the State, as JSON
//	{"op":"dial","port":{...}}   then the connection to the port
//	{"op":"pages","who":[...]}   then the connection to the pages
//
// Over a Unix socket, the connection is passed along (SCM_RIGHTS), so that the
// side of the source doesn't carry the traffic. Otherwise, its data follows.
package link

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/proxy/auth"
)

// Source is what a proxy serves on one root domain.
type Source interface {
	State(ctx context.Context) (State, error)
	// Dial connects to a port that State had. It fails if the port's number
	// changed since, or if it was public and no longer is.
	Dial(ctx context.Context, p Port) (net.Conn, error)
	// Pages is a connection for one HTTP request of who to the pages, if
	// State has them. It answers 403 if none of them may see a page.
	Pages(ctx context.Context, who []auth.Identity) (net.Conn, error)
}

// State is everything that a proxy knows of its source.
type State struct {
	Ports  []Port       `json:"ports"`
	Grants []auth.Grant `json:"grants"` // those that open ports
	Tokens []Token      `json:"tokens"`
	Pages  bool         `json:"pages,omitempty"` // it has pages on the root domain
}

// Port is an exposed port of a box.
type Port struct {
	Tenant string `json:"tenant"`
	Box    string `json:"box"` // its full name
	Name   string `json:"name"`
	Number uint16 `json:"number"`
	Public bool   `json:"public,omitempty"` // needs no grant
}

// Token is what a proxy knows of a token that works.
type Token struct {
	ID      string    `json:"id"`               // of whoever has it (see token.Identity)
	Expires time.Time `json:"expires,omitzero"` // zero: never
}

const (
	timeout    = 30 * time.Second // for the answer
	lastAnswer = 5 * time.Minute  // for the rest once one side of a connection has ended; yamux's own limit
	retryAfter = time.Second      // a failed Accept, such as for lack of file descriptors
	maxRequest = 64 << 10
	maxState   = 64 << 20
)

type request struct {
	Op   string          `json:"op"`
	Port *Port           `json:"port,omitempty"`
	Who  []auth.Identity `json:"who,omitempty"`
}

// Serve answers for src on every connection of ln, until that is closed.
func Serve(ln net.Listener, src Source) error {
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil {
			slog.Error("accepting a proxy", "error", err)
			time.Sleep(retryAfter)
			continue
		}
		go func() {
			defer c.Close()
			if err := answer(c, src); err != nil {
				slog.Warn("answering a proxy", "error", err)
			}
		}()
	}
}

func answer(c net.Conn, src Source) error {
	c.SetDeadline(time.Now().Add(timeout))
	line, err := bufio.NewReader(io.LimitReader(c, maxRequest)).ReadBytes('\n')
	if err != nil {
		return err
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var conn net.Conn
	switch {
	case req.Op == "state":
		st, err := src.State(ctx)
		if err != nil {
			return refuse(c, err)
		}
		if _, err := io.WriteString(c, "OK\n"); err != nil {
			return err
		}
		return json.NewEncoder(c).Encode(st)
	case req.Op == "dial" && req.Port != nil:
		conn, err = src.Dial(ctx, *req.Port)
	case req.Op == "pages":
		conn, err = src.Pages(ctx, req.Who)
	default:
		err = fmt.Errorf("unknown request %q", req.Op)
	}
	if err != nil {
		return refuse(c, err)
	}
	defer conn.Close()
	return hand(c, conn)
}

func refuse(c net.Conn, err error) error {
	fmt.Fprintf(c, "ERR %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
	return err
}

// hand gives conn to the other side of c.
func hand(c, conn net.Conn) error {
	u, ok := c.(*net.UnixConn)
	filer, isFile := conn.(interface{ File() (*os.File, error) })
	if ok && isFile {
		f, err := filer.File()
		if err != nil {
			return refuse(c, err)
		}
		defer f.Close()
		_, _, err = u.WriteMsgUnix([]byte("OK\n"), unix.UnixRights(int(f.Fd())), nil)
		return err
	}
	if _, err := io.WriteString(c, "OK\n"); err != nil {
		return err
	}
	c.SetDeadline(time.Time{})
	join(c, conn)
	return nil
}

// join copies between a and b until both have sent everything, or one breaks.
func join(a, b net.Conn) {
	send := func(to, from net.Conn) {
		if _, err := io.Copy(to, from); err != nil {
			a.Close()
			b.Close()
		} else if h, ok := to.(interface{ CloseWrite() error }); ok {
			h.CloseWrite()
			// If from is gone altogether, to may never notice.
			to.SetReadDeadline(time.Now().Add(lastAnswer))
		} else {
			to.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { send(a, b) })
	wg.Go(func() { send(b, a) })
	wg.Wait()
}

// NewClient is a Source that asks over connections from dial.
func NewClient(dial func(context.Context) (net.Conn, error)) Source { return client{dial} }

type client struct {
	dial func(context.Context) (net.Conn, error)
}

func (c client) State(ctx context.Context) (State, error) {
	var st State
	_, err := c.ask(ctx, request{Op: "state"}, &st)
	return st, err
}

func (c client) Dial(ctx context.Context, p Port) (net.Conn, error) {
	return c.ask(ctx, request{Op: "dial", Port: &p}, nil)
}

func (c client) Pages(ctx context.Context, who []auth.Identity) (net.Conn, error) {
	return c.ask(ctx, request{Op: "pages", Who: who}, nil)
}

// ask sends req. It decodes the answer into st, if that is set, or returns the
// connection that is the answer.
func (c client) ask(ctx context.Context, req request, st *State) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	var passed net.Conn
	if err = json.NewEncoder(conn).Encode(req); err == nil {
		passed, err = status(conn)
	}
	if err == nil && st != nil {
		err = json.NewDecoder(io.LimitReader(conn, maxState)).Decode(st)
	}
	if !stop() {
		err = ctx.Err()
	}
	switch {
	case err != nil:
		conn.Close()
		if passed != nil {
			passed.Close()
		}
		return nil, err
	case passed != nil || st != nil:
		conn.Close()
		return passed, nil
	}
	return conn, nil
}

// status reads the first line of an answer and nothing after it, and the
// connection that is passed with it, if any.
func status(c net.Conn) (passed net.Conn, err error) {
	defer func() {
		if err != nil && passed != nil {
			passed.Close()
			passed = nil
		}
	}()
	var line []byte
	b := make([]byte, 1)
	for len(line) < 4<<10 {
		if u, ok := c.(*net.UnixConn); ok && len(line) == 0 {
			passed, err = readPassed(u, b)
		} else {
			_, err = io.ReadFull(c, b)
		}
		if err != nil {
			return passed, err
		}
		if b[0] != '\n' {
			line = append(line, b[0])
			continue
		}
		if reason, ok := strings.CutPrefix(string(line), "ERR "); ok {
			return passed, errors.New(reason)
		}
		if string(line) != "OK" {
			return passed, fmt.Errorf("unexpected answer %q", line)
		}
		return passed, nil
	}
	return passed, errors.New("the answer has no end")
}

// readPassed reads b, and the connection that comes with it.
func readPassed(u *net.UnixConn, b []byte) (net.Conn, error) {
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := u.ReadMsgUnix(b, oob)
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		return nil, errors.Join(errors.New("unexpected control message"), err)
	}
	f := os.NewFile(uintptr(fds[0]), "passed")
	defer f.Close()
	return net.FileConn(f) // its own copy of the fd
}
