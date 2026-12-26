package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
)

// fakeRuntime records the machine it started; the workload exits at once.
type fakeRuntime struct {
	driver.Runtime
	started *driver.Machine
}

func (f *fakeRuntime) Available() error              { return nil }
func (f *fakeRuntime) Start(m *driver.Machine) error { f.started = m; return nil }
func (f *fakeRuntime) Running(*driver.Machine) bool  { return false }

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

func workloadRunner(t *testing.T, files map[string]string) (*Runner, *fake, *fakeRuntime) {
	t.Helper()
	r, f := runner(t, files)
	vm := &fakeRuntime{}
	r.State, r.Dataset, r.Runtime = t.TempDir(), "tank/cradle", vm
	return r, f, vm
}

const sealed = "[Network]\n"

func TestBox(t *testing.T) {
	r, f, vm := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nExec=/bin/app --x\nEnv=B=2\nMemory=2G\nNetwork=lab\n",
	})
	zfs := fakeZFS(t, true)
	seeded(t, r.State, "a", `{"init":["/sbin/init"],"env":["A=1"],"run_as":"app","cwd":"/srv"}`)

	if err := r.Start(context.Background(), "box", "a"); err != nil {
		t.Fatal(err)
	}
	m := vm.started
	if m == nil {
		t.Fatal("not started")
	}
	if m.Init.MachineID != testMachineID {
		t.Errorf("machine ID %q, want the one kept next to the disk", m.Init.MachineID)
	}
	if m.Tap != "crb0-3" || m.MAC != "02:c7:ac:00:00:03" {
		t.Errorf("tap %s, mac %s", m.Tap, m.MAC)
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
	if m.Disk != "/dev/zvol/tank/cradle/boxes/a/root" {
		t.Errorf("disk %s", m.Disk)
	}
	if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize=53687091200 tank/cradle/boxes/a/root\n") {
		t.Errorf("zvol not grown: %s", calls)
	}
	if f.ran[0] != "ip tuntap add dev crb0-3 mode tap" {
		t.Errorf("plan ran %q", f.ran)
	}

	if err := r.Stop("box", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.RunDir); !os.IsNotExist(err) {
		t.Errorf("run dir left: %v", err)
	}
}

// A stop while a box's disks are prepared ends the start without an error
// and without a VM.
func TestBoxStopWhilePreparing(t *testing.T) {
	r, _, vm := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nNetwork=lab\n",
	})
	fakeZFS(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Start(ctx, "box", "a"); err != nil || vm.started != nil {
		t.Errorf("got %v, started %v", err, vm.started)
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
		r, _, _ := workloadRunner(t, map[string]string{
			"lab.network": sealed,
			"a.box":       "[Box]\nImage=img\nNetwork=lab\n" + tc.keys,
		})
		zfs := fakeZFS(t, true)
		// The ext4 already fills the zvol, so only the zvol grows.
		dumpe2fs := "#!/bin/sh\necho 'Block count: 1099511627776'\necho 'Block size: 4096'\n"
		if err := os.WriteFile(filepath.Join(filepath.Dir(zfs), "dumpe2fs"), []byte(dumpe2fs), 0o755); err != nil {
			t.Fatal(err)
		}
		seeded(t, r.State, "a", `{"name":"a","init":["/sbin/init"],"kept_volumes":["/home"]}`)
		if err := r.Start(context.Background(), "box", "a"); err != nil {
			t.Fatal(err)
		}
		if calls, _ := os.ReadFile(zfs); !strings.Contains(string(calls), "set volsize="+tc.want+" tank/cradle/boxes/a/data\n") {
			t.Errorf("%q: data disk not grown to %s: %s", tc.keys, tc.want, calls)
		}
	}
}

// A box without Image= starts from the disk it has, and can't start
// without one.
func TestBoxNoImage(t *testing.T) {
	r, _, _ := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nNetwork=lab\n",
	})
	fakeZFS(t, false)
	if err := r.Start(context.Background(), "box", "a"); err == nil || !strings.Contains(err.Error(), "Image=") {
		t.Fatalf("got %v, want a missing Image= error", err)
	}
	seeded(t, r.State, "a", `{"init":["/sbin/init"]}`)
	fakeZFS(t, true)
	if err := r.Start(context.Background(), "box", "a"); err != nil {
		t.Fatal(err)
	}
}

