package edge

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/makethisright/cy/internal/proxy"
)

// StaleAfter is how long a peer's last state snapshot is trusted without a
// fresh update, matching proxy.Server's 15s revocation window.
const StaleAfter = 15 * time.Second

type streamRequest struct {
	Op   string `json:"op"`
	Host string `json:"host,omitempty"`
	Port uint16 `json:"port,omitempty"`
}

// StateAck is sent by the edge server back to the connector over the control
// stream with the edge root domain and any VPS-assigned hostnames.
type StateAck struct {
	Domain string            `json:"domain"`
	Hosts  map[string]string `json:"hosts,omitempty"` // "<box>/<port>" -> assigned hostname
}

func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = 4 << 20
	cfg.KeepAliveInterval = 10 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

type peerState struct {
	sessions []*yamux.Session
	next     atomic.Uint64
	hosts    map[string]proxy.HostRecord
	grants   []proxy.Grant
	fresh    time.Time
}

// TunnelBackend implements proxy.Backend on the edge server (VPS) by
// accepting reversed-role yamux sessions from internal connectors.
type TunnelBackend struct {
	Domain   string
	Alloc    *Allocator
	OnChange func() // optional callback when a peer updates state or disconnects

	mu        sync.RWMutex
	peers     map[string]*peerState
	hostOwner map[string]string // lowercased hostname -> peer name
}

// NewTunnelBackend creates a TunnelBackend serving domain.
func NewTunnelBackend(domain string) *TunnelBackend {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	return &TunnelBackend{
		Domain:    domain,
		Alloc:     NewAllocator(domain),
		peers:     map[string]*peerState{},
		hostOwner: map[string]string{},
	}
}

// ReserveLocal informs the allocator of hosts owned by a local proxy on a
// combined node so tunneled hosts never collide with local boxes.
func (b *TunnelBackend) ReserveLocal(hosts map[string]proxy.HostRecord) {
	b.Alloc.ReserveLocal(hosts)
}

// Accept takes ownership of an authenticated tunnel connection from peer,
// runs yamux.Client over it, and serves its control stream until closed or
// ctx is cancelled.
func (b *TunnelBackend) Accept(ctx context.Context, conn net.Conn, peer string) error {
	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return fmt.Errorf("yamux client: %w", err)
	}
	defer sess.Close()

	b.addSession(peer, sess)
	defer b.removeSession(peer, sess)

	// Cancel session when ctx ends.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			sess.Close()
		case <-done:
		}
	}()

	stream, err := sess.OpenStream()
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	defer stream.Close()

	if err := json.NewEncoder(stream).Encode(streamRequest{Op: "state"}); err != nil {
		return fmt.Errorf("send state op: %w", err)
	}
	// Send initial ack with Domain immediately so a newly connected peer can
	// attach its local daemon endpoint and start reporting edge-exposed ports.
	enc := json.NewEncoder(stream)
	if err := enc.Encode(StateAck{Domain: b.Domain}); err != nil {
		return fmt.Errorf("send initial ack: %w", err)
	}

	var lastAssigned map[string]string
	dec := json.NewDecoder(stream)
	for {
		var st proxy.State
		if err := dec.Decode(&st); err != nil {
			if errors.Is(err, io.EOF) || ctx.Err() != nil {
				return nil
			}
			return err
		}
		assigned, hosts := b.Alloc.Sync(peer, st.Hosts)
		b.updatePeer(peer, hosts, st.Grants)
		if !maps.Equal(assigned, lastAssigned) {
			if err := enc.Encode(StateAck{Domain: b.Domain, Hosts: assigned}); err != nil {
				return err
			}
			lastAssigned = assigned
		}
		if b.OnChange != nil {
			b.OnChange()
		}
	}
}

func (b *TunnelBackend) addSession(peer string, sess *yamux.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ps := b.peers[peer]
	if ps == nil {
		ps = &peerState{}
		b.peers[peer] = ps
	}
	ps.sessions = append(ps.sessions, sess)
}

func (b *TunnelBackend) removeSession(peer string, sess *yamux.Session) {
	b.mu.Lock()
	ps := b.peers[peer]
	empty := false
	if ps != nil {
		ps.sessions = slices.DeleteFunc(ps.sessions, func(s *yamux.Session) bool { return s == sess })
		if len(ps.sessions) == 0 {
			empty = true
		}
	}
	b.mu.Unlock()
	if empty {
		b.Alloc.PeerDisconnected(peer)
		if b.OnChange != nil {
			b.OnChange()
		}
	}
}

