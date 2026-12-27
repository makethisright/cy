package box

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestPickMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sbinInit bool
		init     []string
		mode     string
		args     []string
		err      bool
	}{
		{name: "exeuntu", init: []string{"/usr/local/bin/init"}, args: []string{"/usr/local/bin/init"}},
		{name: "systemd", init: []string{"/lib/systemd/systemd"}, args: []string{"/lib/systemd/systemd"}},
		{name: "no command, has /sbin/init", sbinInit: true, args: []string{"/sbin/init"}},
		{name: "no command, no init", mode: "pause"},
		{name: "nginx", init: []string{"nginx", "-g", "daemon off;"}, mode: "command", args: []string{"nginx", "-g", "daemon off;"}},
		{name: "missing init", init: []string{"/usr/local/bin/init"}, err: true},
	} {
		dir := t.TempDir()
		for _, p := range []string{"bin/sh", "lib/systemd/systemd"} {
			writeFile(t, filepath.Join(dir, p), "", 0o755)
		}
		if tc.name == "exeuntu" {
			writeFile(t, filepath.Join(dir, "usr/local/bin/init"), "", 0o755)
		}
		if tc.sbinInit {
			os.MkdirAll(filepath.Join(dir, "sbin"), 0o755)
			os.Symlink("/lib/systemd/systemd", filepath.Join(dir, "sbin/init"))
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		b := &Defaults{Init: tc.init}
		err = pickMode(root, b)
		root.Close()
		if (err != nil) != tc.err {
			t.Errorf("%s: err %v", tc.name, err)
		} else if !tc.err && (b.Mode != tc.mode || !slices.Equal(b.Init, tc.args)) {
			t.Errorf("%s: mode %q args %q, want %q %q", tc.name, b.Mode, b.Init, tc.mode, tc.args)
		}
	}
}

