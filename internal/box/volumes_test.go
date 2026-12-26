package box

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestVolumes(t *testing.T) {
	b := &Record{Kept: []string{"/old"}, Defaults: Defaults{Volumes: []string{"/var/lib/docker", "/home", "../../etc", "/"}}}
	got := Volumes(b, []string{"/home/", "/srv"})
	want := []string{"/old", "/srv", "/home", "/var/lib/docker"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFillVolume(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "home/ubuntu/.profile"), "hi", 0o644)
	if err := os.Symlink("/etc", filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := fillVolume(t.Context(), sources(nil, data, []string{root}, "/home"), data, "/home"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(data, "home/ubuntu/.profile")); err != nil || string(got) != "hi" {
		t.Errorf("home not filled: %q, %v", got, err)
	}
	if err := fillVolume(t.Context(), sources(nil, data, []string{root}, "/var/lib/tailscale"), data, "/var/lib/tailscale"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(data, "var-lib-tailscale")); err != nil || !fi.IsDir() {
		t.Errorf("missing path not made empty: %v", err)
	}
	if err := fillVolume(t.Context(), sources(nil, data, []string{root}, "/escape/ssl"), data, "/escape/ssl"); err == nil {
		t.Error("followed a symlink out of the root")
	}
	// A directory the data disk has already is left alone.
	writeFile(t, filepath.Join(root, "home/ubuntu/.profile"), "changed", 0o644)
	if err := fillVolume(t.Context(), sources(nil, data, []string{root}, "/home"), data, "/home"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, "home/ubuntu/.profile")); string(got) != "hi" {
		t.Errorf("refilled: %q", got)
	}
	// Filling /home/x doesn't touch the volume /home/x.tmp.
	os.MkdirAll(filepath.Join(root, "home/x"), 0o755)
	writeFile(t, filepath.Join(data, "home-x.tmp/keep"), "", 0o644)
	if err := fillVolume(t.Context(), sources(nil, data, []string{root}, "/home/x"), data, "/home/x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "home-x.tmp/keep")); err != nil {
		t.Errorf("another volume was touched: %v", err)
	}
}

// After a reseed, a new volume comes from the old root where it has the
// path, and from the new root where it doesn't.
func TestFillVolumeAfterReseed(t *testing.T) {
	old, root, data := t.TempDir(), t.TempDir(), t.TempDir()
	for f, s := range map[string]string{
		filepath.Join(old, "home/u/notes"):      "mine",
		filepath.Join(root, "home/u/.profile"):  "image",
		filepath.Join(root, "var/log/skeleton"): "image",
	} {
		writeFile(t, f, s, 0o644)
	}
	for _, v := range []string{"/home", "/var/log"} {
		if err := fillVolume(t.Context(), sources(nil, data, []string{old, root}, v), data, v); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(data, "home/u/notes")); string(got) != "mine" {
		t.Errorf("home not taken from the old root: %q", got)
	}
	if _, err := os.Stat(filepath.Join(data, "home/u/.profile")); err == nil {
		t.Error("home mixed in the new root")
	}
	if got, _ := os.ReadFile(filepath.Join(data, "var-log/skeleton")); string(got) != "image" {
		t.Errorf("var/log not taken from the new root: %q", got)
	}
}

func TestParseExt4Size(t *testing.T) {
	out := "Filesystem volume name:   cradle-data\nBlock count:              2621440\nBlock size:               4096\n"
	if got, err := parseExt4Size(out); err != nil || got != 10<<30 {
		t.Errorf("got %d, %v", got, err)
	}
	if _, err := parseExt4Size("nothing"); err == nil {
		t.Error("no error for output without sizes")
	}
}

// A volume inside a kept one starts with what the kept one has there.
func TestFillNestedVolume(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "home/u/f"), "image", 0o644)
	writeFile(t, filepath.Join(data, "home/u/f"), "mine", 0o644)
	if err := fillVolume(t.Context(), sources([]string{"/home"}, data, []string{root}, "/home/u"), data, "/home/u"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(data, "home-u/f")); string(got) != "mine" {
		t.Errorf("got %q, want the kept /home's copy", got)
	}
}

func TestFillNestedVolumeSymlinkedParent(t *testing.T) {
	root, data, host := t.TempDir(), t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(host, "u/secret"), "host", 0o600)
	os.Symlink(host, filepath.Join(data, "home"))
	if err := fillVolume(t.Context(), sources([]string{"/home"}, data, []string{root}, "/home/u"), data, "/home/u"); err == nil {
		t.Fatal("filled from a symlinked kept volume")
	}
	if _, err := os.Stat(filepath.Join(data, "home-u/secret")); err == nil {
		t.Error("copied host files")
	}
}