// A disk copied by hand comes with the image.json of another box, or with one
// that has no name. Neither makes the box touch another's disks.
func TestBoxCopiedDisk(t *testing.T) {
	for _, meta := range []string{
		`{"name":"b","init":["/sbin/init"],"kept_volumes":["/home"]}`,
		`{"init":["/sbin/init"],"kept_volumes":["/home"]}`,
	} {
		r, _, _ := workloadRunner(t, map[string]string{
			"lab.network": sealed,
			"a.box":       "[Box]\nNetwork=lab\n",
		})
		zfs := fakeZFS(t, true)
		dumpe2fs := "#!/bin/sh\necho 'Block count: 1099511627776'\necho 'Block size: 4096'\n"
		if err := os.WriteFile(filepath.Join(filepath.Dir(zfs), "dumpe2fs"), []byte(dumpe2fs), 0o755); err != nil {
			t.Fatal(err)
		}
		seeded(t, r.State, "a", meta)
		if err := r.Start(context.Background(), "box", "a"); err != nil {
			t.Fatal(err)
		}
		calls, _ := os.ReadFile(zfs)
		if !strings.Contains(string(calls), " tank/cradle/boxes/a/data\n") || strings.Contains(string(calls), "boxes/b") || strings.Contains(string(calls), "boxes//") {
			t.Errorf("%s: %s", meta, calls)
		}
	}
}

