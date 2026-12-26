// Package cloudhypervisor is the VM runtime: it boots a box's disk as
// /dev/vda under Cloud Hypervisor. The VM starts in an initramfs holding
// cradle-init, which mounts the disk, starts an exec agent on vsock, and runs
// the box's init (usually systemd) or command (see cmd/cradle-init). The
// guest kernel brings eth0 up from the ip= boot argument; the disk's
// networkd config carries the same address.
//
// A guest reboot resets the VM in place. A guest poweroff (ACPI) ends the
// cloud-hypervisor process, which is how its unit sees a box stop itself.
//
// TODO: confine Cloud Hypervisor with its --landlock rules.
package cloudhypervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/agent"
	cradleapi "github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/driver"
)

var (
	chBinary     = "cloud-hypervisor"
	startRetries = 50
)

const stopTimeout = 30 * time.Second

// Runtime implements driver.Runtime.
type Runtime struct {
	Kernel string // guest kernel: a PVH vmlinux on x86_64
	Init   string // static cradle-init binary
}

var _ driver.Runtime = Runtime{}

func socket(m *driver.Machine) string            { return filepath.Join(m.RunDir, "ch.sock") }
func pidFile(m *driver.Machine) string           { return filepath.Join(m.RunDir, "ch.pid") }
func vsock(m *driver.Machine) string             { return filepath.Join(m.RunDir, "v.sock") }
func (r Runtime) Running(m *driver.Machine) bool { return pid(m) > 0 }

func (r Runtime) Available() error {
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return err
	}
	kvm.Close()
	if _, err := exec.LookPath(chBinary); err != nil {
		return err
	}
	if _, err = os.Stat(r.Init); err != nil {
		return err
	}
	_, err = os.Stat(r.Kernel)
	return err
}

