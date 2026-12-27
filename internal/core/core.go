// Package core has what the daemon's plugins use of its core, and what the
// core uses of them. The core saves objects and reaches boxes, and doesn't
// know any plugin. See docs/specs/separable-features.md.
package core

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/run"
)

// Objects are the tenants, networks, services and boxes.
type Objects interface {
	Load() (*State, error)
	// Check returns why Apply would refuse c.
	Check(c Change) error
	// Apply saves c, and makes the host follow it. It returns the new state if
	// c is saved, also with ErrNotApplied.
	Apply(c Change) (*State, error)
	// View calls fn with the state while nothing can change it.
	View(fn func(*State) error) error
	// Observe calls o for every change. It must be called before the daemon
	// serves anything.
	Observe(o Observer)
}

// Change is a change of the objects and rules. The rules to a box go with it.
type Change struct {
	Version                   int64 // of the State that it is based on; 0: any
	AddTenants, RemoveTenants []string
	Put                       []conf.Object // new ones, and new settings of others
	Remove                    []conf.Key
	Purge                     bool // also destroy the disks of the removed boxes, and what plugins have for them
	// AddRules can have rules that exist, and RemoveRules rules that don't. A
	// rule that replaces another is only added if RemoveRules has the other.
	AddRules, RemoveRules []Rule
}

var (
	// ErrChanged is returned for a change of an older State than the current
	// one. Nothing is saved.
	ErrChanged = errors.New("something else changed meanwhile")
	// ErrNotApplied is returned if a change is saved, but the host doesn't
	// follow all of it. The next change tries again.
	ErrNotApplied = errors.New("saved, but not applied")
)

// Event is a Change with the states before and after it.
type Event struct {
	Change
	Before, After *State
}

// Observer has a function for each step of a change. Each can be nil. They run
// one after another, and must not call Check, Apply, View or Firewall.Set, which
// would wait for them.
type Observer struct {
	// Check can refuse a change.
	Check func(*Event) error
	// Remove deletes what a plugin has for what the change removes. It runs
	// before the change is saved. If it fails, nothing is saved, and the
	// change can be repeated.
	Remove func(*Event) error
	// Changed runs after the change is saved, and before Apply returns.
	Changed func(*Event) error
}

// Update applies the change that fn makes of the current state. If the state
// changes meanwhile, it asks fn again. after is nil if nothing is saved.
func Update(o Objects, fn func(*State) (Change, error)) (before, after *State, err error) {
	for {
		before, err := o.Load()
		if err != nil {
			return nil, nil, err
		}
		c, err := fn(before)
		if err != nil {
			return nil, nil, err
		}
		c.Version = before.Version
		if after, err := o.Apply(c); !errors.Is(err, ErrChanged) {
			return before, after, err
		}
	}
}

// Services controls and inspects systemd units for services.
type Services interface {
	// RestartService restarts or starts a service's units. With onlyRunning,
	// stopped units aren't started. wait works like Boxes.Start.
	RestartService(service string, onlyRunning, wait bool) error
	// ServiceUnits returns the units for each usable service in tenant that has
	// units.
	ServiceUnits(tenant string) (map[string][]Unit, error)
}

// Unit is a systemd unit.
type Unit struct {
	Name  string
	State string // systemd's ActiveState, such as active or failed
}

// ErrNotRunning is returned for a box that isn't running.
var ErrNotRunning = errors.New("the box is not running")

// Boxes starts and stops the boxes, and reaches the running ones.
type Boxes interface {
	State(box string) api.State
	// List returns usable boxes for tenant (or all tenants if empty), including
	// fields added by Describe.
	List(tenant string) ([]api.Box, error)
	// Start, Stop, and Restart wait for systemd to finish when wait is true;
	// otherwise they return once systemd accepts the job (avoiding proxy
	// timeouts).
	Start(box string, wait bool) error
	Stop(box string, wait bool) error
	Restart(box string, wait bool) error
	// Image has the defaults of the image that the box's disk was made from. It
	// is nil before the first start.
	Image(box string) *box.Record
	Dial(box string, port uint16) (net.Conn, error)
	// Listen takes the connections that the box makes to a vsock port. They end
	// with the box, but not the listener.
	Listen(box string, port uint32) (net.Listener, error)
	// Observe calls fn whenever a box's runtime state phase changes, or is
	// recovered at daemon startup. It must be called before the daemon serves
	// anything.
	Observe(fn func(box string, st api.State))
	// AddFiles has fn say which files each running box should have. If fn
	// fails, the box keeps the files it has. It must be called before the
	// daemon serves anything, and so must Describe.
	AddFiles(fn func(box string) ([]File, error))
	// SyncFiles writes the files now. Otherwise, it takes up to 5 seconds.
	SyncFiles()
	// Describe has fn add to the list of boxes that the API returns.
	Describe(fn func([]api.Box) error)
	// DescribeExt registers a named extension on api.Box.Extensions. Returning
	// (nil, nil) omits the key.
	DescribeExt(name string, fn func(st *State, b *conf.Box) (any, error))
	Metrics(box string) (api.Metrics, error)
	// Command prepares an exec.Cmd to run args inside a running box.
	Command(box string, args []string, root bool, term string) (*exec.Cmd, error)
	BalloonInfo(box string) (driver.BalloonInfo, error)
	ResizeBalloon(box string, bytes uint64) error
	// Export and Import read and write the disks of a box. An import is for a
	// box that is saved after it.
	Export(box string) (*run.Export, error)
	Import(box string) (*run.Import, error)
}

// File is a file that the daemon writes into a box.
type File struct {
	Path          string
	Mode, DirMode os.FileMode
	Data          []byte
}

// Plugin is a feature of the daemon.
type Plugin interface {
	// Routes adds to the API, and to the pages on an endpoint's root domain. What
	// serves the pages refuses requests that another origin started.
	Routes(api, pages *http.ServeMux)
	// Run works until ctx ends. It returns nil at once if it has nothing to do.
	Run(ctx context.Context) error
}

// SetDefaultImage gives a new object that is a box without an Image= the default
// one. A disk that a removed box of that name left stays as it is: with an
// Image=, it could be reseeded.
func SetDefaultImage(boxes Boxes, o *conf.Object) {
	if o.Kind == conf.KindBox && len(o.Get("Image")) == 0 && boxes.Image(o.Name) == nil {
		o.Set("Image", conf.DefaultImage)
	}
}
