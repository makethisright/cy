package server

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/driver"
)

const (
	// MetricsEvery is how often WatchMetrics asks each running box.
	MetricsEvery = 10 * time.Second
	// silentAfter is how long a box's agent may go without answering
	// before the box counts as unresponsive.
	silentAfter = 30 * time.Second
)

// watch is what WatchMetrics knows of one run of a box.
type watch struct {
	since   time.Time    // when this run started running, or was first seen to
	last    *api.Metrics // the last answer, nil until one comes
	noAgent bool         // its runtime has nothing to ask
	silent  bool         // logged as unresponsive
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
		if w == nil || st.Since.After(w.since) { // a new run
			w = &watch{since: st.Since}
			if st.Since.IsZero() { // running before its supervisor spoke
				w.since = now
			}
		}
		running[name] = w
	}
	s.watches = running // a box that stopped is forgotten
	s.watchMu.Unlock()

	var wg sync.WaitGroup
	for name, w := range running {
		wg.Go(func() { s.pollBox(name, w) })
	}
	wg.Wait()
}

func (s *Server) pollBox(name string, w *watch) {
	rt, m := s.Run.Running(conf.KindBox, name)
	if rt == nil {
		return
	}
	met, err := rt.Metrics(m)
	now := time.Now()
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	switch {
	case errors.Is(err, driver.ErrNoMetrics):
		w.noAgent = true
	case err == nil:
		met.At = now
		w.last = &met
		if w.silent {
			slog.Info("box answers again", "box", name)
			w.silent = false
		}
	case !w.silent && w.unresponsive(now):
		slog.Warn("box unresponsive", "box", name, "for", now.Sub(w.since).Round(time.Second), "err", err)
		w.silent = true
	}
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

// metrics asks the running box what it measures in itself, now.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	rt, m := s.Run.Running(conf.KindBox, name)
	if rt == nil {
		reply(w, nil, errors.New(name+" is not running"))
		return
	}
	at := time.Now()
	met, err := rt.Metrics(m)
	met.At = at
	reply(w, met, err)
}
