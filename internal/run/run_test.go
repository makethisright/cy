package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/lease"
	"github.com/makethisright/cradle/internal/render"
)

// fake records the commands it is asked to run, and fails the ones that
// start with fail.
type fake struct {
	ran  []string
	fail string
}

func (f *fake) exec(s render.Step) error {
	cmd := strings.Join(s.Args, " ")
	f.ran = append(f.ran, cmd)
	if f.fail != "" && strings.HasPrefix(cmd, f.fail) {
		return errors.New("boom")
	}
	return nil
}

// runner has the objects in files, from <name>.<kind> to content, in the
// default tenant.
func runner(t *testing.T, files map[string]string) (*Runner, *fake) {
	t.Helper()
	var objs []conf.Object
	for file, content := range files {
		name, kind, _ := strings.Cut(file, ".")
		settings, err := conf.Parse(kind, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, conf.Object{Kind: kind, Name: name, Settings: settings})
	}
	c, probs := conf.Build(objs)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	if err := (lease.Pools{}).Assign(c, nil); err != nil {
		t.Fatal(err)
	}
	f := &fake{}
	return &Runner{
		Load: func(context.Context, string, string) (*conf.Config, error) { return c, nil },
		Dir:  filepath.Join(t.TempDir(), "run"), Exec: f.exec,
	}, f
}

const direct = "[Network]\nRoute=default service:direct\n"

// Stop runs what Start recorded, without the daemon.
func TestStartStop(t *testing.T) {
	r, f := runner(t, map[string]string{"dev.network": direct})
	if err := r.Start(context.Background(), "network", "dev"); err != nil {
		t.Fatal(err)
	}
	if len(f.ran) == 0 || f.ran[0] != "ip link add crn0 type bridge" {
		t.Fatalf("Up ran %q", f.ran)
	}
	r.Load, f.ran = nil, nil
	if err := r.Stop("network", "dev"); err != nil {
		t.Fatal(err)
	}
	want := []string{"ip link del crn0", "nft delete table inet cradle-net-dev", "ip link del crnl0"}
	if strings.Join(f.ran, "\n") != strings.Join(want, "\n") {
		t.Errorf("Down ran %q, want %q", f.ran, want)
	}
	f.ran = nil
	if err := r.Stop("network", "dev"); err != nil || len(f.ran) != 0 {
		t.Errorf("second Stop ran %q, %v", f.ran, err)
	}
}

// A failed Up is undone, and the record goes with it.
func TestStartFails(t *testing.T) {
	r, f := runner(t, map[string]string{"dev.network": direct})
	f.fail = "ip -n cradle-rt-default route add"
	err := r.Start(context.Background(), "router", "default")
	if err == nil || !strings.Contains(err.Error(), "route add unreachable default") {
		t.Fatalf("err = %v", err)
	}
	if last := f.ran[len(f.ran)-1]; last != "ip netns del cradle-rt-default" {
		t.Errorf("last step %q, want the netns removed", last)
	}
	if _, err := os.Stat(r.path("router", "default")); !os.IsNotExist(err) {
		t.Errorf("record left behind: %v", err)
	}
}

// A start after a crash first clears what the crashed run left.
func TestStartClearsOld(t *testing.T) {
	r, f := runner(t, map[string]string{"dev.network": direct})
	if err := r.Start(context.Background(), "router", "default"); err != nil {
		t.Fatal(err)
	}
	f.ran = nil
	if err := r.Start(context.Background(), "router", "default"); err != nil {
		t.Fatal(err)
	}
	if add, del := slices.Index(f.ran, "ip netns add cradle-rt-default"), slices.Index(f.ran, "ip netns del cradle-rt-default"); del < 0 || add < del {
		t.Errorf("ran %q", f.ran)
	}
}

// A reload replaces the rules of a running router, and leaves the router up
// if that fails.
func TestReload(t *testing.T) {
	ctx := context.Background()
	r, f := runner(t, map[string]string{"dev.network": direct})
	if err := r.Reload(ctx, "router", "default"); err == nil || !strings.Contains(err.Error(), "isn't running") {
		t.Errorf("reload of a stopped router: %v", err)
	}
	for _, kind := range []string{"router", "network"} {
		name := map[string]string{"router": "default", "network": "dev"}[kind]
		if err := r.Start(ctx, kind, name); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Reload(ctx, "network", "dev"); err == nil {
		t.Error("reloaded a network")
	}
	f.ran = nil
	if err := r.Reload(ctx, "router", "default"); err != nil {
		t.Fatal(err)
	}
	want := []string{"ip netns exec cradle-rt-default nft -f -"}
	if !slices.Equal(f.ran, want) {
		t.Errorf("ran %q, want %q", f.ran, want)
	}
	f.fail = "ip netns exec cradle-rt-default nft"
	if err := r.Reload(ctx, "router", "default"); err == nil || !r.Started("router", "default") {
		t.Errorf("after a failed reload: %v, started %v", err, r.Started("router", "default"))
	}
}

func TestStartRefuses(t *testing.T) {
	r, f := runner(t, nil)
	refuses := func(kind, name, want string) {
		t.Helper()
		if err := r.Start(context.Background(), kind, name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Start(%s, %s) = %v, want %q", kind, name, err, want)
		}
	}
	refuses("network", "nope", "no network nope")
	refuses("box", "a", "no box a")
	refuses("cyfoo", "a", "unknown kind")
	r.Load = func(context.Context, string, string) (*conf.Config, error) { return nil, errors.New("it is invalid") }
	refuses("network", "bad", "it is invalid")
	if err := r.Stop("network", "../x"); err == nil {
		t.Error("Stop took a path as a name")
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %q", f.ran)
	}
}

// A rejoin runs only if its IfExists path exists and its Unless path
// doesn't, and one that fails skips the rest of its steps without failing
// the plan.
func TestRejoin(t *testing.T) {
	r, f := runner(t, nil)
	here, gone := t.TempDir(), filepath.Join(t.TempDir(), "gone")
	f.fail = "add"
	p := render.Plan{Up: []render.Step{
		{Args: []string{"add", "a"}, IfExists: here},
		{Args: []string{"addr", "a"}, IfExists: here},
		{Args: []string{"set", "b"}, IfExists: gone},
		{Args: []string{"set", "c"}},
		{Args: []string{"set", "d"}, IfExists: r.Dir, Unless: here},
		{Args: []string{"set", "e"}, IfExists: r.Dir},
		{Args: []string{"set", "f"}, IfExists: here, Unless: gone},
	}}
	if err := r.up("network", "x", p); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.ran, "; "); got != "add a; set c; set f" {
		t.Fatalf("ran %q", got)
	}
}

func TestCommandErrorCarriesStderr(t *testing.T) {
	var log strings.Builder
	err := Command(&log)(render.Step{Args: []string{"sh", "-c", "echo out; echo 'no such device' >&2; exit 3"}})
	if err == nil || err.Error() != "exit status 3: no such device" {
		t.Fatalf("err = %v", err)
	}
	if !strings.HasSuffix(log.String(), "\nout\nno such device\n") {
		t.Fatalf("log = %q", log.String())
	}
}
