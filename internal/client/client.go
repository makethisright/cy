// Package client talks to the cradle daemon over its unix socket.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/makethisright/cradle/internal/api"
)

var baseURL = &url.URL{Scheme: "http", Host: "cradle", Path: "/"}

type Client struct {
	socket string
	http   *http.Client
}

func New(socket string) *Client {
	return &Client{
		socket: socket,
		http: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		}},
	}
}

// WithTimeout is c with a limit on each whole request, for callers that
// mustn't hang on a stuck daemon. Not for exec and console streams.
func (c *Client) WithTimeout(d time.Duration) *Client {
	h := *c.http
	h.Timeout = d
	return &Client{socket: c.socket, http: &h}
}

// url resolves ref, an escaped path with an optional query, against the
// daemon's base URL. ref must not contain a scheme, host or userinfo.
func (c *Client) url(ref string) (*url.URL, error) {
	r, err := url.Parse(ref)
	if err != nil {
		return nil, err
	}
	if r.Scheme != "" || r.Host != "" || r.User != nil {
		return nil, fmt.Errorf("client: %q is not a path", ref)
	}
	u := baseURL.JoinPath(r.EscapedPath())
	u.RawQuery = r.RawQuery
	return u, nil
}

// Do sends in (if non-nil) as JSON and decodes the reply into out (if non-nil).
func (c *Client) Do(method, path string, in, out any) error {
	body, err := jsonBody(in)
	if err != nil {
		return err
	}
	r, err := c.Stream(method, path, body)
	if err != nil {
		return err
	}
	defer r.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(r).Decode(out)
}

// Stream sends body (if non-nil) as it is and returns the reply's body.
func (c *Client) Stream(method, path string, body io.Reader) (io.ReadCloser, error) {
	req, err := c.newRequest(method, path, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, apiError(resp)
	}
	return resp.Body, nil
}

// Exec runs args in the box with the local terminal attached.
func (c *Client) Exec(name string, args []string, root bool) error {
	req := api.Exec{Args: args, Root: root}
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		if w, h, err := term.GetSize(fd); err == nil {
			req.Cols, req.Rows = uint16(w), uint16(h)
		}
		req.Term = os.Getenv("TERM")
	}
	conn, br, err := c.upgrade("/v1/boxes/"+url.PathEscape(name)+"/exec", api.ExecUpgrade, req)
	if err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	defer conn.Close()
	defer rawTerminal()()
	go io.Copy(conn, os.Stdin)
	_, err = io.Copy(os.Stdout, br) // ends when the command exits
	return err
}

// detachKey is Ctrl-], as in telnet. ~. at line start also detaches.
const detachKey = 0x1d

// Console attaches the local terminal to the box's console until detach.
func (c *Client) Console(name string) error {
	conn, br, err := c.upgrade("/v1/boxes/"+url.PathEscape(name)+"/console", api.ConsoleUpgrade, nil)
	if err != nil {
		return fmt.Errorf("console: %w", err)
	}
	defer conn.Close()
	fmt.Fprintf(os.Stderr, "attached to %s's console; Ctrl-] or Enter ~ . detaches\n", name)
	defer rawTerminal()()

	detached := make(chan struct{})
	go func() {
		p := make([]byte, 1024)
		esc := escaper{lineStart: true}
		for {
			n, err := os.Stdin.Read(p)
			out, detach := esc.filter(p[:n])
			if _, werr := conn.Write(out); detach {
				close(detached)
				conn.Close()
				return
			} else if err != nil || werr != nil {
				return
			}
		}
	}()
	_, err = io.Copy(os.Stdout, br)
	select {
	case <-detached:
		return nil
	default:
		return err
	}
}

type escaper struct {
	lineStart bool // last byte ended a line
	tilde     bool // holding ~ typed at line start
}

func (e *escaper) filter(in []byte) (out []byte, detach bool) {
	for _, b := range in {
		switch {
		case b == detachKey:
			return out, true
		case e.tilde:
			e.tilde = false
			if b == '.' {
				return out, true
			}
			if b != '~' {
				out = append(out, '~')
			}
		case e.lineStart && b == '~':
			e.tilde = true
			continue
		}
		out = append(out, b)
		e.lineStart = b == '\r' || b == '\n'
	}
	return out, false
}

func rawTerminal() func() {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return func() {}
	}
	old, err := term.MakeRaw(fd)
	if err != nil {
		return func() {}
	}
	return func() { term.Restore(fd, old) }
}

// upgrade POSTs in (if non-nil) to path asking to switch to token, and
// returns the raw connection once the daemon answers 101.
func (c *Client) upgrade(path, token string, in any) (net.Conn, *bufio.Reader, error) {
	body, err := jsonBody(in)
	if err != nil {
		return nil, nil, err
	}
	req, err := c.newRequest("POST", path, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", token)

	conn, err := net.Dial("unix", c.socket)
	if err != nil {
		return nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	if err := req.Write(conn); err != nil {
		return nil, nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, nil, apiError(resp)
	}
	ok = true
	return conn, br, nil
}

func (c *Client) newRequest(method, path string, body io.Reader) (*http.Request, error) {
	u, err := c.url(path)
	if err != nil {
		return nil, err
	}
	return http.NewRequest(method, u.String(), body)
}

func jsonBody(v any) (io.Reader, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(b), nil
}

// apiError is the error a failed response carries, or its status.
func apiError(resp *http.Response) error {
	var e api.Error
	if json.NewDecoder(resp.Body).Decode(&e) != nil || e.Error == "" {
		return errors.New(resp.Status)
	}
	return errors.New(e.Error)
}