func (b *TunnelBackend) updatePeer(peer string, hosts map[string]proxy.HostRecord, grants []proxy.Grant) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ps := b.peers[peer]
	if ps == nil {
		ps = &peerState{}
		b.peers[peer] = ps
	}
	for h := range ps.hosts {
		if b.hostOwner[h] == peer {
			delete(b.hostOwner, h)
		}
	}
	ps.hosts = hosts
	ps.grants = grants
	ps.fresh = time.Now()
	for h := range hosts {
		b.hostOwner[h] = peer
	}
}

// State implements proxy.Backend, returning all non-stale hosts and grants
// across connected peers.
func (b *TunnelBackend) State(_ context.Context) (proxy.State, error) {
	b.Alloc.Sweep()
	b.mu.RLock()
	defer b.mu.RUnlock()
	now := time.Now()
	st := proxy.State{Hosts: map[string]proxy.HostRecord{}}
	for _, ps := range b.peers {
		if ps.fresh.IsZero() || now.Sub(ps.fresh) > StaleAfter {
			continue
		}
		for h, rec := range ps.hosts {
			st.Hosts[h] = rec
		}
		st.Grants = append(st.Grants, ps.grants...)
	}
	return st, nil
}

// Dial implements proxy.Backend, opening a yamux stream to the peer owning host.
func (b *TunnelBackend) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	host = strings.ToLower(host)
	b.mu.RLock()
	peer, ok := b.hostOwner[host]
	var sessions []*yamux.Session
	var ps *peerState
	if ok {
		ps = b.peers[peer]
		if ps != nil {
			sessions = slices.Clone(ps.sessions)
		}
	}
	b.mu.RUnlock()
	if !ok || ps == nil || len(sessions) == 0 {
		return nil, fmt.Errorf("no active tunnel for %s", host)
	}

	start := int(ps.next.Add(1) - 1)
	var stream net.Conn
	var lastErr error
	for i := range len(sessions) {
		sess := sessions[(start+i)%len(sessions)]
		if sess.IsClosed() {
			continue
		}
		s, err := sess.OpenStream()
		if err != nil {
			lastErr = err
			continue
		}
		stream = s
		break
	}
	if stream == nil {
		if lastErr == nil {
			lastErr = errors.New("all tunnel sessions closed")
		}
		return nil, fmt.Errorf("open stream to %s: %w", peer, lastErr)
	}

	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	stream.SetDeadline(deadline)
	if err := json.NewEncoder(stream).Encode(streamRequest{Op: "dial", Host: host, Port: port}); err != nil {
		stream.Close()
		return nil, err
	}
	line, err := readLine(stream, 512)
	if err != nil {
		stream.Close()
		return nil, err
	}
	line = strings.TrimSpace(line)
	if line != "OK" {
		stream.Close()
		if msg, ok := strings.CutPrefix(line, "ERR "); ok {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("peer answered %q", line)
	}
	stream.SetDeadline(time.Time{})
	return stream, nil
}

// MultiBackend combines a local UnixBroker with a TunnelBackend so a single
// proxy instance can serve both local boxes and tunneled remote boxes.
type MultiBackend struct {
	Local  proxy.Backend
	Tunnel *TunnelBackend

	mu         sync.RWMutex
	localHosts map[string]bool
}

// State merges state from Local and Tunnel; local hosts take precedence.
func (m *MultiBackend) State(ctx context.Context) (proxy.State, error) {
	merged := proxy.State{Hosts: map[string]proxy.HostRecord{}}
	var localErr, tunnelErr error

	var localHosts map[string]bool
	if m.Local != nil {
		st, err := m.Local.State(ctx)
		if err != nil {
			localErr = err
		} else {
			localHosts = make(map[string]bool, len(st.Hosts))
			for h, rec := range st.Hosts {
				lh := strings.ToLower(h)
				localHosts[lh] = true
				merged.Hosts[lh] = rec
			}
			merged.Grants = append(merged.Grants, st.Grants...)
			if m.Tunnel != nil {
				m.Tunnel.ReserveLocal(st.Hosts)
			}
		}
	}
	m.mu.Lock()
	if localHosts != nil {
		m.localHosts = localHosts
	}
	m.mu.Unlock()

	if m.Tunnel != nil {
		st, err := m.Tunnel.State(ctx)
		if err != nil {
			tunnelErr = err
		} else {
			for h, rec := range st.Hosts {
				lh := strings.ToLower(h)
				if _, exists := merged.Hosts[lh]; !exists {
					merged.Hosts[lh] = rec
				}
			}
			merged.Grants = append(merged.Grants, st.Grants...)
		}
	}
	if localErr != nil && tunnelErr != nil {
		return merged, fmt.Errorf("local: %w; tunnel: %v", localErr, tunnelErr)
	}
	if localErr != nil && m.Tunnel == nil {
		return merged, localErr
	}
	if tunnelErr != nil && m.Local == nil {
		return merged, tunnelErr
	}
	return merged, nil
}

