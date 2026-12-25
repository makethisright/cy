package edge

import (
	"cmp"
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

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/proxy"
)

const staleAfter = 15 * time.Second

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

// TunnelBackend implements proxy.Backend on the edge server by accepting
// reversed-role yamux sessions from internal connectors.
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
		Alloc:     newAllocator(domain),
		peers:     map[string]*peerState{},
		hostOwner: map[string]string{},
	}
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
	defer context.AfterFunc(ctx, func() { sess.Close() })()

	var owner, boundEdge string
	defer func() {
		if owner != "" {
			b.removeSession(owner, sess)
		}
	}()

	stream, err := sess.OpenStream()
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}
	defer stream.Close()

	enc := json.NewEncoder(stream)
	if err := enc.Encode(streamRequest{Op: "state"}); err != nil {
		return fmt.Errorf("send state op: %w", err)
	}
	// Send initial ack with Domain immediately so a newly connected peer can
	// attach its local daemon endpoint and start reporting edge-exposed ports.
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
		if st.Edge != "" && (!conf.ValidName(st.Edge) || st.Edge == proxy.LocalEdge) {
			return fmt.Errorf("invalid connector edge name %q", st.Edge)
		}
		if owner == "" {
			boundEdge = st.Edge
			owner = ownerKey(peer, st.Edge)
			b.addSession(owner, sess)
		} else if st.Edge != boundEdge {
			return fmt.Errorf("connector edge name changed from %q to %q", boundEdge, st.Edge)
		}
		assigned := b.reconcilePeer(owner, st)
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

// ownerKey uniquely encodes a (peer, edge) pair so no peer name can collide
// with another peer's named connector.
func ownerKey(peer, edge string) string {
	return fmt.Sprintf("%d:%s:%s", len(peer), peer, edge)
}

func (b *TunnelBackend) peerLocked(peer string) *peerState {
	ps := b.peers[peer]
	if ps == nil {
		ps = &peerState{}
		b.peers[peer] = ps
	}
	return ps
}

func (b *TunnelBackend) addSession(peer string, sess *yamux.Session) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ps := b.peerLocked(peer)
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
			b.Alloc.PeerDisconnected(peer)
		}
	}
	b.mu.Unlock()
	if empty && b.OnChange != nil {
		b.OnChange()
	}
}

// reconcilePeer atomically updates hostname allocations, peer host ownership,
// and peer-bound grants under b.mu.
func (b *TunnelBackend) reconcilePeer(peer string, st proxy.State) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()

	assigned, hosts := b.Alloc.Sync(peer, st.Hosts)
	for h, rec := range hosts {
		rec.Peer = peer
		hosts[h] = rec
	}

	// Never trust local edge scope from a remote peer; bind accepted grants
	// to proxy.RemoteEdge and the authenticated peer name.
	grants := make([]proxy.Grant, 0, len(st.Grants))
	for _, g := range st.Grants {
		if !slices.ContainsFunc(g.Edges, func(e string) bool { return e != "" && e != proxy.LocalEdge }) {
			continue
		}
		g.Edges = []string{proxy.RemoteEdge}
		g.Peer = peer
		grants = append(grants, g)
	}

	ps := b.peerLocked(peer)
	for h := range ps.hosts {
		if b.hostOwner[h] == peer {
			delete(b.hostOwner, h)
		}
	}
	ps.hosts, ps.grants, ps.fresh = hosts, grants, time.Now()
	for h := range hosts {
		b.hostOwner[h] = peer
	}
	return assigned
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
		if ps.fresh.IsZero() || now.Sub(ps.fresh) > staleAfter {
			continue
		}
		maps.Copy(st.Hosts, ps.hosts)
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
		if ps = b.peers[peer]; ps != nil {
			sessions = slices.Clone(ps.sessions)
		}
	}
	b.mu.RUnlock()
	if !ok || ps == nil || len(sessions) == 0 {
		return nil, fmt.Errorf("no active tunnel for %s", host)
	}
	if wantPeer, _, hasTarget := proxy.DialTarget(ctx); hasTarget && wantPeer != "" && peer != wantPeer {
		return nil, fmt.Errorf("host %s is no longer owned by peer %s", host, wantPeer)
	}

	start := int(ps.next.Add(1) - 1)
	var stream net.Conn
	var lastErr error
	for i := range len(sessions) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sess := sessions[(start+i)%len(sessions)]
		if sess.IsClosed() {
			continue
		}
		s, err := openStreamContext(ctx, sess)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		stream = s
		break
	}
	if stream == nil {
		return nil, fmt.Errorf("open stream to %s: %w", peer, cmp.Or(lastErr, errors.New("all tunnel sessions closed")))
	}

	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	stream.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { stream.SetDeadline(time.Now()) })
	err := json.NewEncoder(stream).Encode(streamRequest{Op: "dial", Host: host, Port: port})
	var line string
	if err == nil {
		line, err = readLine(stream, 512)
	}
	if !stop() {
		stream.Close()
		return nil, ctx.Err()
	}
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

