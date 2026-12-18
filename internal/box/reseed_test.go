package box

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCarryFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(src, "etc/machine-id"), "old-id\n", 0o444)
	writeFile(t, filepath.Join(src, "etc/ssh/ssh_host_ed25519_key"), "secret", 0o600)
	writeFile(t, filepath.Join(src, "etc/ssh/sshd_config"), "from the old image", 0o644)
	writeFile(t, filepath.Join(src, "etc/passwd"), "old users", 0o644)
	if err := os.Symlink("/etc/shadow", filepath.Join(src, "etc/ssh/ssh_host_rsa_key")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dst, "etc/machine-id"), "", 0o444)
	writeFile(t, filepath.Join(dst, "etc/passwd"), "new users", 0o644)

	if err := carryFiles(src, dst); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"etc/machine-id":               "",
		"etc/ssh/ssh_host_ed25519_key": "secret",
		"etc/passwd":                   "new users",
	} {
		got, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(got) != want {
			t.Errorf("%s: got %q (%v), want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"etc/ssh/sshd_config", "etc/ssh/ssh_host_rsa_key"} {
		if _, err := os.Lstat(filepath.Join(dst, name)); err == nil {
			t.Errorf("%s was carried over", name)
		}
	}
	if fi, err := os.Stat(filepath.Join(dst, "etc/ssh/ssh_host_ed25519_key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key mode: %v, %v", fi.Mode(), err)
	}
}
