package run

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/driver"
)

// fakeRuntime records the machine it started; the workload exits at once.
type fakeRuntime struct {
	name      string
	kind      driver.LinkKind
	missing    bool
	cleanupErr error
	started    *driver.Machine
	cleanedUp []string
}

func (f *fakeRuntime) Name() string { return f.name }
func (f *fakeRuntime) Available() error {
	if f.missing {
		return errors.New("not here")
	}
	return nil
}
func (f *fakeRuntime) LinkKind() driver.LinkKind                              { return f.kind }
func (f *fakeRuntime) Start(m *driver.Machine) error                          { f.started = m; return nil }
func (f *fakeRuntime) Stop(*driver.Machine) error                             { return nil }
func (f *fakeRuntime) Running(*driver.Machine) bool                           { return false }
func (f *fakeRuntime) Cleanup(m *driver.Machine) error {
	f.cleanedUp = append(f.cleanedUp, m.RunDir)
	return f.cleanupErr
}
func (f *fakeRuntime) Command(*driver.Machine, []string) (*exec.Cmd, error)   { return nil, nil }
func (f *fakeRuntime) Dial(*driver.Machine, netip.AddrPort) (net.Conn, error) { return nil, nil }
func (f *fakeRuntime) Metrics(*driver.Machine) (api.Metrics, error)           { return api.Metrics{}, nil }

const testMachineID = "0123456789abcdef0123456789abcdef"

