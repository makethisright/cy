package server

import (
	"cmp"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/driver"
)

const (
	// MetricsEvery is how often PollMetrics asks each running box.
	MetricsEvery = 10 * time.Second
	// silentAfter is how long a box's agent may go without answering
	// before the box counts as unresponsive.
	silentAfter = 30 * time.Second
)

// watch is what PollMetrics knows of one run of a box.
type watch struct {
	since       time.Time    // when this run started running, or was first seen to
	guessed     bool         // since is when it was first seen; its supervisor hasn't said
	last        *api.Metrics // the last answer, nil until one comes
	noAgent     bool         // its runtime has nothing to ask
	silent      bool         // logged as unresponsive
	memSize     uint64       // boot-time guest RAM size from the VMM, in bytes
	balloon     uint64       // last known desired_balloon, in bytes
	balloonInit bool         // whether we have reconciled the balloon from the VMM
	noBalloon   bool         // VMM confirmed the VM has no balloon device
}

// unresponsive reports whether w's box has had silentAfter to answer,
// from the start of its run or its last answer, and hasn't.
func (w *watch) unresponsive(now time.Time) bool {
	from := w.since
	if w.last != nil && w.last.At.After(from) {
		from = w.last.At
	}
	return !w.noAgent && now.Sub(from) > silentAfter
}

// PollMetrics asks every running box for its metrics once, and keeps the
// answers for listing. A box whose agent stays silent is logged, and
// listed, as unresponsive: a watchdog that only tells, for now.
func (s *Server) PollMetrics() {
	c, _, err := conf.Load(s.Conf)
	if err != nil {
		slog.Error("metrics", "err", err)
		return
	}
	now := time.Now()
	s.watchMu.Lock()
	if s.watches == nil {
		s.watches = map[string]*watch{}
	}
	running := map[string]*watch{}
	for name := range c.Boxes {
		st := s.state(conf.KindBox, name)
		if st.Phase != api.Running {
			continue
		}
		w := s.watches[name]
		switch {
		case w == nil || st.Since.After(w.since): // a new run
			w = &watch{since: st.Since}
			if st.Since.IsZero() { // running before its supervisor spoke
				w.since, w.guessed = now, true
			}
		case w.guessed && !st.Since.IsZero(): // and now it has
			w.since, w.guessed = st.Since, false
		}
		running[name] = w
	}
	s.watches = running // a box that stopped is forgotten
	s.watchMu.Unlock()

	var wg sync.WaitGroup
	for name, w := range running {
		box := c.Boxes[name]
		wg.Go(func() { s.pollBox(name, box, w) })
	}
	wg.Wait()
}

func (s *Server) pollBox(name string, box *conf.Box, w *watch) {
	rt, m := s.Run.Running(conf.KindBox, name)
	if rt == nil {
		return
	}
	met, err := rt.Metrics(m)
	met.At = time.Now()
	s.watchMu.Lock()
	switch {
	case errors.Is(err, driver.ErrNoMetrics):
		w.noAgent = true
	case err == nil:
		w.last = &met
		if w.silent {
			slog.Info("box answers again", "box", name)
			w.silent = false
		}
	case !w.silent && w.unresponsive(met.At):
		slog.Warn("box unresponsive", "box", name, "err", err)
		w.silent = true
	}
	s.watchMu.Unlock()

	b, ok := rt.(driver.Ballooner)
	if !ok {
		return
	}
	if err != nil {
		if !errors.Is(err, driver.ErrNoMetrics) {
			s.deflateBalloon(name, b, m, w)
		}
		return
	}
	maxMB := cmp.Or(box.Workload.MemoryMB, conf.DefaultMemoryMB)
	minMB := box.MemoryMinMB
	if minMB == 0 {
		minMB = conf.DefaultMemoryMinMB(maxMB)
	}
	s.adjustBalloon(name, b, m, w, uint64(maxMB)<<20, uint64(minMB)<<20, met)
}

const (
	balloonAlign      = 1 << 20   // 1 MiB
	balloonMinStep    = 64 << 20  // 64 MiB deadband and minimum step
	balloonMaxInflate = 256 << 20 // 256 MiB max inflation per poll tick
	balloonMinHead    = 256 << 20 // 256 MiB minimum MemAvailable headroom
	balloonMaxHead    = 512 << 20 // 512 MiB maximum MemAvailable headroom
)

// sameRun reports whether box name is still on the same run that w was
// created for (not stopped or restarted since w was captured).
func (s *Server) sameRun(name string, w *watch) bool {
	st := s.state(conf.KindBox, name)
	if st.Phase != api.Running || st.Since.After(w.since) {
		return false
	}
	s.watchMu.Lock()
	cur := s.watches[name]
	s.watchMu.Unlock()
	return cur == w
}

// initBalloon reconciles w's balloon state from the VMM once per run,
// returning whether the VM has a balloon device and its state is known.
func (s *Server) initBalloon(name string, b driver.Ballooner, m *driver.Machine, w *watch) bool {
	if !s.sameRun(name, w) {
		return false
	}
	s.watchMu.Lock()
	if w.noBalloon {
		s.watchMu.Unlock()
		return false
	}
	if w.balloonInit {
		s.watchMu.Unlock()
		return true
	}
	s.watchMu.Unlock()

	info, err := b.BalloonInfo(m)
	if errors.Is(err, driver.ErrNoBalloon) {
		s.watchMu.Lock()
		w.noBalloon = true
		s.watchMu.Unlock()
		return false
	}
	if err != nil {
		slog.Warn("balloon info failed", "box", name, "err", err)
		return false
	}
	if !s.sameRun(name, w) {
		return false
	}
	s.watchMu.Lock()
	w.memSize = info.MemSize
	w.balloon = info.BalloonSize
	w.balloonInit = true
	s.watchMu.Unlock()
	return true
}

