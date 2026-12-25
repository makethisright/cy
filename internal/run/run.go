// Package run carries out the plans package render makes. It is the only
// networking code that touches the kernel, and it does so only by running
// a plan's commands, so what it does is always what the plan says.
//
// Start records the plan's Down steps before it runs Up, and Stop runs the
// recorded steps, not a fresh render. A unit whose file was edited or
// removed while it ran still removes exactly what it created.
package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/dns"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/lease"
	"github.com/makethisright/cradle/internal/render"
)

// Dir holds one record per running object. It lives on /run, so records
// go away at reboot together with the kernel objects they describe. It is
// not the daemon's /run/cradle, which systemd empties when the daemon stops.
const Dir = "/run/cradle-run"

// Exec runs one step.
type Exec func(render.Step) error

// Command is the Exec that runs steps for real, logging each one to log.
// A step's stderr goes to log once it exits, and a failed step's error
// carries it too.
func Command(log io.Writer) Exec {
	return func(s render.Step) error {
		fmt.Fprintln(log, "+", strings.Join(s.Args, " "))
		cmd := exec.Command(s.Args[0], s.Args[1:]...)
		if s.Stdin != "" {
			cmd.Stdin = strings.NewReader(s.Stdin)
		}
		var stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = log, &stderr
		err := cmd.Run()
		log.Write(stderr.Bytes())
		if err != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return fmt.Errorf("%w: %s", err, msg)
			}
			return err
		}
		return nil
	}
}

// Runner starts and stops objects.
type Runner struct {
	// Load asks the daemon for the objects, with their leases, to start
	// kind/name. It fails if kind/name can't be used.
	Load func(ctx context.Context, kind, name string) (*conf.Config, error)
	Dir  string // where records go
	DNS  string // where services' resolv.conf files go (see package dns); "" writes none
	Exec Exec
	// Boxes: where run dirs and console logs live, the ZFS dataset their
	// disks are zvols under (see package box), and what boots them.
	State   string
	Dataset string
	Runtime driver.Runtime
	// Report tells the daemon what a box is doing (see supervisor); nil
	// tells no one.
	Report func(kind, name string, st api.State) error
}

// Start brings kind/name up. It first clears whatever an earlier run left
// behind, so a start after a crash doesn't trip over its own objects, and
// it undoes a half-finished Up before returning its error. A box
// runs in the foreground until it exits or ctx ends, and is supervised
// meanwhile; everything else is done once its plan ran.
func (r *Runner) Start(ctx context.Context, kind, name string) error {
	if kind != conf.KindBox {
		return r.start(ctx, kind, name, nil)
	}
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	sup := r.supervise(kind, name)
	defer sup.close()
	sup.set(api.Starting, "")
	if err := sup.serve(r.socket(kind, name)); err != nil {
		// Only a restarted daemon misses it; reports still go out.
		log.Printf("serving %s's state: %v", name, err)
	}
	err := r.start(ctx, kind, name, sup)
	sup.fail(err)
	sup.set(api.Stopping, api.OpCleanup) // ExecStopPost's turn
	return err
}