func (r Runtime) Start(m *driver.Machine) error {
	initrd := filepath.Join(m.RunDir, "initrd")
	f, err := os.OpenFile(initrd, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = agent.WriteInitrd(f, r.Init, m.Init)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	mask := net.IP(net.CIDRMask(m.Addr.Prefix, 32))
	// No panic=: a panicking guest would reboot in place, again and again.
	var gw string // none on a sealed network
	if m.Addr.Gateway.IsValid() {
		gw = m.Addr.Gateway.String()
	}
	console := "ttyS0"
	if runtime.GOARCH == "arm64" {
		console = "ttyAMA0"
	}
	cmdline := fmt.Sprintf("console=%s ip=%s::%s:%s:%s:eth0:off",
		console, m.Addr.IP, gw, mask, m.Init.Hostname)

	log, err := os.OpenFile(m.ConsoleLog, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	// Read-write, so it never sees EOF while nobody is attached and the open
	// never blocks.
	in, err := os.OpenFile(m.ConsoleIn, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	// With --serial tty, Cloud Hypervisor's stdin and stdout are the guest
	// serial console.
	args := []string{
		"--api-socket", "path=" + socket(m),
		"--kernel", r.Kernel,
		"--initramfs", initrd,
		"--cmdline", cmdline,
		"--cpus", fmt.Sprintf("boot=%d", m.CPUs),
		"--memory", fmt.Sprintf("size=%dM", m.MemMiB),
		"--balloon", "size=0,deflate_on_oom=on,free_page_reporting=on",
		"--net", fmt.Sprintf("tap=%s,mac=%s,id=eth0", m.Tap, m.MAC),
		"--vsock", "cid=3,socket=" + vsock(m),
		"--serial", "tty",
		"--console", "off",
		// image_type=raw: without it, Cloud Hypervisor guards sector 0 against
		// a guest rewriting the format probe, and ext4 rewrites block 0 (it holds
		// the superblock) on every mount.
		"--disk", "path=" + m.Disk + ",id=rootfs,image_type=raw",
	}
	// The data disk, if any, comes second: the guest's /dev/vdb.
	if m.Data != "" {
		args = append(args, "path="+m.Data+",id=data,image_type=raw")
	}
	cmd := exec.Command(chBinary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, log, log
	// Its own session, so a signal to the daemon's process group (Ctrl-C
	// on a foreground daemon) doesn't reach it; the daemon stops it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	p := cmd.Process.Pid
	// Reap it when it exits; a zombie still has /proc/<pid>/cmdline, so
	// pid() would report it running.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	abort := func() {
		cmd.Process.Kill()
		<-exited
		os.Remove(pidFile(m))
	}
	if err := os.WriteFile(pidFile(m), []byte(strconv.Itoa(p)), 0o600); err != nil {
		abort()
		return err
	}
	for range startRetries {
		if _, err := os.Stat(socket(m)); err == nil {
			return nil
		}
		select {
		case err := <-exited:
			os.Remove(pidFile(m))
			return fmt.Errorf("cloud-hypervisor exited: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	abort()
	return errors.New("cloud-hypervisor didn't come up")
}

func (r Runtime) Stop(m *driver.Machine) error {
	// The agent asks PID 1 to power off (systemd or cradle-init alike). The
	// ACPI power button covers a guest whose agent is gone, if systemd-logind
	// runs there. Either way the VMM exits once the guest powers off.
	api(m, http.MethodPut, "vm.power-button", nil, nil)
	for deadline := time.Now().Add(stopTimeout); time.Now().Before(deadline); {
		if pid(m) == 0 {
			return nil
		}
		// Asked again each time: while the guest boots, the agent doesn't
		// answer, or PID 1 ignores the signal.
		agent.PowerOff(vsock(m))
		time.Sleep(500 * time.Millisecond)
	}
	return r.Kill(m)
}

func (Runtime) Kill(m *driver.Machine) error {
	p := pid(m)
	if p == 0 {
		return nil
	}
	if err := syscall.Kill(p, syscall.SIGKILL); err != syscall.ESRCH {
		return err
	}
	return nil // it ended meanwhile
}

// Dial goes through the agent in the VM (see agent.DialTCP).
func (Runtime) Dial(m *driver.Machine, addr netip.AddrPort) (net.Conn, error) {
	return agent.DialTCP(vsock(m), addr)
}

// Listen makes the socket that Cloud Hypervisor connects the VM's connections
// to port to. An earlier daemon can have left one.
func (Runtime) Listen(m *driver.Machine, port uint32) (net.Listener, error) {
	path := fmt.Sprintf("%s_%d", vsock(m), port)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// Closing it must not remove the socket of the box's next run.
	ln.SetUnlinkOnClose(false)
	return ln, nil
}

// Metrics come from the agent in the VM (see agent.ReadMetrics).
func (Runtime) Metrics(m *driver.Machine) (cradleapi.Metrics, error) {
	return agent.ReadMetrics(vsock(m))
}

// WriteFile writes a file inside the VM through the guest agent.
func (Runtime) WriteFile(m *driver.Machine, path string, mode, dirMode os.FileMode, data []byte) error {
	return agent.WriteFile(vsock(m), path, mode, dirMode, data)
}

// RemoveFile removes a file inside the VM through the guest agent.
func (Runtime) RemoveFile(m *driver.Machine, path string) error {
	return agent.RemoveFile(vsock(m), path)
}

// BalloonInfo reads the VM's boot memory and current balloon size from
// Cloud Hypervisor's vm.info endpoint.
func (Runtime) BalloonInfo(m *driver.Machine) (driver.BalloonInfo, error) {
	var info struct {
		Config struct {
			Memory struct {
				Size uint64 `json:"size"`
			} `json:"memory"`
			Balloon *struct {
				Size uint64 `json:"size"`
			} `json:"balloon"`
		} `json:"config"`
	}
	if err := api(m, http.MethodGet, "vm.info", nil, &info); err != nil {
		return driver.BalloonInfo{}, err
	}
	if info.Config.Balloon == nil {
		return driver.BalloonInfo{}, driver.ErrNoBalloon
	}
	return driver.BalloonInfo{
		MemSize:     info.Config.Memory.Size,
		BalloonSize: info.Config.Balloon.Size,
	}, nil
}

// ResizeBalloon sets the VM's virtio-balloon target size in bytes.
func (Runtime) ResizeBalloon(m *driver.Machine, size uint64) error {
	return api(m, http.MethodPut, "vm.resize", struct {
		DesiredBalloon uint64 `json:"desired_balloon"`
	}{DesiredBalloon: size}, nil)
}

// Command runs args through the guest's agent via "cradle agent-exec".
func (Runtime) Command(m *driver.Machine, args []string) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.Command(self, append([]string{"agent-exec", vsock(m)}, args...)...), nil
}

// pid returns the Cloud Hypervisor pid if that process is still the one we
// started (matching m's API socket path in /proc/<pid>/cmdline).
func pid(m *driver.Machine) int {
	data, err := os.ReadFile(pidFile(m))
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(string(data))
	argv, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", p))
	if err != nil {
		return 0
	}
	// Ours if it was started with m's API socket. That holds through a
	// wrapper script (argv[0] is the shell until it execs the VMM) and
	// rules out an unrelated process that reused the pid.
	if !bytes.Contains(argv, []byte("path="+socket(m)+"\x00")) {
		return 0
	}
	return p
}

// api makes one request to Cloud Hypervisor's API over its unix socket,
// encoding reqBody as JSON when non-nil and decoding JSON into respBody
// when non-nil.
func api(m *driver.Machine, method, action string, reqBody, respBody any) error {
	sock := socket(m)
	client := http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sock)
			},
		},
	}
	var r io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, "http://localhost/api/v1/"+action, r)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("cloud-hypervisor %s: %s: %s", action, resp.Status, msg)
	}
	if respBody != nil {
		return json.NewDecoder(resp.Body).Decode(respBody)
	}
	return nil
}