// A box whose zvol exists without its saved image defaults is left alone,
// never destroyed and reseeded.
func TestBoxKeepsUnknownDisk(t *testing.T) {
	r, _, _ := workloadRunner(t, map[string]string{
		"lab.network": sealed,
		"a.box":       "[Box]\nImage=img\nNetwork=lab\n",
	})
	zfs := fakeZFS(t, true)
	if err := r.Start(context.Background(), "box", "a"); err == nil || !strings.Contains(err.Error(), "exists but") {
		t.Fatalf("got %v, want a refusal", err)
	}
	if calls, _ := os.ReadFile(zfs); strings.Contains(string(calls), "destroy") || strings.Contains(string(calls), "create") {
		t.Errorf("touched the zvol: %s", calls)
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
		{"changed, volumes not filled yet", conf.Workload{Image: "img:2"}, &box.Record{Name: "a", Image: "img:1", FillFrom: box.Prev}, false},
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
	// cradle reseed --force overrides keep, even for the same image.
	if err := os.WriteFile(reseedPath(st, "a"), []byte("force"), 0o600); err != nil {
		t.Fatal(err)
	}
	if why, _, err := reseedWhy(context.Background(), st, "a", conf.Workload{Image: "img:1", Root: "keep"}, kept); err != nil || why == "" {
		t.Errorf("forced: got %q, %v", why, err)
	}
	// While volumes aren't filled, only --force --destructive is let
	// through, both when asked for and on start.
	filling := &box.Record{Name: "a", Image: "img:1", ImageID: "sha256:old", FillFrom: box.Prev}
	if err := saveImage(imagePath(st, "a"), filling); err != nil {
		t.Fatal(err)
	}
	r := &Runner{State: st.Dir}
	for _, tc := range []struct {
		req  api.Reseed
		mark string
		ok   bool
	}{
		{api.Reseed{}, "", false},
		{api.Reseed{Force: true}, "force", false},
		{api.Reseed{Destructive: true}, "", false},
		{api.Reseed{Force: true, Destructive: true}, "", true},
	} {
		if err := r.MarkReseed("a", tc.req); (err == nil) != tc.ok {
			t.Errorf("%+v while filling: %v", tc.req, err)
		}
		if !tc.ok { // a marker left from before
			if err := os.WriteFile(reseedPath(st, "a"), []byte(tc.mark), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if why, _, err := reseedWhy(context.Background(), st, "a", conf.Workload{Image: "img:1"}, filling); err != nil || (why != "") != tc.ok {
			t.Errorf("start after %+v while filling: got %q, %v", tc.req, why, err)
		}
	}
}

// A start after a reseed was cut short finishes or repeats it, and keeps
// the user's disk as prev either way. zfs is a fake whose zvols are files.
func TestReseedCutShort(t *testing.T) {
	bin, dev, dir := t.TempDir(), t.TempDir(), t.TempDir()
	write := func(path, data string) {
		t.Helper()
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(data), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	// $CUT fails the rename of new to root, before or after it happens.
	write(filepath.Join(bin, "zfs"), `#!/bin/sh
cd `+dev+`
for l; do :; done
case "$1" in
get|list)
	case "$*" in *mounted*) echo yes; exit ;; esac
	[ -f "$l" ] || { echo "dataset does not exist" >&2; exit 1; }
	case "$l" in images/*) echo 1 ;; *) echo 107374182400 ;; esac ;;
clone) echo -n new > "$l" ;;
rename)
	case "$CUT$2" in before*/new) exit 1 ;; esac
	mv "$2" "$3"
	case "$CUT$2" in after*/new) exit 1 ;; esac ;;
destroy) rm "$l" ;;
esac
`)
	write(filepath.Join(bin, "mount"), "#!/bin/sh\n")
	write(filepath.Join(bin, "umount"), "#!/bin/sh\n")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	oldDev := box.DevDir
	box.DevDir = dev
	t.Cleanup(func() { box.DevDir = oldDev })

	st := box.Store{Dir: dir, Dataset: "boxes", Images: box.Images{Dir: filepath.Join(dir, "images"), Dataset: "images"}}
	img := filepath.Join(dir, "img.tar")
	if err := tarball.WriteToFile(img, nil, empty.Image); err != nil {
		t.Fatal(err)
	}
	id, err := empty.Image.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dev, "images", id.Hex), "")
	write(filepath.Join(st.Images.Dir, id.Hex+".json"), "{}")

	for _, tc := range []struct {
		name, cut string
		old       box.Record
		force     bool
	}{
		{"after the swap", "after", box.Record{Image: "/old.tar"}, false},
		{"after the swap, forced", "after", box.Record{Image: img, ImageID: id.String()}, true},
		{"after the swap, tag moved", "after", box.Record{Image: img, ImageID: "sha256:old"}, false},
		{"before the swap", "before", box.Record{Image: "/old.tar"}, false},
		{"before the swap, starting on the old disk", "before", box.Record{Image: img, ImageID: "sha256:old"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.old.Name = strings.ReplaceAll(tc.name, " ", "-")
			disks := filepath.Join(dev, "boxes", tc.old.Name)
			write(filepath.Join(disks, "root"), "user data")
			if err := errors.Join(os.MkdirAll(st.Files(tc.old.Name), 0o700), saveImage(imagePath(st, tc.old.Name), &tc.old)); err != nil {
				t.Fatal(err)
			}
			if tc.force {
				write(reseedPath(st, tc.old.Name), "force")
			}
			start := func() (*box.Record, error) {
				return image(context.Background(), st, tc.old.Name, conf.Workload{Image: img}, 1)
			}
			t.Setenv("CUT", tc.cut)
			if rec, err := start(); err == nil && (tc.cut == "after" || rec.ImageID == id.String()) {
				t.Fatalf("started on %+v, though the reseed was cut short", rec)
			}
			if tc.cut == "after" {
				if err := (&Runner{State: dir}).MarkReseed(tc.old.Name, api.Reseed{Force: true}); err == nil {
					t.Error("cradle reseed was accepted, though finishing the reseed would drop it")
				}
			}
			t.Setenv("CUT", "")
			rec, err := start()
			if err != nil {
				t.Fatal(err)
			}
			root, _ := os.ReadFile(filepath.Join(disks, "root"))
			prev, _ := os.ReadFile(filepath.Join(disks, "prev"))
			if string(root) != "new" || string(prev) != "user data" {
				t.Errorf("root holds %q, prev %q", root, prev)
			}
			prevRec, err := loadImage(prevPath(st, tc.old.Name))
			if err != nil || prevRec.Image != tc.old.Image || rec.ImageID != id.String() || rec.FillFrom != box.Prev {
				t.Errorf("record %+v, prev.json %+v, %v", rec, prevRec, err)
			}
		})
	}
}

// Cleaning up a run dir never deletes a directory in it: that could be a
// disk that someone mounted there.
func TestCleanupKeepsMountedDisk(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{Dir: dir, State: dir}
	rootfs := filepath.Join(r.bare("a").RunDir, "rootfs")
	sentinel := filepath.Join(rootfs, "keep")
	if err := os.MkdirAll(rootfs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(conf.KindBox, "a"); err == nil {
		t.Fatal("expected Stop to return cleanup error")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Errorf("expected %s to remain after cleanup error: %v", sentinel, err)
	}
}
