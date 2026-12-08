package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/net/idna"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/run"
	"github.com/makethisright/cy/internal/units"
)

// systemctl runs systemctl and returns its output; tests swap it out.
var systemctl = func(args ...string) (string, error) {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("systemctl %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// rename gives a stopped box another name in its tenant.
func (s *Server) rename(w http.ResponseWriter, r *http.Request) {
	var req api.Rename
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reply(w, struct{}{}, s.renameBox(r.PathValue("name"), req.Name))
}

// renameBox moves everything the host keeps under box from's name to
// name, in the same tenant: its disks and saved image, console log,
// lease, route, tokens and credentials, then its file, last, so a rename
// that failed partway still finds from and can run again. The unit's
// name follows the file at the daemon-reload.
func (s *Server) renameBox(from, name string) error {
	if !conf.ValidName(name) {
		return fmt.Errorf("invalid name %q: a box keeps its tenant, so give the new name without one", name)
	}
	to := conf.FullName(name, conf.TenantOf(from))
	if _, err := s.box(from); err != nil {
		return err
	}
	// Boxes and services share names (see conf.Config.check).
	for _, kind := range []string{conf.KindBox, conf.KindService} {
		if _, err := os.Lstat(conf.Path(s.Conf, kind, to)); err == nil {
			return fmt.Errorf("%s already exists", conf.Path(s.Conf, kind, to))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// The route's hosts must still get certificates (see addRoute).
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		return err
	}
	for h := range proxy.Hosts(to, s.Domain, routes[from]) {
		if _, err := idna.Lookup.ToASCII(h); err != nil {
			return fmt.Errorf("%s can't get a certificate: %w", h, err)
		}
	}
	if err := s.stopped(from); err != nil {
		return err
	}
	if err := s.Run.RenameBox(from, to); err != nil {
		return err
	}
	if err := run.Move(proxy.RoutePath(s.Routes, from), proxy.RoutePath(s.Routes, to)); err != nil {
		return err
	}
	if err := s.Tokens.RenameBox(from, to); err != nil {
		return err
	}
	tenant := conf.TenantOf(from)
	if err := run.Move(s.Credentials.BoxDir(tenant, from), s.Credentials.BoxDir(tenant, to)); err != nil {
		return err
	}
	if err := run.Move(conf.Path(s.Conf, conf.KindBox, from), conf.Path(s.Conf, conf.KindBox, to)); err != nil {
		return err
	}
	s.stateMu.Lock()
	delete(s.states, conf.KindBox+"/"+from)
	delete(s.files, from)
	s.stateMu.Unlock()
	slog.Info("renamed box", "from", from, "to", to)
	// The old unit may linger as failed, which nothing needs.
	systemctl("reset-failed", units.Name(conf.KindBox, from))
	if _, err := systemctl("daemon-reload"); err != nil {
		return fmt.Errorf("renamed %s to %s, but %w; run systemctl daemon-reload before starting it", from, to, err)
	}
	return s.RoutesChanged()
}

// stopped fails unless box name's unit is down and nothing of it runs.
func (s *Server) stopped(name string) error {
	unit := units.Name(conf.KindBox, name)
	state, err := systemctl("show", "--property=ActiveState", "--value", unit)
	if err != nil {
		return err
	}
	if state != "inactive" && state != "failed" {
		return fmt.Errorf("%s is %s; stop it first", unit, state)
	}
	if rt, _ := s.Run.Running(conf.KindBox, name); rt != nil {
		return fmt.Errorf("%s still runs under %s; stop it first", name, rt.Name())
	}
	return nil
}
