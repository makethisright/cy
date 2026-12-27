package main

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// The host's answers arrive after stdin ended.
func TestRelay(t *testing.T) {
	dir, err := os.MkdirTemp("", "cradle")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ln, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		in, _ := io.ReadAll(c)
		c.Write(append([]byte("got "), in...))
	}()
	host, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	stdin, typed := io.Pipe()
	shown, stdout := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- relay(host.(*net.UnixConn), stdin, stdout) }()
	io.WriteString(typed, "hello\n")
	typed.Close()
	if line, err := bufio.NewReader(shown).ReadString('\n'); line != "got hello\n" {
		t.Errorf("%q, %v", line, err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

func TestParseVsockPort(t *testing.T) {
	if p, err := parseVsockPort("53"); err != nil || p != 53 {
		t.Errorf("53: %d, %v", p, err)
	}
	for _, bad := range []string{"", "0", "-1", "abc", "4294967296"} {
		if _, err := parseVsockPort(bad); err == nil {
			t.Errorf("accepted invalid port %q", bad)
		}
	}
}