// Dial routes to Local for local hosts and to Tunnel otherwise.
func (m *MultiBackend) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	lh := strings.ToLower(host)
	m.mu.RLock()
	isLocal := m.localHosts[lh]
	m.mu.RUnlock()
	if isLocal && m.Local != nil {
		return m.Local.Dial(ctx, host, port)
	}
	if m.Tunnel != nil {
		return m.Tunnel.Dial(ctx, host, port)
	}
	if m.Local != nil {
		return m.Local.Dial(ctx, host, port)
	}
	return nil, fmt.Errorf("no backend for %s", host)
}

// Connector runs on the internal host, maintaining outbound mTLS + yamux
// sessions to the edge server and forwarding state and dial streams to Broker.
type Connector struct {
	Broker       proxy.Backend
	Dial         func(ctx context.Context) (net.Conn, error)
	Sessions     int           // concurrent sessions; default 2
	PollInterval time.Duration // state push interval; default 5s
	OnAttach     func(ack StateAck, sessions int, rtt time.Duration)
	OnDetach     func()

	mu     sync.Mutex
	active int
	ack    StateAck
	rtt    time.Duration
}

// Run maintains Connector's sessions until ctx is cancelled.
func (c *Connector) Run(ctx context.Context) error {
	n := c.Sessions
	if n <= 0 {
		n = 2
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			c.runWorker(ctx, i)
		})
	}
	wg.Wait()
	return ctx.Err()
}

func (c *Connector) runWorker(ctx context.Context, id int) {
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := c.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > 30*time.Second {
			backoff = time.Second
		}
		slog.Warn("edge session ended", "worker", id, "err", err, "retry_in", backoff)
		// Jittered exponential backoff (0.75x - 1.25x).
		jitter := time.Duration(float64(backoff) * (0.75 + 0.5*rand.Float64()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (c *Connector) runSession(ctx context.Context) error {
	conn, err := c.Dial(ctx)
	if err != nil {
		return err
	}
	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return fmt.Errorf("yamux server: %w", err)
	}
	defer sess.Close()

	rtt, _ := sess.Ping()
	c.sessionUp(rtt)
	defer c.sessionDown()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			sess.Close()
		case <-done:
		}
	}()

	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return err
		}
		go c.handleStream(ctx, sess, stream)
	}
}

func (c *Connector) sessionUp(rtt time.Duration) {
	c.mu.Lock()
	c.active++
	if rtt > 0 {
		c.rtt = rtt
	}
	active, ack, curRTT := c.active, c.ack, c.rtt
	c.mu.Unlock()
	if ack.Domain != "" && c.OnAttach != nil {
		c.OnAttach(ack, active, curRTT)
	}
}

func (c *Connector) sessionDown() {
	c.mu.Lock()
	c.active--
	active, ack, curRTT := c.active, c.ack, c.rtt
	if active == 0 {
		c.ack = StateAck{}
		c.rtt = 0
	}
	c.mu.Unlock()
	if active == 0 {
		if c.OnDetach != nil {
			c.OnDetach()
		}
	} else if ack.Domain != "" && c.OnAttach != nil {
		c.OnAttach(ack, active, curRTT)
	}
}

func (c *Connector) handleStream(ctx context.Context, sess *yamux.Session, stream *yamux.Stream) {
	defer stream.Close()
	line, err := readLine(stream, 1024)
	if err != nil {
		return
	}
	var req streamRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		fmt.Fprintf(stream, "ERR bad request: %v\n", err)
		return
	}
	switch req.Op {
	case "state":
		c.serveState(ctx, sess, stream)
	case "dial":
		c.serveDial(ctx, stream, req.Host, req.Port)
	default:
		fmt.Fprintf(stream, "ERR unknown op %q\n", req.Op)
	}
}

