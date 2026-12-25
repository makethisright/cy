package cloudhypervisor

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/makethisright/cradle/internal/driver"
)

// The socket is where Cloud Hypervisor looks for it, and a daemon that
// restarts takes it over.
func TestListen(t *testing.T) {
	dir, err := os.MkdirTemp("", "cradle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	m := &driver.Machine{RunDir: dir}
	old, err := Runtime{}.Listen(m, 53)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := Runtime{}.Listen(m, 53)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	old.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			io.WriteString(c, "new")
			c.Close()
		}
	}()
	c, err := net.Dial("unix", filepath.Join(dir, "v.sock_53"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, _ := io.ReadAll(c); string(got) != "new" {
		t.Errorf("got %q", got)
	}
}