func TestPullTarball(t *testing.T) {
	img, err := mutate.Config(empty.Image, v1.Config{Entrypoint: []string{"/bin/x"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "img.tar")
	if err := tarball.WriteToFile(path, nil, img); err != nil {
		t.Fatal(err)
	}
	got, err := pull(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := got.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Config.Entrypoint, []string{"/bin/x"}) {
		t.Errorf("entrypoint %q", cfg.Config.Entrypoint)
	}
}

func TestParseDefaults(t *testing.T) {
	d, err := parseDefaults(&v1.ConfigFile{Config: v1.Config{
		Labels: map[string]string{
			"cyac.nullvoid.space/expose":                         "8000", // no name: ignored
			"cyac.nullvoid.space/expose.pi":                      "8787",
			"cyac.nullvoid.space/exposed":                        "x", // not ours
			"cyac.nullvoid.space/login-user":                     "ubuntu",
			"cyac.nullvoid.space/credential.tailscale-authkey":   "joins the tailnet",
			"cyac.nullvoid.space/credential.ssh-authorized-keys": "",
			"org.opencontainers.image.source":                    "x",
		},
	}})
	if err != nil || d.User != "ubuntu" {
		t.Fatalf("got %+v, %v", d, err)
	}
	if want := map[string]string{"pi": "8787"}; !maps.Equal(d.LabelGroup("expose"), want) {
		t.Errorf("expose group %v, want %v", d.LabelGroup("expose"), want)
	}
	if want := map[string]string{"tailscale-authkey": "joins the tailnet", "ssh-authorized-keys": ""}; !maps.Equal(d.LabelGroup("credential"), want) {
		t.Errorf("credential group %v, want %v", d.LabelGroup("credential"), want)
	}
	if _, ok := d.Label("login-user"); ok {
		t.Errorf("core label login-user leaked into Labels: %v", d.Labels)
	}
	if _, ok := d.Label("org.opencontainers.image.source"); ok {
		t.Errorf("foreign label leaked into Labels: %v", d.Labels)
	}
	// exe.dev compat applies only to login-user, never arbitrary labels.
	compat, err := parseDefaults(&v1.ConfigFile{Config: v1.Config{
		Labels: map[string]string{
			"exe.dev/login-user":  "exedev",
			"exe.dev/expose.http": "80",
		},
	}})
	if err != nil || compat.User != "exedev" || len(compat.Labels) != 0 {
		t.Errorf("exe.dev compat: %+v, %v", compat, err)
	}
	if _, err := parseDefaults(&v1.ConfigFile{Config: v1.Config{Labels: map[string]string{"cyac.nullvoid.space/root": "bogus"}}}); err == nil {
		t.Errorf("accepted invalid root label")
	}
}

// Records and images from before Labels keep their ports and credentials, also
// once they are saved again.
func TestOldRecord(t *testing.T) {
	old := []byte(`{"name": "a", "image": "i", "init": ["/sbin/init"], "expose": {"web": 80}, "last_used": "2026-01-02T03:04:05Z",
		"credentials": ["key", "token"], "credential_about": {"token": "joins the tailnet"}}`)
	var r Record
	var img Image
	if err := errors.Join(json.Unmarshal(old, &r), json.Unmarshal(old, &img)); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"expose.web": "80", "credential.key": "", "credential.token": "joins the tailnet"}
	if r.Name != "a" || !slices.Equal(r.Init, []string{"/sbin/init"}) || !maps.Equal(r.Labels, want) {
		t.Errorf("got %+v", r)
	}
	if img.LastUsed.IsZero() || !slices.Equal(img.Init, r.Init) || !maps.Equal(img.Labels, want) {
		t.Errorf("image: got %+v", img)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var again Record
	if err := json.Unmarshal(data, &again); err != nil || !maps.Equal(again.Labels, want) {
		t.Errorf("saved again: %+v, %v", again, err)
	}
}

func TestTreeSize(t *testing.T) {
	dir := t.TempDir()
	if got, err := treeSize(dir); err != nil || got != 1<<30 {
		t.Errorf("empty tree: %d, %v; want 1 GiB", got, err)
	}
	// 100k entries need 100k inodes: 16 KiB each, plus a quarter.
	if got := treeDiskSize(0, 100_000); got < 100_000*16<<10 || got%(1<<20) != 0 {
		t.Errorf("100k entries: %d", got)
	}
}

// An image's zvol and file come and go together; get doesn't paper over
// one without the other.
func TestImagesInconsistent(t *testing.T) {
	id := v1.Hash{Algorithm: "sha256", Hex: "abc"}
	for _, tc := range []struct {
		name      string
		vol, file bool
	}{
		{name: "zvol without file", vol: true},
		{name: "file without zvol", file: true},
	} {
		log := fakeZFS(t, tc.vol)
		i := Images{Dir: t.TempDir(), Dataset: "tank/cradle/images"}
		if tc.file {
			os.WriteFile(i.file(id), []byte("{}"), 0o600)
		}
		if _, _, err := i.get(t.Context(), nil, id); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
		if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "create") || strings.Contains(string(calls), "destroy") {
			t.Errorf("%s: touched zfs: %s", tc.name, calls)
		}
	}
}

// Prune destroys an image only if it is old and nothing is cloned from it.
func TestImagesPrune(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n" +
		"[ \"$1\" = get ] && { [ \"$6\" = tank/images/held@base ] && echo tank/boxes/a/root || echo -; }\nexit 0\n"
	writeFile(t, filepath.Join(bin, "zfs"), script, 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	i := Images{Dir: t.TempDir(), Dataset: "tank/images"}
	now := time.Now()
	for hex, used := range map[string]time.Time{"old": now.Add(-48 * time.Hour), "new": now, "held": now.Add(-48 * time.Hour)} {
		data, _ := json.Marshal(Image{LastUsed: used})
		os.WriteFile(filepath.Join(i.Dir, hex+".json"), data, 0o600)
	}
	pruned, err := i.Prune(now.Add(-24 * time.Hour))
	if err != nil || !slices.Equal(pruned, []string{"sha256:old"}) {
		t.Fatalf("pruned %q, %v", pruned, err)
	}
	if calls, _ := os.ReadFile(log); strings.Count(string(calls), "destroy") != 1 || !strings.Contains(string(calls), "destroy -r tank/images/old\n") {
		t.Errorf("zfs calls: %s", calls)
	}
	for hex, want := range map[string]bool{"old": false, "new": true, "held": true} {
		if _, err := os.Stat(filepath.Join(i.Dir, hex+".json")); (err == nil) != want {
			t.Errorf("%s.json kept: %v, want %v", hex, err == nil, want)
		}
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
		get = "exit 1"
	}
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n[ \"$1\" = get ] && " + get + "\nexit 0\n"
	writeFile(t, filepath.Join(bin, "zfs"), script, 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}
