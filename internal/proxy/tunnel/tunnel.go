// Package tunnel carries a link (see package link) between two hosts: a yamux
// session over TLS 1.3 with post-quantum keys, in which both sides know the
// other's key. Connect gives the side of the source a listener, and Server
// gives the proxy a dial function.
package tunnel

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	handshakeTimeout = 15 * time.Second
	maxBackoff       = 30 * time.Second
)

func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 4 << 20
	cfg.KeepAliveInterval = 10 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

// stream is a connection in a session.
type stream struct {
	*yamux.Stream
	session *yamux.Session
}

// Read doesn't take the end of the session for that of the data.
func (s stream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if err == io.EOF && s.session.IsClosed() {
		err = net.ErrClosed
	}
	return n, err
}

// CloseWrite is what yamux does on Close: the other side can still send.
func (s stream) CloseWrite() error { return s.Stream.Close() }

// Close also ends a Read that waits.
func (s stream) Close() error {
	s.SetReadDeadline(time.Now())
	return s.Stream.Close()
}

// Server has the sessions of the peers that connected to it.
type Server struct {
	id    *Identity
	peers map[string][32]byte

	mu       sync.Mutex
	sessions map[string][]*yamux.Session // by peer
	next     map[string]int              // the session to use next, by peer
}

// NewServer returns a Server for peers, by name.
func NewServer(id *Identity, peers map[string][32]byte) *Server {
	return &Server{id: id, peers: peers, sessions: map[string][]*yamux.Session{}, next: map[string]int{}}
}

// Serve lets peers connect to ln until ctx ends.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	cfg := serverTLS(s.id, s.peers)
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil { // such as for lack of file descriptors
			slog.Error("accepting a relay", "error", err)
			time.Sleep(time.Second)
			continue
		}
		go func() {
			defer c.Close()
			if err := s.serve(ctx, tls.Server(c, cfg)); err != nil {
				slog.Warn("tunnel ended", "remote", c.RemoteAddr(), "error", err)
			}
		}()
	}
}

func (s *Server) serve(ctx context.Context, c *tls.Conn) error {
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := c.HandshakeContext(hctx); err != nil {
		return err
	}
	if c.ConnectionState().NegotiatedProtocol != ALPN {
		return errors.New("the peer doesn't speak " + ALPN)
	}
	peer, ok := peerName(c, s.peers)
	if !ok {
		return errors.New("unknown peer")
	}
	sess, err := yamux.Server(c, yamuxConfig())
	if err != nil {
		return err
	}
	defer sess.Close()
	s.mu.Lock()
	s.sessions[peer] = append(s.sessions[peer], sess)
	s.mu.Unlock()
	slog.Info("tunnel connected", "peer", peer, "remote", c.RemoteAddr())
	select {
	case <-sess.CloseChan():
	case <-ctx.Done():
	}
	s.mu.Lock()
	s.sessions[peer] = slices.DeleteFunc(s.sessions[peer], func(o *yamux.Session) bool { return o == sess })
	s.mu.Unlock()
	return fmt.Errorf("peer %s disconnected", peer)
}

// Dial opens a stream to peer, in any of its sessions.
func (s *Server) Dial(ctx context.Context, peer string) (net.Conn, error) {
	s.mu.Lock()
	sessions := slices.Clone(s.sessions[peer])
	s.next[peer]++
	next := s.next[peer]
	s.mu.Unlock()
	err := fmt.Errorf("peer %s isn't connected", peer)
	for i := range sessions {
		var c net.Conn
		if c, err = open(ctx, sessions[(next+i)%len(sessions)]); err == nil {
			return c, nil
		}
	}
	return nil, err
}

// open opens a stream, which yamux may block on, until ctx ends.
func open(ctx context.Context, sess *yamux.Session) (net.Conn, error) {
	type result struct {
		s   *yamux.Stream
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := sess.OpenStream()
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}
		return stream{r.s, sess}, nil
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil {
				r.s.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// Connect keeps n sessions to the Server at addr, which has pin, until the
// listener that it returns is closed. The listener takes the streams that the
// Server opens.
func Connect(id *Identity, addr string, pin [32]byte, n int) net.Listener {
	ctx, cancel := context.WithCancel(context.Background())
	l := &listener{addr: addr, ctx: ctx, cancel: cancel, streams: make(chan net.Conn)}
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: handshakeTimeout, KeepAlive: 30 * time.Second},
		Config:    clientTLS(id, pin),
	}
	for range n {
		go l.keep(d)
	}
	return l
}

type listener struct {
	addr    string
	ctx     context.Context
	cancel  context.CancelFunc
	streams chan net.Conn
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.streams:
		return c, nil
	case <-l.ctx.Done():
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error   { l.cancel(); return nil }
func (l *listener) Addr() net.Addr { return addr(l.addr) }

type addr string

func (addr) Network() string  { return "tunnel" }
func (a addr) String() string { return string(a) }

// keep connects again whenever the session ends.
func (l *listener) keep(d *tls.Dialer) {
	backoff := time.Second
	for {
		start := time.Now()
		err := l.session(d)
		if l.ctx.Err() != nil {
			return
		}
		if time.Since(start) > maxBackoff {
			backoff = time.Second
		}
		wait := time.Duration(float64(backoff) * (0.75 + 0.5*rand.Float64()))
		slog.Warn("tunnel ended", "server", l.addr, "error", err, "retry_in", wait.Round(time.Millisecond))
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(wait):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (l *listener) session(d *tls.Dialer) error {
	ctx, cancel := context.WithTimeout(l.ctx, handshakeTimeout)
	defer cancel()
	c, err := d.DialContext(ctx, "tcp", l.addr)
	if err != nil {
		return err
	}
	sess, err := yamux.Client(c, yamuxConfig())
	if err != nil {
		c.Close()
		return err
	}
	defer sess.Close()
	defer context.AfterFunc(l.ctx, func() { sess.Close() })()
	slog.Info("tunnel connected", "server", l.addr)
	for {
		s, err := sess.AcceptStream()
		if err != nil {
			return err
		}
		select {
		case l.streams <- stream{s, sess}:
		case <-l.ctx.Done():
			s.Close()
			return l.ctx.Err()
		}
	}
}
