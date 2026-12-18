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

	"github.com/makethisright/cy/internal/conf"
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

	owner := ownerKey(peer, "")
	b.addSession(owner, sess)
	defer func() { b.removeSession(owner, sess) }()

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

	var boundEdge string
	bound := false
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
		if !bound {
			bound = true
			boundEdge = st.Edge
			if st.Edge != "" {
				nextOwner := ownerKey(peer, st.Edge)
				b.moveSession(owner, nextOwner, sess)
				owner = nextOwner
			}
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

func (b *TunnelBackend) moveSession(from, to string, sess *yamux.Session) {
	if from == to {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ps := b.peers[from]; ps != nil {
		ps.sessions = slices.DeleteFunc(ps.sessions, func(s *yamux.Session) bool { return s == sess })
		if len(ps.sessions) == 0 {
			b.Alloc.PeerDisconnected(from)
		}
	}
	ps := b.peers[to]
	if ps == nil {
		ps = &peerState{}
		b.peers[to] = ps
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
			b.Alloc.PeerDisconnected(peer)
		}
	}
	b.mu.Unlock()
	if empty && b.OnChange != nil {
		b.OnChange()
	}
}

// reconcilePeer atomically updates hostname allocations, peer host ownership,
// and peer-bound grants under b.mu so concurrent sessions cannot publish an
// obsolete snapshot out of order.
func (b *TunnelBackend) reconcilePeer(peer string, st proxy.State) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()

	assigned, hosts := b.Alloc.Sync(peer, st.Hosts)
	for h, rec := range hosts {
		rec.Edge = proxy.RemoteEdge
		rec.Peer = peer
		hosts[h] = rec
	}

	// Never trust local edge scope from a remote peer; accept only grants
	// carrying at least one non-local edge and bind them to proxy.RemoteEdge
	// and the authenticated peer name.
	grants := make([]proxy.Grant, 0, len(st.Grants))
	for _, g := range st.Grants {
		if !hasRemoteEdge(g.Edges) {
			continue
		}
		g.Edges = []string{proxy.RemoteEdge}
		g.Peer = peer
		grants = append(grants, g)
	}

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
	return assigned
}

func hasRemoteEdge(edges []string) bool {
	for _, e := range edges {
		if e != "" && e != proxy.LocalEdge {
			return true
		}
	}
	return false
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
	hsDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			stream.SetDeadline(time.Now())
		case <-hsDone:
		}
	}()
	err := json.NewEncoder(stream).Encode(streamRequest{Op: "dial", Host: host, Port: port})
	var line string
	if err == nil {
		line, err = readLine(stream, 512)
	}
	close(hsDone)
	<-watchDone
	if err != nil {
		stream.Close()
		return nil, err
	}
	if err := ctx.Err(); err != nil {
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

// Dial routes to Local for local hosts and to Tunnel otherwise, honoring the
// authorized (peer, edge) target in ctx when present.
func (m *MultiBackend) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if _, edgeName, ok := proxy.DialTarget(ctx); ok {
		if edgeName == "" || edgeName == proxy.LocalEdge {
			if m.Local == nil {
				return nil, fmt.Errorf("no local backend for %s", host)
			}
			return m.Local.Dial(ctx, host, port)
		}
		if m.Tunnel == nil {
			return nil, fmt.Errorf("no tunnel backend for %s", host)
		}
		return m.Tunnel.Dial(ctx, host, port)
	}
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
	OnAttach     func(ack StateAck, sessions int, rtt time.Duration) error
	OnDetach     func() error

	mu      sync.Mutex
	live    map[*yamux.Session]struct{}
	ack     StateAck
	rtt     time.Duration
	pubCh   chan struct{}
	pubOnce sync.Once
}

func (c *Connector) notifyPublish() {
	c.pubOnce.Do(func() { c.pubCh = make(chan struct{}, 1) })
	select {
	case c.pubCh <- struct{}{}:
	default:
	}
}

// Run maintains Connector's sessions until ctx is cancelled, publishing
// endpoint attach/detach state in strict order from a single reconciler.
func (c *Connector) Run(ctx context.Context) error {
	c.pubOnce.Do(func() { c.pubCh = make(chan struct{}, 1) })
	n := c.Sessions
	if n <= 0 {
		n = 2
	}

	reconcileDone := make(chan struct{})
	stopReconcile := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		c.runReconciler(stopReconcile)
	}()

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			c.runWorker(ctx, i)
		})
	}
	wg.Wait()

	close(stopReconcile)
	<-reconcileDone
	return ctx.Err()
}

func (c *Connector) runReconciler(stop <-chan struct{}) {
	const retryInterval = 5 * time.Second
	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()

	attached := false
	needsRetry := false

	reconcile := func() {
		c.mu.Lock()
		active := len(c.live)
		ack := StateAck{Domain: c.ack.Domain, Hosts: maps.Clone(c.ack.Hosts)}
		rtt := c.rtt
		c.mu.Unlock()

		if active > 0 && ack.Domain != "" {
			if c.OnAttach != nil {
				if err := c.OnAttach(ack, active, rtt); err != nil {
					needsRetry = true
					return
				}
			}
			attached = true
			needsRetry = false
		} else if active == 0 && (attached || needsRetry) {
			if c.OnDetach != nil {
				if err := c.OnDetach(); err != nil {
					needsRetry = true
					return
				}
			}
			attached = false
			needsRetry = false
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
			// Final ordered detach if attached or if a prior attach may have been applied.
			if (attached || needsRetry) && c.OnDetach != nil {
				_ = c.OnDetach()
			}
			return
		}
	}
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
	c.sessionUp(sess, rtt)
	defer c.sessionDown(sess)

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

func (c *Connector) sessionUp(sess *yamux.Session, rtt time.Duration) {
	c.mu.Lock()
	if c.live == nil {
		c.live = map[*yamux.Session]struct{}{}
	}
	c.live[sess] = struct{}{}
	if rtt > 0 {
		c.rtt = rtt
	}
	hasDomain := c.ack.Domain != ""
	c.mu.Unlock()
	if hasDomain {
		c.notifyPublish()
	}
}

func (c *Connector) sessionDown(sess *yamux.Session) {
	c.mu.Lock()
	delete(c.live, sess)
	if len(c.live) == 0 {
		c.ack = StateAck{}
		c.rtt = 0
	}
	c.mu.Unlock()
	c.notifyPublish()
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

	// If the tunnel session closes or ctx is cancelled, close boxConn so a
	// silent backend does not keep the response copy blocked indefinitely.
	copyDone := make(chan struct{})
	defer close(copyDone)
	go func() {
		select {
		case <-sess.CloseChan():
			boxConn.Close()
		case <-ctx.Done():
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
	wg     sync.WaitGroup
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
	defer func() {
		d.wg.Wait()
		close(d.conns)
	}()
	for {
		raw, err := d.base.Accept()
		if err != nil {
			return
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.handshake(raw)
		}()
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
		// Run the long-lived tunnel handler outside d.wg so Close() only waits
		// for in-flight handshakes before closing d.conns.
		go d.onTunnel(tc, peer)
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