// adjustBalloon inflates or deflates box name's memory balloon based on its
// last metrics, keeping MemAvailable near headroom without going below minBytes.
func (s *Server) adjustBalloon(name string, b driver.Ballooner, m *driver.Machine, w *watch, maxBytes, minBytes uint64, met api.Metrics) {
	if !s.initBalloon(name, b, m, w) {
		return
	}
	s.watchMu.Lock()
	cur, memSize := w.balloon, w.memSize
	s.watchMu.Unlock()

	if memSize > 0 {
		maxBytes = memSize
	}
	minBytes = min(minBytes, maxBytes)

	target, change := nextBalloon(cur, maxBytes, minBytes, met.MemAvailable)
	if !change || !s.sameRun(name, w) {
		return
	}
	if err := b.ResizeBalloon(m, target); err != nil {
		if errors.Is(err, driver.ErrNoBalloon) {
			s.watchMu.Lock()
			w.noBalloon = true
			s.watchMu.Unlock()
			return
		}
		// The VMM may have applied target before the error/timeout; force
		// reconciliation on the next poll instead of trusting cached state.
		s.watchMu.Lock()
		w.balloonInit = false
		s.watchMu.Unlock()
		slog.Warn("balloon resize failed", "box", name, "bytes", target, "err", err)
		return
	}
	s.watchMu.Lock()
	w.balloon = target
	s.watchMu.Unlock()
}

// deflateBalloon drops the balloon to 0 when a VM's agent stops answering,
// in case it is thrashing under memory pressure.
func (s *Server) deflateBalloon(name string, b driver.Ballooner, m *driver.Machine, w *watch) {
	if !s.sameRun(name, w) {
		return
	}
	s.watchMu.Lock()
	if w.noBalloon {
		s.watchMu.Unlock()
		return
	}
	inited, cur := w.balloonInit, w.balloon
	s.watchMu.Unlock()

	if !inited {
		if s.initBalloon(name, b, m, w) {
			s.watchMu.Lock()
			inited, cur = w.balloonInit, w.balloon
			s.watchMu.Unlock()
		} else {
			s.watchMu.Lock()
			noBalloon := w.noBalloon
			s.watchMu.Unlock()
			if noBalloon {
				return
			}
		}
	}
	if (inited && cur == 0) || !s.sameRun(name, w) {
		return
	}
	if err := b.ResizeBalloon(m, 0); err != nil {
		if errors.Is(err, driver.ErrNoBalloon) {
			s.watchMu.Lock()
			w.noBalloon = true
			s.watchMu.Unlock()
			return
		}
		s.watchMu.Lock()
		w.balloonInit = false
		s.watchMu.Unlock()
		slog.Warn("balloon deflate failed", "box", name, "err", err)
		return
	}
	s.watchMu.Lock()
	w.balloon = 0
	s.watchMu.Unlock()
}

func balloonHeadroom(maxBytes uint64) uint64 {
	return min(max(maxBytes/8, balloonMinHead), balloonMaxHead)
}

// nextBalloon picks the next virtio-balloon target in bytes given the
// current target, the box's memory bounds, and the guest's MemAvailable.
// It deflates aggressively when available memory drops below headroom
// (straight to 0 below half headroom) and inflates gradually when idle.
func nextBalloon(current, maxBytes, minBytes, memAvail uint64) (uint64, bool) {
	if maxBytes <= minBytes {
		return 0, current != 0
	}
	maxBalloon := (maxBytes - minBytes) &^ (balloonAlign - 1)
	headroom := balloonHeadroom(maxBytes)

	if memAvail < headroom/2 {
		return 0, current != 0
	}
	if memAvail < headroom {
		if current == 0 {
			return 0, false
		}
		deflate := max((headroom-memAvail)*2, balloonMinStep)
		if deflate >= current {
			return 0, true
		}
		target := min((current-deflate)&^(balloonAlign-1), maxBalloon)
		return target, target != current
	}
	if current > maxBalloon {
		return maxBalloon, true
	}
	if current == maxBalloon {
		return current, false
	}
	excess := memAvail - headroom
	if excess <= balloonMinStep {
		return current, false
	}
	step := min(excess/4, balloonMaxInflate) &^ (balloonAlign - 1)
	if step < balloonMinStep {
		return current, false
	}
	target := min(current+step, maxBalloon) &^ (balloonAlign - 1)
	if target <= current || (target-current < balloonMinStep && target < maxBalloon) {
		return current, false
	}
	return target, true
}

// watched is what PollMetrics last learned of box name's run in state st:
// nothing if it doesn't run, or runs anew since the last poll.
func (s *Server) watched(name string, st api.State) (last *api.Metrics, unresponsive bool) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	w := s.watches[name]
	if w == nil || st.Phase != api.Running || st.Since.After(w.since) {
		return nil, false
	}
	return w.last, w.unresponsive(time.Now())
}
