package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/render"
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

func runner(t *testing.T, conf map[string]string) (*Runner, *fake) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range conf {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := &fake{}
	return &Runner{Conf: dir, Dir: filepath.Join(t.TempDir(), "run"), Leases: filepath.Join(t.TempDir(), "leases"), Exec: f.exec}, f
}

const direct = "[Network]\nRoute=default service:direct\n"

// Stop runs what Start recorded, even after the file is gone.
func TestStartStop(t *testing.T) {
	r, f := runner(t, map[string]string{"default/dev.cynetwork": direct})
	if err := r.Start(context.Background(), "cynetwork", "dev"); err != nil {
		t.Fatal(err)
	}
	if len(f.ran) == 0 || f.ran[0] != "ip link add cyn0 type bridge" {
		t.Fatalf("Up ran %q", f.ran)
	}
	if err := os.Remove(filepath.Join(r.Conf, "default/dev.cynetwork")); err != nil {
		t.Fatal(err)
	}
	f.ran = nil
	if err := r.Stop("cynetwork", "dev"); err != nil {
		t.Fatal(err)
	}
	want := []string{"ip link del cyn0", "nft delete table inet cyn-dev", "ip link del cynl0"}
	if strings.Join(f.ran, "\n") != strings.Join(want, "\n") {
		t.Errorf("Down ran %q, want %q", f.ran, want)
	}
	f.ran = nil
	if err := r.Stop("cynetwork", "dev"); err != nil || len(f.ran) != 0 {
		t.Errorf("second Stop ran %q, %v", f.ran, err)
	}
}

// A failed Up is undone, and the record goes with it.
func TestStartFails(t *testing.T) {
	r, f := runner(t, map[string]string{"default/dev.cynetwork": direct})
	f.fail = "ip -n cyrt-default route add"
	err := r.Start(context.Background(), "cyrouter", "default")
	if err == nil || !strings.Contains(err.Error(), "route add unreachable default") {
		t.Fatalf("err = %v", err)
	}
	if last := f.ran[len(f.ran)-1]; last != "ip netns del cyrt-default" {
		t.Errorf("last step %q, want the netns removed", last)
	}
	if _, err := os.Stat(r.path("cyrouter", "default")); !os.IsNotExist(err) {
		t.Errorf("record left behind: %v", err)
	}
}

// A start after a crash first clears what the crashed run left.
func TestStartClearsOld(t *testing.T) {
	r, f := runner(t, map[string]string{"default/dev.cynetwork": direct})
	if err := r.Start(context.Background(), "cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	f.ran = nil
	if err := r.Start(context.Background(), "cyrouter", "default"); err != nil {
		t.Fatal(err)
	}
	if add, del := slices.Index(f.ran, "ip netns add cyrt-default"), slices.Index(f.ran, "ip netns del cyrt-default"); del < 0 || add < del {
		t.Errorf("ran %q", f.ran)
	}
}

func TestStartRefuses(t *testing.T) {
	r, f := runner(t, map[string]string{
		"default/bad.cynetwork": "[Network]\nRoute=default service:gone\n",
	})
	for _, tc := range []struct{ kind, name, want string }{
		{"cynetwork", "bad", "gone"},
		{"cynetwork", "nope", "no cynetwork nope"},
		{"cybox", "a", "no cybox a"},
		{"cyfoo", "a", "unknown kind"},
	} {
		if err := r.Start(context.Background(), tc.kind, tc.name); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Start(%s, %s) = %v, want %q", tc.kind, tc.name, err, tc.want)
		}
	}
	if err := r.Stop("cynetwork", "../x"); err == nil {
		t.Error("Stop took a path as a name")
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %q", f.ran)
	}
}

// A rejoin runs only if its path exists, and one that fails skips the
// rest of its steps without failing the plan.
func TestRejoin(t *testing.T) {
	r, f := runner(t, nil)
	here, gone := t.TempDir(), filepath.Join(t.TempDir(), "gone")
	f.fail = "add"
	p := render.Plan{Up: []render.Step{
		{Args: []string{"add", "a"}, IfExists: here},
		{Args: []string{"addr", "a"}, IfExists: here},
		{Args: []string{"set", "b"}, IfExists: gone},
		{Args: []string{"set", "c"}},
	}}
	if err := r.up("cynetwork", "x", p); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.ran, "; "); got != "add a; set c" {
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