func openStreamContext(ctx context.Context, sess *yamux.Session) (*yamux.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type res struct {
		s   *yamux.Stream
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := sess.OpenStream()
		ch <- res{s, err}
	}()
	select {
	case r := <-ch:
		return r.s, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.s != nil {
				r.s.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// MultiBackend combines a local proxy.Backend with a TunnelBackend so a single
// proxy instance can serve both local boxes and tunneled remote boxes.
type MultiBackend struct {
	Local  proxy.Backend
	Tunnel *TunnelBackend
}

// State merges state from Local and Tunnel; local hosts take precedence.
func (m *MultiBackend) State(ctx context.Context) (proxy.State, error) {
	merged := proxy.State{Hosts: map[string]proxy.HostRecord{}}
	if st, err := m.Local.State(ctx); err != nil {
		slog.Warn("local broker state", "err", err)
	} else {
		for h, rec := range st.Hosts {
			merged.Hosts[strings.ToLower(h)] = rec
		}
		merged.Grants = append(merged.Grants, st.Grants...)
		m.Tunnel.Alloc.ReserveLocal(st.Hosts)
	}
	st, _ := m.Tunnel.State(ctx)
	for h, rec := range st.Hosts {
		lh := strings.ToLower(h)
		if _, exists := merged.Hosts[lh]; !exists {
			merged.Hosts[lh] = rec
		}
	}
	merged.Grants = append(merged.Grants, st.Grants...)
	return merged, nil
}

// Dial routes according to the authorized (peer, edge) target in ctx.
func (m *MultiBackend) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	_, edgeName, ok := proxy.DialTarget(ctx)
	if !ok {
		return nil, fmt.Errorf("missing dial target for %s", host)
	}
	if edgeName == "" || edgeName == proxy.LocalEdge {
		return m.Local.Dial(ctx, host, port)
	}
	return m.Tunnel.Dial(ctx, host, port)
}

// Connector runs on the internal host, maintaining outbound mTLS + yamux
// sessions to the edge server and forwarding state and dial streams to Broker.
type Connector struct {
	Broker       proxy.Backend
	Dial         func(ctx context.Context) (net.Conn, error)
	Sessions     int           // concurrent sessions; default 2
	PollInterval time.Duration // state push interval; default 5s
	OnAttach     func(ack StateAck, sessions int, rtt time.Duration) error
	OnDetach     func() error

	mu    sync.Mutex
	live  map[*yamux.Session]struct{}
	ack   StateAck
	rtt   time.Duration
	pubCh chan struct{}
}

func (c *Connector) notifyPublish() {
	select {
	case c.pubCh <- struct{}{}:
	default:
	}
}

// Run maintains Connector's sessions until ctx is cancelled, publishing
// endpoint attach/detach state in strict order from a single reconciler.
func (c *Connector) Run(ctx context.Context) error {
	c.mu.Lock()
	c.live = map[*yamux.Session]struct{}{}
	c.pubCh = make(chan struct{}, 1)
	c.mu.Unlock()

	stopReconcile := make(chan struct{})
	var rwg sync.WaitGroup
	rwg.Go(func() { c.runReconciler(stopReconcile) })

	n := c.Sessions
	if n <= 0 {
		n = 2
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { c.runWorker(ctx, i) })
	}
	wg.Wait()

	close(stopReconcile)
	rwg.Wait()
	return ctx.Err()
}

func (c *Connector) runReconciler(stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	attached, needsRetry := false, false
	reconcile := func() {
		c.mu.Lock()
		active, rtt := len(c.live), c.rtt
		ack := StateAck{Domain: c.ack.Domain, Hosts: maps.Clone(c.ack.Hosts)}
		c.mu.Unlock()

		switch {
		case active > 0 && ack.Domain != "":
			if c.OnAttach != nil && c.OnAttach(ack, active, rtt) != nil {
				needsRetry = true
				return
			}
			attached, needsRetry = true, false
		case active == 0 && (attached || needsRetry):
			if c.OnDetach != nil && c.OnDetach() != nil {
				needsRetry = true
				return
			}
			attached, needsRetry = false, false
		}
	}

	for {
		select {
		case <-c.pubCh:
			reconcile()
		case <-ticker.C:
			if needsRetry {
				reconcile()
			}
		case <-stop:
			if (attached || needsRetry) && c.OnDetach != nil {
				_ = c.OnDetach()
			}
			return
		}
	}
}

func (c *Connector) runWorker(ctx context.Context, id int) {
	backoff := time.Second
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
		jitter := time.Duration(float64(backoff) * (0.75 + 0.5*rand.Float64()))
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter):
		}
		backoff = min(backoff*2, 30*time.Second)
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
	defer context.AfterFunc(ctx, func() { sess.Close() })()

	rtt, _ := sess.Ping()
	c.mu.Lock()
	c.live[sess] = struct{}{}
	if rtt > 0 {
		c.rtt = rtt
	}
	hasDomain := c.ack.Domain != ""
	c.mu.Unlock()
	if hasDomain {
		c.notifyPublish()
	}
	defer func() {
		c.mu.Lock()
		delete(c.live, sess)
		if len(c.live) == 0 {
			c.ack, c.rtt = StateAck{}, 0
		}
		c.mu.Unlock()
		c.notifyPublish()
	}()

	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return err
		}
		go c.handleStream(ctx, sess, stream)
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
		c.serveDial(ctx, sess, stream, req.Host, req.Port)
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
			rtt, pingErr := sess.Ping()
			c.mu.Lock()
			_, stillLive := c.live[sess]
			if !stillLive || sess.IsClosed() || pingErr != nil {
				c.mu.Unlock()
				return
			}
			// Preserve existing assigned hostnames when a newly joined session
			// receives an initial domain-only ack (Hosts == nil).
			if ack.Hosts == nil && c.ack.Domain == ack.Domain && len(c.ack.Hosts) > 0 {
				ack.Hosts = maps.Clone(c.ack.Hosts)
			}
			c.ack = ack
			if rtt > 0 {
				c.rtt = rtt
			}
			c.mu.Unlock()
			c.notifyPublish()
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
	poll := c.PollInterval
	if poll <= 0 {
		poll = 5 * time.Second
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

func (c *Connector) serveDial(ctx context.Context, sess *yamux.Session, stream *yamux.Stream, host string, port uint16) {
	boxConn, err := c.Broker.Dial(ctx, host, port)
	if err != nil {
		fmt.Fprintf(stream, "ERR %v\n", err)
		return
	}
	defer boxConn.Close()
	if _, err := io.WriteString(stream, "OK\n"); err != nil {
		return
	}
	copyDone := make(chan struct{})
	defer close(copyDone)
	go func() {
		select {
		case <-sess.CloseChan():
			boxConn.Close()
		case <-copyDone:
		}
	}()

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

// DemuxTLSConfig returns a tls.Config that routes ALPN cyac-edge/1 + SNI
// tunnelName handshakes to edgeTLS and everything else to httpsTLS.
func DemuxTLSConfig(tunnelName string, edgeTLS, httpsTLS *tls.Config) *tls.Config {
	tunnelName = strings.TrimSuffix(strings.ToLower(tunnelName), ".")
	if len(httpsTLS.NextProtos) == 0 {
		httpsTLS = httpsTLS.Clone()
		httpsTLS.NextProtos = []string{"h2", "http/1.1"}
	}
	return &tls.Config{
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
}

// ServeTunnels accepts connections on ln, authenticates PQC mTLS peers, and
// invokes onTunnel for each verified peer until ln closes or ctx ends.
func ServeTunnels(ctx context.Context, ln net.Listener, edgeTLS *tls.Config, peers map[string][32]byte, onTunnel func(*tls.Conn, string)) {
	defer ln.Close()
	defer context.AfterFunc(ctx, func() { ln.Close() })()
	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("tunnel accept", "err", err)
			}
			return
		}
		go func(c net.Conn) {
			tc := tls.Server(c, edgeTLS)
			hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := tc.HandshakeContext(hctx)
			cancel()
			if err != nil || tc.ConnectionState().NegotiatedProtocol != ALPN {
				tc.Close()
				return
			}
			peer, ok := PeerName(tc, peers)
			if !ok {
				tc.Close()
				return
			}
			onTunnel(tc, peer)
		}(raw)
	}
}