// readLine reads a single '\n'-terminated line up to limit bytes without
// buffering any bytes past the newline.
func readLine(r io.Reader, limit int) (string, error) {
	buf := make([]byte, 0, 128)
	var b [1]byte
	for len(buf) < limit {
		n, err := r.Read(b[:])
		if n > 0 {
			buf = append(buf, b[0])
			if b[0] == '\n' {
				return string(buf), nil
			}
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("line too long")
}

func (c *Connector) serveState(ctx context.Context, sess *yamux.Session, stream *yamux.Stream) {
	poll := c.PollInterval
	if poll <= 0 {
		poll = 5 * time.Second
	}
	nudge := make(chan struct{}, 1)
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		dec := json.NewDecoder(stream)
		for {
			var ack StateAck
			if err := dec.Decode(&ack); err != nil {
				return
			}
			rtt, _ := sess.Ping()
			c.mu.Lock()
			c.ack = ack
			if rtt > 0 {
				c.rtt = rtt
			}
			active, curRTT := c.active, c.rtt
			c.mu.Unlock()
			if c.OnAttach != nil {
				c.OnAttach(ack, active, curRTT)
			}
			select {
			case nudge <- struct{}{}:
			default:
			}
		}
	}()

	enc := json.NewEncoder(stream)
	push := func() error {
		st, err := c.Broker.State(ctx)
		if err != nil {
			return err
		}
		return enc.Encode(st)
	}

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ackDone:
			return
		case <-nudge:
			if err := push(); err != nil {
				return
			}
		case <-ticker.C:
			if err := push(); err != nil {
				return
			}
		}
	}
}

func (c *Connector) serveDial(ctx context.Context, stream *yamux.Stream, host string, port uint16) {
	boxConn, err := c.Broker.Dial(ctx, host, port)
	if err != nil {
		fmt.Fprintf(stream, "ERR %v\n", err)
		return
	}
	defer boxConn.Close()
	if _, err := io.WriteString(stream, "OK\n"); err != nil {
		return
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		io.Copy(boxConn, stream)
		if cw, ok := boxConn.(interface{ CloseWrite() error }); ok {
			cw.CloseWrite()
		}
	})
	io.Copy(stream, boxConn)
	stream.Close()
	wg.Wait()
}

// DemuxListener accepts TCP connections on a shared port (e.g. :443), performs
// the TLS handshake, routes ALPN cyac-edge/1 + SNI tunnelName connections to
// onTunnel, and yields normal HTTPS *tls.Conn connections from Accept().
type DemuxListener struct {
	base       net.Listener
	tunnelName string
	peers      map[string][32]byte
	onTunnel   func(conn *tls.Conn, peer string)
	tlsCfg     *tls.Config

	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

// NewDemuxListener wraps base to separate edge tunnels from public HTTPS on one port.
func NewDemuxListener(base net.Listener, tunnelName string, edgeTLS, httpsTLS *tls.Config, peers map[string][32]byte, onTunnel func(conn *tls.Conn, peer string)) *DemuxListener {
	tunnelName = strings.ToLower(strings.TrimSuffix(tunnelName, "."))
	d := &DemuxListener{
		base:       base,
		tunnelName: tunnelName,
		peers:      peers,
		onTunnel:   onTunnel,
		conns:      make(chan net.Conn, 64),
		closed:     make(chan struct{}),
	}
	d.tlsCfg = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if strings.EqualFold(hello.ServerName, tunnelName) && slices.Contains(hello.SupportedProtos, ALPN) {
				return edgeTLS, nil
			}
			if httpsTLS.GetConfigForClient != nil {
				return httpsTLS.GetConfigForClient(hello)
			}
			return httpsTLS, nil
		},
	}
	go d.acceptLoop()
	return d
}

func (d *DemuxListener) acceptLoop() {
	defer close(d.conns)
	for {
		raw, err := d.base.Accept()
		if err != nil {
			return
		}
		go d.handshake(raw)
	}
}

func (d *DemuxListener) handshake(raw net.Conn) {
	tc := tls.Server(raw, d.tlsCfg)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := tc.HandshakeContext(ctx); err != nil {
		tc.Close()
		return
	}
	if tc.ConnectionState().NegotiatedProtocol == ALPN {
		peer, ok := PeerName(tc, d.peers)
		if !ok {
			tc.Close()
			return
		}
		d.onTunnel(tc, peer)
		return
	}
	select {
	case d.conns <- tc:
	case <-d.closed:
		tc.Close()
	}
}

func (d *DemuxListener) Accept() (net.Conn, error) {
	c, ok := <-d.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}

func (d *DemuxListener) Close() error {
	d.once.Do(func() { close(d.closed) })
	return d.base.Close()
}

func (d *DemuxListener) Addr() net.Addr { return d.base.Addr() }