// seeded pretends name's disk was seeded from an image with these defaults,
// and testMachineID unless meta has another.
func seeded(t *testing.T, dir, name, meta string) {
	t.Helper()
	if !strings.Contains(meta, "machine_id") {
		meta = strings.Replace(meta, "{", `{"machine_id":"`+testMachineID+`",`, 1)
	}
	if err := os.MkdirAll(filepath.Join(dir, "disks", name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "disks", name, "image.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeZFS puts a zfs on PATH that logs its arguments and says every zvol
// is 1 GiB, or, without zvols, that there are none, and returns the log.
func fakeZFS(t *testing.T, zvols bool) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	get := "echo 1073741824"
	if !zvols {
		get = "{ echo dataset does not exist >&2; exit 1; }"
	}
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n[ \"$1\" = get ] && " + get + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "zfs"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

func workloadRunner(t *testing.T, files map[string]string, rts ...driver.Runtime) (*Runner, *fake) {
	t.Helper()
	r, f := runner(t, files)
	r.State, r.Dataset, r.Runtimes = t.TempDir(), "tank/cyac", rts
	return r, f
}

const sealed = "[Network]\n"

func TestBox(t *testing.T) {
	vm := &fakeRuntime{name: "cloud-hypervisor", kind: driver.Tap}
	r, f := workloadRunner(t, map[string]string{
		"default/lab.cynetwork": sealed,
		"default/a.cybox":       "[Box]\nImage=img\nExec=/bin/app --x\nEnv=B=2\nMemory=2G\nNetwork=lab\n",
	}, vm, &fakeRuntime{name: "runc"})
	zfs := fakeZFS(t, true)
	seeded(t, r.State, "a", `{"init":["/sbin/init"],"env":["A=1"],"run_as":"app","cwd":"/srv"}`)

	if err := r.Start(context.Background(), "cybox", "a"); err != nil {
		t.Fatal(err)
	}
	m := vm.started
	if m == nil {
		t.Fatal("not started")
	}
	if m.Init.MachineID != testMachineID {
		t.Errorf("machine ID %q, want the one kept next to the disk", m.Init.MachineID)
	}
	if m.Link.HostIface != "cyb0-3" || m.Link.Netns != "" || m.MAC != "02:c7:ac:00:00:03" {
		t.Errorf("link %+v, mac %s", m.Link, m.MAC)
	}
	if m.Addr.Gateway.IsValid() || m.Init.DNS != "" {
		t.Errorf("addr %+v: a sealed network has no gateway and no resolver", m.Addr)
	}
	if !slices.Equal(m.Init.Args, []string{"/bin/app", "--x"}) || m.Init.Mode != "command" ||
		!slices.Equal(m.Init.Env, []string{"A=1", "B=2"}) || m.Init.User != "app" || m.Init.Cwd != "/srv" {
		t.Errorf("init %+v", m.Init)
	}
	if m.CPUs != 1 || m.MemMiB != 2048 {
		t.Errorf("cpus %d, mem %d", m.CPUs, m.MemMiB)
	}
	// The 1 GiB zvol grows to the default 50 GiB DiskSize.
	if m.Disk != "/dev/zvol/tank/cyac/boxes/a/root" {
		t.Errorf("disk %s", m.Disk)
	}
	if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize=53687091200 tank/cyac/boxes/a/root\n") {
		t.Errorf("zvol not grown: %s", calls)
	}
	if f.ran[0] != "ip tuntap add dev cyb0-3 mode tap" {
		t.Errorf("plan ran %q", f.ran)
	}

	if err := r.Stop("cybox", "a"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(vm.cleanedUp, m.RunDir) {
		t.Errorf("cleanup missed %s: %v", m.RunDir, vm.cleanedUp)
	}
	if _, err := os.Stat(m.RunDir); !os.IsNotExist(err) {
		t.Errorf("run dir left: %v", err)
	}
}

// A box's data disk is sized by DataSize=, or else by DiskSize=, or else
// by the default.
func TestBoxDataSize(t *testing.T) {
	for _, tc := range []struct{ keys, want string }{
		{"", "53687091200"},
		{"DiskSize=20G\n", "21474836480"},
		{"DiskSize=20G\nDataSize=30G\n", "32212254720"},
	} {
		r, _ := workloadRunner(t, map[string]string{
			"default/lab.cynetwork": sealed,
			"default/a.cybox":       "[Box]\nImage=img\nNetwork=lab\n" + tc.keys,
		}, &fakeRuntime{name: "cloud-hypervisor", kind: driver.Tap})
		zfs := fakeZFS(t, true)
		// The ext4 already fills the zvol, so only the zvol grows.
		dumpe2fs := "#!/bin/sh\necho 'Block count: 1099511627776'\necho 'Block size: 4096'\n"
		if err := os.WriteFile(filepath.Join(filepath.Dir(zfs), "dumpe2fs"), []byte(dumpe2fs), 0o755); err != nil {
			t.Fatal(err)
		}
		seeded(t, r.State, "a", `{"name":"a","init":["/sbin/init"],"kept_volumes":["/home"]}`)
		if err := r.Start(context.Background(), "cybox", "a"); err != nil {
			t.Fatal(err)
		}
		if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize="+tc.want+" tank/cyac/boxes/a/data\n") {
			t.Errorf("%q: data disk not grown to %s: %s", tc.keys, tc.want, calls)
		}
	}
}

// A box without Image= starts from the disk it has, and can't start
// without one.
func TestBoxNoImage(t *testing.T) {
	r, _ := workloadRunner(t, map[string]string{
		"default/lab.cynetwork": sealed,
		"default/a.cybox":       "[Box]\nNetwork=lab\n",
	}, &fakeRuntime{name: "cloud-hypervisor", kind: driver.Tap})
	fakeZFS(t, false)
	if err := r.Start(context.Background(), "cybox", "a"); err == nil || !strings.Contains(err.Error(), "Image=") {
		t.Fatalf("got %v, want a missing Image= error", err)
	}
	seeded(t, r.State, "a", `{"init":["/sbin/init"]}`)
	fakeZFS(t, true)
	if err := r.Start(context.Background(), "cybox", "a"); err != nil {
		t.Fatal(err)
	}
}

func TestService(t *testing.T) {
	rc := &fakeRuntime{name: "runc", kind: driver.Netns}
	r, _ := workloadRunner(t, map[string]string{
		"default/out.cygateway":   "[Gateway]\nKind=direct\nDNS=9.9.9.9\n",
		"default/dev.cynetwork":   "[Network]\nAttach=service:proxy\n",
		"default/proxy.cyservice": "[Service]\nImage=img\nRuntime=runc\nGateway=out\nSecret=KEY:/k\n",
	}, &fakeRuntime{name: "vm"}, rc)
	fakeZFS(t, true)
	seeded(t, filepath.Join(r.State, "services"), "proxy", `{"init":["/proxy"],"mode":"command"}`)

	if err := r.Start(context.Background(), "cyservice", "proxy"); err == nil {
		t.Error("started without $CREDENTIALS_DIRECTORY")
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/credentials/cyservice@proxy.service")
	if err := r.Start(context.Background(), "cyservice", "proxy"); err != nil {
		t.Fatal(err)
	}
	m := rc.started
	want := driver.Link{Netns: "/run/netns/cysvc-proxy"}
	if !reflect.DeepEqual(m.Link, want) || m.Secrets != "/run/credentials/cyservice@proxy.service" || m.Init.DNS != "10.42.255.0" { // its gateway end
		t.Errorf("link %+v, secrets %q, dns %q", m.Link, m.Secrets, m.Init.DNS)
	}
	if m.Disk != "/dev/zvol/tank/cyac/services/proxy/root" {
		t.Errorf("service disk %s is outside the services dataset", m.Disk)
	}
}

// A box whose zvol exists without its saved image defaults is left alone,
// never destroyed and reseeded.
func TestBoxKeepsUnknownDisk(t *testing.T) {
	r, _ := workloadRunner(t, map[string]string{
		"default/lab.cynetwork": sealed,
		"default/a.cybox":       "[Box]\nImage=img\nNetwork=lab\n",
	}, &fakeRuntime{name: "cloud-hypervisor", kind: driver.Tap})
	zfs := fakeZFS(t, true)
	if err := r.Start(context.Background(), "cybox", "a"); err == nil || !strings.Contains(err.Error(), "exists but") {
		t.Fatalf("got %v, want a refusal", err)
	}
	if calls, _ := os.ReadFile(zfs); strings.Contains(string(calls), "destroy") || strings.Contains(string(calls), "create") {
		t.Errorf("touched the zvol: %s", calls)
	}
}

// A box runs under a VM unless it asks for another runtime: no KVM means
// it doesn't start, not that it lands in runc.
func TestBoxRuntime(t *testing.T) {
	vm := &fakeRuntime{name: "cloud-hypervisor", kind: driver.Tap, missing: true}
	rc := &fakeRuntime{name: "runc", kind: driver.Netns}
	r, _ := workloadRunner(t, map[string]string{
		"default/lab.cynetwork": sealed,
		"default/a.cybox":       "[Box]\nNetwork=lab\n",
		"default/b.cybox":       "[Box]\nNetwork=lab\nRuntime=runc\n",
	}, vm, rc)
	fakeZFS(t, true)
	seeded(t, r.State, "a", `{"init":["/sbin/init"]}`)
	seeded(t, r.State, "b", `{"init":["/sbin/init"]}`)

	if err := r.Start(context.Background(), "cybox", "a"); err == nil || !strings.Contains(err.Error(), "Runtime=runc") {
		t.Errorf("got %v, want a refusal that names Runtime=runc", err)
	}
	if rc.started != nil {
		t.Fatal("fell back to runc")
	}
	if err := r.Start(context.Background(), "cybox", "b"); err != nil || rc.started == nil {
		t.Errorf("Runtime=runc: %v", err)
	}
	t.Setenv("CYAC_RUNTIME", "nope")
	if err := r.Start(context.Background(), "cybox", "a"); err == nil || !strings.Contains(err.Error(), `no runtime "nope"`) {
		t.Errorf("ignored CYAC_RUNTIME: %v", err)
	}
}

// A service runs under gVisor unless its file names runc, never falls
// back to runc on its own, and never runs in a VM.
func TestServiceRuntime(t *testing.T) {
	for _, tc := range []struct{ runtime, want string }{
		{"", "set Runtime=runc"},
		{"Runtime=cloud-hypervisor\n", "runsc or runc"},
	} {
		r, _ := workloadRunner(t, map[string]string{
			"default/out.cygateway":   "[Gateway]\nKind=direct\n",
			"default/dev.cynetwork":   "[Network]\nAttach=service:proxy\n",
			"default/proxy.cyservice": "[Service]\nImage=img\n" + tc.runtime + "Gateway=out\n",
		}, &fakeRuntime{name: "cloud-hypervisor"}, &fakeRuntime{name: "runc", kind: driver.Netns})
		if err := r.Start(context.Background(), "cyservice", "proxy"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.runtime, err, tc.want)
		}
	}
}

func TestReseedWhy(t *testing.T) {
	st := box.Store{Dir: t.TempDir()}
	if err := os.MkdirAll(st.Files("a"), 0o700); err != nil {
		t.Fatal(err)
	}
	// img:1 has moved on to sha256:new; img:offline can't be resolved.
	resolveID = func(_ context.Context, ref string) (string, string, error) {
		if ref == "img:offline" {
			return "", "", errors.New("offline")
		}
		return "sha256:new", ref + "@sha256:pinned", nil
	}
	t.Cleanup(func() { resolveID = box.ResolveID })
	old := &box.Record{Name: "a", Image: "img:1"}
	kept := &box.Record{Name: "a", Image: "img:1", Defaults: box.Defaults{KeepRoot: true}}
	seeded := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:old"}
	current := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:new"}
	offline := &box.Record{Name: "a", Image: "img:offline", ImageID: "sha256:old"}
	for _, tc := range []struct {
		name   string
		w      conf.Workload
		b      *box.Record
		reseed bool
	}{
		{"same image, no ID", conf.Workload{Image: "img:1"}, old, false},
		{"tag moved", conf.Workload{Image: "img:1"}, seeded, true},
		{"tag still there", conf.Workload{Image: "img:1"}, current, false},
		{"registry unreachable", conf.Workload{Image: "img:offline"}, offline, false},
		{"tag moved, Root=keep", conf.Workload{Image: "img:1", Root: "keep"}, seeded, false},
		{"tag moved, volumes not filled yet", conf.Workload{Image: "img:1"}, &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:old", FillFrom: "a.prev"}, false},
		{"no image", conf.Workload{}, old, false},
		{"unknown seed image", conf.Workload{Image: "img:2"}, &box.Record{Name: "a"}, false},
		{"changed", conf.Workload{Image: "img:2"}, old, true},
		{"Root=keep", conf.Workload{Image: "img:2", Root: "keep"}, old, false},
		{"label keeps", conf.Workload{Image: "img:2"}, kept, false},
		{"Root=replace over label", conf.Workload{Image: "img:2", Root: "replace"}, kept, true},
	} {
		why, pinned, err := reseedWhy(context.Background(), st, "a", tc.w, tc.b)
		wantPin := ""
		if tc.reseed && tc.w.Image == tc.b.Image {
			wantPin = tc.w.Image + "@sha256:pinned"
		}
		if err != nil || (why != "") != tc.reseed || pinned != wantPin {
			t.Errorf("%s: got %q, %q, %v, want reseed %v, pinned %q", tc.name, why, pinned, err, tc.reseed, wantPin)
		}
	}
	// cyac reseed --force overrides keep, even for the same image.
	if err := os.WriteFile(reseedPath(st, "a"), []byte("force"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why, _, err := reseedWhy(context.Background(), st, "a", conf.Workload{Image: "img:1", Root: "keep"}, kept); err != nil || why == "" {
		t.Errorf("forced: got %q, %v", why, err)
	}
}

func TestCleanupPreservesRunDirOnError(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{State: dir, Runtimes: []driver.Runtime{&fakeRuntime{name: "runc", cleanupErr: errors.New("still mounted")}}}
	runDir := r.bare(conf.KindBox, "a").RunDir
	sentinel := filepath.Join(runDir, "keep")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.cleanup(conf.KindBox, "a")
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("expected %s to remain after cleanup error: %v", sentinel, err)
	}
}
