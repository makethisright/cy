// Package driver defines the interface between package run and what boots a
// box's disk: Cloud Hypervisor, in internal/runtime/cloudhypervisor, or a fake
// in tests. Package run calls it after the box's render plan has built its tap.
package driver

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"

	"github.com/makethisright/cy/internal/agent"
	"github.com/makethisright/cy/internal/api"
)

// Machine is everything a driver needs to know about one box.
type Machine struct {
	Name   string
	Disk   string // the box's root disk: its zvol's device
	Data   string // the box's data disk, or empty if it has none; volumes are in Init.Volumes
	RunDir string // private scratch dir; exists only while running
	// The init's console: the runtime appends its output to ConsoleLog, which
	// outlives the run, and feeds it input from the FIFO at ConsoleIn.
	ConsoleLog string
	ConsoleIn  string
	Init       agent.Config // what runs as PID 1
	CPUs       int
	MemMiB     int
	Addr       Addr   // for the kernel command line
	Tap        string // host interface, built by the render plan before Runtime.Start
	MAC        string // eth0's address, which the bridge pins
}

// Addr is a VM's address, which the guest kernel brings eth0 up with
// (the ip= boot argument). Gateway is invalid on a sealed network.
type Addr struct {
	IP      netip.Addr
	Prefix  int
	Gateway netip.Addr
}

// OpenConsole opens m's console for a runtime to hand to the init: the log
// for appending output, and the input FIFO read-write, so it never sees EOF
// while nobody is attached and never blocks on open.
func OpenConsole(m *Machine) (log, in *os.File, err error) {
	log, err = os.OpenFile(m.ConsoleLog, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	in, err = os.OpenFile(m.ConsoleIn, os.O_RDWR, 0)
	if err != nil {
		log.Close()
		return nil, nil, err
	}
	return log, in, nil
}

// Runtime boots and stops a box's disk.
type Runtime interface {
	// Available reports why this host can't use the runtime, or nil.
	Available() error
	Start(m *Machine) error
	// Stop asks the box's init for a clean shutdown, then forces it.
	Stop(m *Machine) error
	Running(m *Machine) bool
	// Command returns a command that runs args inside the box when started
	// with a terminal on its stdio (the daemon attaches a pty).
	Command(m *Machine, args []string) (*exec.Cmd, error)
	// Dial connects to addr, the box's own address and a port, from
	// inside the box: how the proxy reaches it without being on its
	// network.
	Dial(m *Machine, addr netip.AddrPort) (net.Conn, error)
	// Metrics asks the box what it measures in itself: load, memory and
	// disks. The box's answer is untrusted.
	Metrics(m *Machine) (api.Metrics, error)
	// WriteFile and RemoveFile change files inside the box.
	WriteFile(m *Machine, path string, mode, dirMode os.FileMode, data []byte) error
	RemoveFile(m *Machine, path string) error
	// BalloonInfo and ResizeBalloon inspect and resize the memory balloon.
	BalloonInfo(m *Machine) (BalloonInfo, error)
	ResizeBalloon(m *Machine, bytes uint64) error
}

// BalloonInfo is the VMM's view of a running VM's memory and balloon,
// in bytes.
type BalloonInfo struct {
	MemSize     uint64 // boot-time guest RAM size
	BalloonSize uint64 // current target balloon size
}

// ErrNoBalloon is returned when the running VM was started without a
// balloon device.
var ErrNoBalloon = errors.New("no balloon device")
