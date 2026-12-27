// Package metrics is a plugin that asks the running boxes what they measure in
// themselves, and takes back the memory that they don't use.
package metrics

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
)

const (
	// every is how often poll asks each running box.
	every = 10 * time.Second
	// silentAfter is how long a box's agent may go without answering
	// before the box counts as unresponsive.
	silentAfter = 30 * time.Second
)

// Plugin adds metrics to the list of boxes, and resizes their balloons.
type Plugin struct {
	objects core.Objects
	boxes   core.Boxes

	mu      sync.Mutex
	watches map[string]*watch // by box, as poll last saw them
}

func New(objects core.Objects, boxes core.Boxes) *Plugin {
	p := &Plugin{objects: objects, boxes: boxes, watches: map[string]*watch{}}
	boxes.Describe("metrics", p.describe)
	return p
}

func (p *Plugin) Routes(_, _ *http.ServeMux) {}

func (p *Plugin) Run(ctx context.Context) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			p.poll()
		}
	}
}

func (p *Plugin) describe(_ *core.State, b *conf.Box) (any, error) {
	m, unresp := p.watched(b.Name, p.boxes.State(b.Name))
	if m == nil && !unresp {
		return nil, nil
	}
	return api.BoxMetrics{Metrics: m, Unresponsive: unresp}, nil
}

// watch is what poll knows of one run of a box.
type watch struct {
	since       time.Time    // when this run started running, or was first seen to
	guessed     bool         // since is when it was first seen; its supervisor hasn't said
	last        *api.Metrics // the last answer, nil until one comes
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
	return now.Sub(from) > silentAfter
}

// poll asks every running box for its metrics once, and keeps the
// answers for listing. A box whose agent stays silent is logged, and
// listed, as unresponsive: a watchdog that only tells, for now.
func (p *Plugin) poll() {
	saved, err := p.objects.Load()
	if err != nil {
		slog.Error("metrics", "error", err)
		return
	}
	now := time.Now()
	p.mu.Lock()
	running := map[string]*watch{}
	for name := range saved.Config.Boxes {
		st := p.boxes.State(name)
		if st.Phase != api.Running {
			continue
		}
		w := p.watches[name]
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
	p.watches = running // a box that stopped is forgotten
	p.mu.Unlock()

	var wg sync.WaitGroup
	for name, w := range running {
		box := saved.Config.Boxes[name]
		wg.Go(func() { p.pollBox(name, box, w) })
	}
	wg.Wait()
}

func (p *Plugin) pollBox(name string, box *conf.Box, w *watch) {
	met, err := p.boxes.Metrics(name)
	if errors.Is(err, core.ErrNotRunning) {
		return
	}
	met.At = time.Now()
	p.mu.Lock()
	switch {
	case err == nil:
		w.last = &met
		if w.silent {
			slog.Info("box answers again", "box", name)
			w.silent = false
		}
	case !w.silent && w.unresponsive(met.At):
		slog.Warn("box unresponsive", "box", name, "error", err)
		w.silent = true
	}
	p.mu.Unlock()

	if err != nil {
		p.deflateBalloon(name, w)
		return
	}
	maxMB := cmp.Or(box.Workload.MemoryMB, conf.DefaultMemoryMB)
	minMB := box.MemoryMinMB
	if minMB == 0 {
		minMB = conf.DefaultMemoryMinMB(maxMB)
	}
	p.adjustBalloon(name, w, uint64(maxMB)<<20, uint64(minMB)<<20, met)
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
func (p *Plugin) sameRun(name string, w *watch) bool {
	st := p.boxes.State(name)
	if st.Phase != api.Running || st.Since.After(w.since) {
		return false
	}
	p.mu.Lock()
	cur := p.watches[name]
	p.mu.Unlock()
	return cur == w
}

// initBalloon reconciles w's balloon state from the VMM once per run,
// returning whether the VM has a balloon device and its state is known.
func (p *Plugin) initBalloon(name string, w *watch) bool {
	if !p.sameRun(name, w) {
		return false
	}
	p.mu.Lock()
	if w.noBalloon {
		p.mu.Unlock()
		return false
	}
	if w.balloonInit {
		p.mu.Unlock()
		return true
	}
	p.mu.Unlock()

	info, err := p.boxes.BalloonInfo(name)
	if errors.Is(err, driver.ErrNoBalloon) {
		p.mu.Lock()
		w.noBalloon = true
		p.mu.Unlock()
		return false
	}
	if err != nil {
		slog.Warn("balloon info failed", "box", name, "error", err)
		return false
	}
	if !p.sameRun(name, w) {
		return false
	}
	p.mu.Lock()
	w.memSize = info.MemSize
	w.balloon = info.BalloonSize
	w.balloonInit = true
	p.mu.Unlock()
	return true
}

// adjustBalloon inflates or deflates box name's memory balloon based on its
// last metrics, keeping MemAvailable near headroom without going below minBytes.
func (p *Plugin) adjustBalloon(name string, w *watch, maxBytes, minBytes uint64, met api.Metrics) {
	if !p.initBalloon(name, w) {
		return
	}
	p.mu.Lock()
	cur, memSize := w.balloon, w.memSize
	p.mu.Unlock()

	if memSize > 0 {
		maxBytes = memSize
	}
	minBytes = min(minBytes, maxBytes)

	if target, change := nextBalloon(cur, maxBytes, minBytes, met.MemAvailable); change {
		p.resizeBalloon(name, w, target)
	}
}

// deflateBalloon drops the balloon to 0 when a VM's agent stops answering,
// in case it is thrashing under memory pressure.
func (p *Plugin) deflateBalloon(name string, w *watch) {
	inited := p.initBalloon(name, w)
	p.mu.Lock()
	skip := w.noBalloon || (inited && w.balloon == 0)
	p.mu.Unlock()
	if !skip {
		p.resizeBalloon(name, w, 0)
	}
}

func (p *Plugin) resizeBalloon(name string, w *watch, target uint64) {
	if !p.sameRun(name, w) {
		return
	}
	if err := p.boxes.ResizeBalloon(name, target); err != nil {
		p.mu.Lock()
		if errors.Is(err, driver.ErrNoBalloon) {
			w.noBalloon = true
		} else {
			// The VMM may have applied target before the error/timeout; force
			// reconciliation on the next poll instead of trusting cached state.
			w.balloonInit = false
		}
		p.mu.Unlock()
		if !errors.Is(err, driver.ErrNoBalloon) {
			slog.Warn("balloon resize failed", "box", name, "bytes", target, "error", err)
		}
		return
	}
	p.mu.Lock()
	w.balloon = target
	p.mu.Unlock()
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
	headroom := min(max(maxBytes/8, balloonMinHead), balloonMaxHead)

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
	step := min((memAvail-headroom)/4, balloonMaxInflate) &^ (balloonAlign - 1)
	if step < balloonMinStep {
		return current, false
	}
	target := min(current+step, maxBalloon) &^ (balloonAlign - 1)
	if target <= current || (target-current < balloonMinStep && target < maxBalloon) {
		return current, false
	}
	return target, true
}

// watched is what poll last learned of box name's run in state st:
// nothing if it doesn't run, or runs anew since the last poll.
func (p *Plugin) watched(name string, st api.State) (last *api.Metrics, unresponsive bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.watches[name]
	if w == nil || st.Phase != api.Running || st.Since.After(w.since) {
		return nil, false
	}
	return w.last, w.unresponsive(time.Now())
}
