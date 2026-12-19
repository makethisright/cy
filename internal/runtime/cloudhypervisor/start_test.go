package cloudhypervisor

import (
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/makethisright/cy/internal/agent"
	"github.com/makethisright/cy/internal/driver"
)

func TestStartCleansUpOnTimeout(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "fake-ch")
	stubPIDFile := filepath.Join(dir, "stub.pid")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho $$ >"+stubPIDFile+"\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	initBin := filepath.Join(dir, "init")
	if err := os.WriteFile(initBin, []byte("init"), 0o755); err != nil {
		t.Fatal(err)
	}
	kernel := filepath.Join(dir, "vmlinux")
	if err := os.WriteFile(kernel, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.Mkdir(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "console.in")
	if err := syscall.Mkfifo(in, 0o600); err != nil {
		t.Fatal(err)
	}

	oldBin, oldRetries := chBinary, startRetries
	chBinary, startRetries = stub, 2
	t.Cleanup(func() { chBinary, startRetries = oldBin, oldRetries })

	m := &driver.Machine{
		Name:       "a",
		Disk:       filepath.Join(dir, "root"),
		RunDir:     runDir,
		ConsoleLog: filepath.Join(dir, "console.log"),
		ConsoleIn:  in,
		Init:       agent.Config{Hostname: "a"},
		CPUs:       1,
		MemMiB:     128,
		Addr:       driver.Addr{IP: netip.MustParseAddr("10.0.0.2"), Prefix: 24},
		Link:       driver.Link{HostIface: "tap0"},
		MAC:        "02:00:00:00:00:02",
	}
	if err := (Runtime{Kernel: kernel, Init: initBin}).Start(m); err == nil {
		t.Fatal("expected Start to time out")
	}
	if _, err := os.Stat(pidFile(m)); !os.IsNotExist(err) {
		t.Errorf("pidFile still exists: %v", err)
	}
	raw, err := os.ReadFile(stubPIDFile)
	if err != nil {
		t.Fatalf("read stub pid: %v", err)
	}
	p, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse stub pid %q: %v", raw, err)
	}
	if err := syscall.Kill(p, 0); err != syscall.ESRCH {
		t.Errorf("stub process %d still alive/unreaped: %v", p, err)
	}
}
