package main

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func parseVsockPort(raw string) (uint32, error) {
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid vsock port %q", raw)
	}
	return uint32(n), nil
}

func connectVsockArg(raw string) error {
	port, err := parseVsockPort(raw)
	if err != nil {
		return err
	}
	return connectVsock(port)
}

// connectVsock connects stdin and stdout to port on the host over AF_VSOCK.
// Any user in the box can invoke it via `cradle-init vsock <port>` (or `mcp`).
func connectVsock(port uint32) error {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("vsock: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port}); err != nil {
		unix.Close(fd)
		return fmt.Errorf("the host doesn't listen on vsock port %d: %w", port, err)
	}
	host := &vsockConn{File: os.NewFile(uintptr(fd), "vsock")}
	defer host.Close()
	return relay(host, os.Stdin, os.Stdout)
}

// relay copies in to host and host to out, until host closes. The end of in
// only ends that direction, so out gets the answers that are still due.
func relay(host interface {
	io.ReadWriter
	CloseWrite() error
}, in io.Reader, out io.Writer) error {
	go func() {
		io.Copy(host, in)
		host.CloseWrite()
	}()
	_, err := io.Copy(out, host)
	return err
}
