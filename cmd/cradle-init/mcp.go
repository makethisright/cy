package main

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/makethisright/cradle/internal/agent"
)

// connectMCP connects stdin and stdout to the box's MCP server on the host.
// An MCP client in the box starts it, as any user.
func connectMCP() error {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("vsock: %w", err)
	}
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: agent.MCPPort}); err != nil {
		unix.Close(fd)
		return fmt.Errorf("the host doesn't serve MCP: %w", err)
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