func (r *Runner) start(ctx context.Context, kind, name string, sup *supervisor) error {
	c, err := r.Load(ctx, kind, name)
	if err != nil {
		return err
	}
	switch kind {
	case conf.KindNetwork:
		if n := c.Networks[name]; n != nil {
			return r.up(kind, name, render.Network(c, n))
		}
	case conf.KindBox:
		if b := c.Boxes[name]; b != nil {
			return r.box(ctx, c, b, sup)
		}
	case conf.KindRouter:
		if slices.Contains(c.RouterTenants(), name) {
			return r.up(kind, name, render.Router(c, name))
		}
	case conf.KindNetns:
		if s := c.Services[name]; s != nil && !s.Direct {
			if r.DNS != "" {
				if err := dns.WriteResolvConf(r.DNS, s); err != nil {
					return err
				}
			}
			return r.up(kind, name, render.ServiceNetwork(c, s))
		}
	case conf.KindAttach:
		if s := c.Services[name]; s != nil && !s.Direct {
			return r.up(kind, name, render.Attach(c, s))
		}
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	return fmt.Errorf("no %s %s", kind, name)
}

// Reload gives the running router of a tenant the routes that the daemon
// has now. Nothing else can be reloaded.
func (r *Runner) Reload(ctx context.Context, kind, name string) error {
	if kind != conf.KindRouter {
		return fmt.Errorf("%s can't be reloaded", kind)
	}
	if !r.Started(kind, name) {
		return fmt.Errorf("%s %s isn't running", kind, name)
	}
	c, err := r.Load(ctx, kind, name)
	if err != nil {
		return err
	}
	// The new Down removes more than what is there if a step below fails,
	// which Down steps tolerate.
	if err := r.record(kind, name, render.Router(c, name).Down); err != nil {
		return err
	}
	return r.steps(render.ReloadRouter(c, name).Up)
}

// Started reports whether kind/name was started and not stopped since.
func (r *Runner) Started(kind, name string) bool {
	return exists(r.path(kind, name))
}

// InUse reports whether the owner of a lease still uses it. A tenant's
// router has rules for the addresses of all its networks and services, so
// those stay in use until it stops.
func (r *Runner) InUse(kind, name string) bool {
	switch kind {
	case conf.KindNetwork:
		return r.Started(kind, name) || r.Started(conf.KindRouter, conf.TenantOf(name))
	case conf.KindService, lease.VIP:
		service, _, _ := strings.Cut(name, "/")
		return r.Started(conf.KindNetns, service) || r.Started(conf.KindRouter, conf.TenantOf(service))
	}
	return r.Started(kind, name)
}

// up clears an earlier run of kind/name, records p's Down, and runs its Up.
func (r *Runner) up(kind, name string, p render.Plan) error {
	if err := r.Stop(kind, name); err != nil {
		return err
	}
	if err := r.record(kind, name, p.Down); err != nil {
		return err
	}
	if err := r.steps(p.Up); err != nil {
		r.Stop(kind, name)
		return err
	}
	return nil
}

// steps runs steps until one fails (see render.Step for IfExists).
func (r *Runner) steps(steps []render.Step) error {
	skip := "" // a rejoin that failed: the rest of its steps stay out too
	for _, s := range steps {
		if s.IfExists != "" {
			if s.IfExists == skip {
				continue
			}
			if !exists(s.IfExists) || s.Unless != "" && exists(s.Unless) || r.Exec(s) != nil {
				skip = s.IfExists // whatever no longer fits stays out
			}
			continue
		}
		if err := r.Exec(s); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(s.Args, " "), err)
		}
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// StopUnit is a unit's ExecStop or ExecStopPost: Stop, reported to the
// daemon for a box.
func (r *Runner) StopUnit(kind, name string) error {
	if kind != conf.KindBox {
		return r.Stop(kind, name)
	}
	sup := r.supervise(kind, name)
	defer sup.close()
	sup.set(api.Stopping, api.OpCleanup)
	err := r.Stop(kind, name)
	sup.fail(err)
	sup.set(api.Stopped, "")
	return err
}

// Stop runs the Down steps Start recorded, all of them whatever fails, and
// then drops the record. Without a record there is nothing to do. For a
// box it first removes its run dir (see cleanup).
func (r *Runner) Stop(kind, name string) error {
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	var cleanupErr error
	if kind == conf.KindBox {
		cleanupErr = r.cleanup(name)
	}
	path := r.path(kind, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cleanupErr
	} else if err != nil {
		return errors.Join(cleanupErr, err)
	}
	var down []render.Step
	if err := json.Unmarshal(data, &down); err != nil {
		return errors.Join(cleanupErr, fmt.Errorf("%s: %w", path, err))
	}
	for _, s := range down {
		r.Exec(s) // Down tolerates objects that aren't there
	}
	return errors.Join(cleanupErr, os.Remove(path))
}

func (r *Runner) path(kind, name string) string {
	return filepath.Join(r.Dir, name+"."+kind+".json")
}

func (r *Runner) record(kind, name string, down []render.Step) error {
	data, err := json.Marshal(down)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(r.path(kind, name), data)
}
