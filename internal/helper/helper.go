// Package helper is how a tenant's resolver, which has no privileges, asks
// the processes that do to change something for it (see packages mapping
// and egress). A request is one line on a Unix socket, and its answer one
// line that is empty, or says what went wrong.
package helper

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	maxRequest = 1 << 20 // more than a DNS message of 64 KiB can turn into
	maxAnswer  = 512
	timeout    = 5 * time.Second
)

// Serve lets handle carry out the requests on l's connections, until l is
// closed.
func Serve(l net.Listener, handle func(request string) error) error {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		} else if err != nil {
			return err
		}
		go serve(c, handle)
	}
}

func serve(c net.Conn, handle func(string) error) {
	defer c.Close()
	in := bufio.NewScanner(c)
	in.Buffer(nil, maxRequest)
	for in.Scan() {
		answer := ""
		if err := handle(in.Text()); err != nil {
			answer = strings.ReplaceAll(err.Error(), "\n", " ")
			answer = answer[:min(len(answer), maxAnswer/2)]
		}
		if _, err := c.Write([]byte(answer + "\n")); err != nil {
			return
		}
	}
}

// ErrLost means the connection to the helper is gone, and that every later
// call fails too.
var ErrLost = errors.New("lost the helper")

// Client sends requests on a connection to a helper.
type Client struct {
	mu sync.Mutex
	c  net.Conn
	r  *bufio.Reader
}

// NewClient uses c, which nothing else may use.
func NewClient(c net.Conn) *Client {
	return &Client{c: c, r: bufio.NewReaderSize(c, maxAnswer)}
}

// Call sends request, which must not contain a newline, and returns what
// went wrong. After an error of the connection itself, it gives up on it
// (ErrLost): an answer could belong to an earlier request.
func (c *Client) Call(request string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.c.SetDeadline(time.Now().Add(timeout))
	_, err := fmt.Fprintf(c.c, "%s\n", request)
	var answer string
	if err == nil {
		answer, err = c.r.ReadString('\n')
	}
	if err != nil {
		c.c.Close()
		return fmt.Errorf("%w: %w", ErrLost, err)
	}
	if answer = strings.TrimSpace(answer); answer != "" {
		return errors.New(answer)
	}
	return nil
}
