package box

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestHostnameMatches(t *testing.T) {
	t.Run("matching regular file", func(t *testing.T) {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "etc"), 0o755)
		os.WriteFile(filepath.Join(dir, "etc/hostname"), []byte("oldbox\n"), 0o644)
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if !hostnameMatches(root, "oldbox") {
			t.Error("expected match for oldbox")
		}
		if hostnameMatches(root, "other") {
			t.Error("unexpected match for other")
		}
	})

	t.Run("fifo does not block", func(t *testing.T) {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "etc"), 0o755)
		if err := syscall.Mkfifo(filepath.Join(dir, "etc/hostname"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if hostnameMatches(root, "oldbox") {
			t.Error("unexpected match for fifo")
		}
	})

	t.Run("symlink rejected", func(t *testing.T) {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "etc"), 0o755)
		os.WriteFile(filepath.Join(dir, "target"), []byte("oldbox\n"), 0o644)
		os.Symlink("../target", filepath.Join(dir, "etc/hostname"))
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if hostnameMatches(root, "oldbox") {
			t.Error("unexpected match for symlink")
		}
	})

	t.Run("oversized file rejected", func(t *testing.T) {
		dir := t.TempDir()
		os.Mkdir(filepath.Join(dir, "etc"), 0o755)
		os.WriteFile(filepath.Join(dir, "etc/hostname"), []byte(strings.Repeat("a", maxHostnameFile+1)), 0o644)
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		if hostnameMatches(root, strings.Repeat("a", maxHostnameFile+1)) {
			t.Error("unexpected match for oversized file")
		}
	})
}
