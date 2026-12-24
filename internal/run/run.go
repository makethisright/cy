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

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/dns"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/lease"
	"github.com/makethisright/cy/internal/render"
)

// Dir holds one record per running object. It lives on /run, so records
// go away at reboot together with the kernel objects they describe. It is
// not the daemon's /run/cyac, which systemd empties when the daemon stops.
const Dir = "/run/cyac-run"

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
	Conf string // conf dir to render from
	Dir  string // where records go
	DNS  string // where the resolvers' zone files go (see package dns); "" writes none
	// Leases is where package lease keeps the numbers that pick
	// networks', gateways', services' and boxes' addresses.
	Leases string
	Exec   Exec
	// Workloads: where run dirs and console logs live, the ZFS dataset
	// their disks are zvols under (see package box), and the runtimes
	// workloads pick from by name: a box takes its Runtime= (default
	// cloud-hypervisor), a service runsc or else runc.
	State    string
	Dataset  string
	Runtimes []driver.Runtime
	// Report tells the daemon what a box or service is doing (see
	// supervisor); nil tells no one.
	Report func(kind, name string, st api.State) error

	load func(dir string) (*conf.Config, []conf.Problem, error) // conf.Load if nil
}

// Start brings kind/name up. It first clears whatever an earlier run left
// behind, so a start after a crash doesn't trip over its own objects, and
// it undoes a half-finished Up before returning its error. A box or
// service runs in the foreground until it exits or ctx ends, and is
// supervised meanwhile; everything else is done once its plan ran.
func (r *Runner) Start(ctx context.Context, kind, name string) error {
	if !isWorkload(kind) {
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
	load := r.load
	if load == nil {
		load = conf.Load
	}
	c, probs, err := load(r.Conf)
	if err != nil {
		return err
	}
	file := kind // the kind of file that kind comes from
	if kind == conf.KindNetns || kind == conf.KindAttach {
		file = conf.KindService
	}
	for _, p := range probs {
		if p.Kind == file && p.Name == name {
			return p.Err
		}
	}
	// Every start gives new objects their numbers, and frees those of
	// objects that are gone and no longer running.
	if err := lease.Assign(r.Leases, c, r.running); err != nil {
		return err
	}
	// Every start brings the resolvers' zones up to date with the conf.
	if r.DNS != "" {
		if err := dns.Write(c, r.DNS); err != nil {
			return err
		}
	}
	switch kind {
	case conf.KindGateway:
		if g := c.Gateways[name]; g != nil {
			var t *render.Tunnel
			if g.Kind == "wireguard" {
				if t, err = tunnel(g); err != nil {
					return err
				}
			}
			return r.up(kind, name, render.Gateway(c, g, t))
		}
	case conf.KindNetwork:
		if n := c.Networks[name]; n != nil {
			return r.up(kind, name, render.Network(c, n))
		}
	case conf.KindBox:
		if b := c.Boxes[name]; b != nil {
			return r.box(ctx, c, b, sup)
		}
	case conf.KindService:
		if s := c.Services[name]; s != nil {
			return r.service(ctx, c, s, sup)
		}
	case conf.KindRouter:
		if c.Routed() && slices.Contains(c.RouterTenants(), name) {
			return r.up(kind, name, render.Router(c, name))
		}
	case conf.KindNetns:
		if s := c.Services[name]; c.Routed() && s != nil && !s.Direct {
			if r.DNS != "" {
				if err := dns.WriteResolvConf(r.DNS, s); err != nil {
					return err
				}
			}
			return r.up(kind, name, render.ServiceNetwork(c, s))
		}
	case conf.KindAttach:
		if s := c.Services[name]; c.Routed() && s != nil && !s.Direct {
			return r.up(kind, name, render.Attach(c, s))
		}
	default:
		return fmt.Errorf("unknown kind %q", kind)
	}
	return fmt.Errorf("no %s %s in the conf", kind, name)
}

// running reports whether the owner of a lease still uses it. A tenant's
// router has rules for the addresses of all its networks and services, so
// those stay in use until it stops.
func (r *Runner) running(kind, name string) bool {
	exists := func(kind, name string) bool {
		_, err := os.Stat(r.path(kind, name))
		return err == nil
	}
	switch kind {
	case conf.KindNetwork:
		return exists(kind, name) || exists(conf.KindRouter, conf.TenantOf(name))
	case conf.KindService, lease.VIP:
		service, _, _ := strings.Cut(name, "/")
		return exists(conf.KindService, service) || exists(conf.KindNetns, service) ||
			exists(conf.KindRouter, conf.TenantOf(service))
	}
	return exists(kind, name)
}

// tunnel reads wireguard gateway g's wg-quick file from where its unit's
// LoadCredential= put it. Its DNS= is for wg-quick's resolvconf, which
// cyac doesn't use: the gateway's resolver forwards to the .cygateway's
// DNS=, which cyac dns can read, and the root-only file it can't. So a
// file with DNS= needs DNS= in the .cygateway too, rather than queries
// quietly going somewhere the file didn't say.
func tunnel(g *conf.Gateway) (*render.Tunnel, error) {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return nil, errors.New("no $CREDENTIALS_DIRECTORY: the wg-quick file comes from the unit's LoadCredential=")
	}
	data, err := os.ReadFile(filepath.Join(dir, render.TunnelCredential))
	if err != nil {
		return nil, err
	}
	t, err := render.ParseWGQuick(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", g.Config, err)
	}
	if len(t.DNS) > 0 && g.DNS == "" {
		return nil, fmt.Errorf("%s says DNS = %s: set DNS= in %s.%s to use it (or another resolver)",
			g.Config, strings.Join(t.DNS, ", "), g.Name, conf.KindGateway)
	}
	return t, nil
}

// up clears an earlier run of kind/name, records p's Down, and runs its Up.
func (r *Runner) up(kind, name string, p render.Plan) error {
	if err := r.Stop(kind, name); err != nil {
		return err
	}
	if err := r.record(kind, name, p.Down); err != nil {
		return err
	}
	skip := "" // a rejoin that failed: the rest of its steps stay out too
	for _, s := range p.Up {
		if s.IfExists != "" {
			if s.IfExists == skip {
				continue
			}
			if _, err := os.Stat(s.IfExists); err != nil || r.Exec(s) != nil {
				skip = s.IfExists // whatever no longer fits stays out
			}
			continue
		}
		if err := r.Exec(s); err != nil {
			r.Stop(kind, name)
			return fmt.Errorf("%s: %w", strings.Join(s.Args, " "), err)
		}
	}
	return nil
}

// StopUnit is a unit's ExecStop or ExecStopPost: Stop, reported to the
// daemon for a box or service.
func (r *Runner) StopUnit(kind, name string) error {
	if !isWorkload(kind) {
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
// workload it first removes what its runtime left (see cleanup).
func (r *Runner) Stop(kind, name string) error {
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	var cleanupErr error
	if isWorkload(kind) {
		cleanupErr = r.cleanup(kind, name)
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
