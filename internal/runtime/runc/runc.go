// Package runc is the container runtime: it runs a box's disk, mounted on the host,
// with its own init (usually systemd) as PID 1, or with cyac-init as PID 1
// for a box in command or pause mode.
//
// This is NOT a security boundary: systemd needs CAP_SYS_ADMIN and a
// writable cgroup subtree, so treat these boxes as trusted.
package runc

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"

	"github.com/makethisright/cy/internal/agent"
	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/sh"
)

// Runtime implements driver.Runtime.
type Runtime struct {
	Init string // static cyac-init binary, bind-mounted for command and pause mode
}

var _ driver.Runtime = Runtime{}

func (Runtime) Name() string              { return "runc" }
func (Runtime) LinkKind() driver.LinkKind { return driver.Netns }

func containerID(m *driver.Machine) string { return m.Name + ".cyac" }

func rootfs(m *driver.Machine) string     { return filepath.Join(m.RunDir, "rootfs") }
func initConfig(m *driver.Machine) string { return filepath.Join(m.RunDir, "init.json") }
func dataDir(m *driver.Machine) string    { return filepath.Join(m.RunDir, "data") }

func (Runtime) Available() error {
	_, err := exec.LookPath("runc")
	return err
}

func (r Runtime) Start(m *driver.Machine) error {
	if err := os.Mkdir(rootfs(m), 0o755); err != nil {
		return err
	}
	if err := sh.Run("mount", m.Disk, rootfs(m)); err != nil {
		return err
	}
	// The zvol may have grown since the last start (DiskSize). A container
	// can't be trusted with its block device, so the host grows the
	// filesystem, online; this does nothing if it already fills the zvol.
	if err := sh.Run("resize2fs", m.Disk); err != nil {
		return err
	}
	// The data disk holds the volumes the spec bind-mounts (see
	// containerSpec). FillVolumes grew it, if it had to.
	if m.Data != "" {
		if err := os.Mkdir(dataDir(m), 0o700); err != nil {
			return err
		}
		if err := sh.Run("mount", "-o", "discard,nodev", m.Data, dataDir(m)); err != nil {
			return err
		}
		if err := checkVolumes(dataDir(m), m.Init.Volumes); err != nil {
			return err
		}
	}
	if err := agent.WriteNetConfig(rootfs(m), m.Init); err != nil {
		return err
	}
	if m.Init.Mode != "" {
		conf, err := json.Marshal(m.Init)
		if err != nil {
			return err
		}
		if err := os.WriteFile(initConfig(m), conf, 0o644); err != nil {
			return err
		}
	}
	spec, err := json.MarshalIndent(r.containerSpec(m), "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(m.RunDir, "config.json"), spec, 0o600); err != nil {
		return err
	}
	log, in, err := driver.OpenConsole(m)
	if err != nil {
		return err
	}
	defer log.Close()
	defer in.Close()
	// Detached: the container's stdio is the console log and FIFO, and
	// runc returns once init is running.
	cmd := exec.Command("runc", "run", "--detach", "--bundle", m.RunDir, containerID(m))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, log, log
	return cmd.Run()
}

func (r Runtime) Stop(m *driver.Machine) error {
	// SIGRTMIN+3 (37 on Linux) asks systemd (or cyac-init) for a clean
	// halt; runc only takes it by number.
	id := containerID(m)
	if err := sh.Run("runc", "kill", id, "37"); err != nil {
		return err
	}
	for range 60 {
		if !r.Running(m) {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return sh.Run("runc", "kill", id, "KILL")
}

// Running is false only once runc lists the container as something other
// than running, or not at all. If runc can't say, it counts as running:
// the supervisor must not walk away from a container it can no longer see.
func (Runtime) Running(m *driver.Machine) bool {
	st, err := status(m)
	if err != nil {
		log.Printf("%s: %v; taking it as still running", m.Name, err)
		return true
	}
	return st == specs.StateRunning
}

// status is the container's status as runc lists it, or "" if it isn't
// listed. It reads list rather than state, which fails for a missing
// container as it does for any other error.
func status(m *driver.Machine) (specs.ContainerState, error) {
	out, err := exec.Command("runc", "list", "--format", "json").Output()
	if err != nil {
		return "", fmt.Errorf("runc list: %w", err)
	}
	var list []specs.State // runc's own fields are a superset
	if err := json.Unmarshal(out, &list); err != nil {
		return "", fmt.Errorf("runc list: %w", err)
	}
	for _, c := range list {
		if c.ID == containerID(m) {
			return c.Status, nil
		}
	}
	return "", nil
}

func (Runtime) Cleanup(m *driver.Machine) error {
	err := sh.Run("runc", "delete", "--force", containerID(m))
	// Delete fails for a container that was never there; only one it
	// leaves behind matters. Its netns keeps its legs, so the next start
	// would fail on them with nothing in the log to say why.
	if st, serr := status(m); st != "" {
		log.Printf("%s: %s is still there (%s) after %v", m.Name, containerID(m), st, err)
	} else if serr != nil {
		log.Printf("%s: can't confirm %s is gone: %v", m.Name, containerID(m), serr)
	}
	var errs []error
	for _, p := range []string{rootfs(m), dataDir(m)} {
		if uerr := sh.Run("umount", p); uerr != nil && isMounted(p, m.RunDir) {
			errs = append(errs, fmt.Errorf("umount %s: %w", p, uerr))
		}
	}
	return errors.Join(errs...)
}

// isMounted reports whether path is a different filesystem from parent (or
// cannot be ruled out due to a stat error other than ENOENT).
func isMounted(path, parent string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	pfi, err := os.Lstat(parent)
	if err != nil {
		return true
	}
	st, ok1 := fi.Sys().(*syscall.Stat_t)
	pst, ok2 := pfi.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return true
	}
	return st.Dev != pst.Dev
}

// Dial connects from the box's netns.
func (Runtime) Dial(m *driver.Machine, addr netip.AddrPort) (net.Conn, error) {
	return driver.DialIn(m.Link.Netns, addr)
}

// Metrics come from cyac-init's agent, which only runs in VMs.
func (Runtime) Metrics(*driver.Machine) (api.Metrics, error) {
	return api.Metrics{}, driver.ErrNoMetrics
}

func (Runtime) Command(m *driver.Machine, args []string) (*exec.Cmd, error) {
	return exec.Command("runc", append([]string{"exec", "-t", containerID(m)}, args...)...), nil
}

func (r Runtime) containerSpec(m *driver.Machine) *specs.Spec {
	period := uint64(100_000)
	quota := int64(m.CPUs) * int64(period)
	mem := int64(m.MemMiB) << 20
	args := m.Init.Args
	var initMounts []specs.Mount
	if m.Init.Mode != "" {
		// cyac-init finds itself and its config in /run/cyac, as in a VM.
		args = []string{agent.InitPath}
		initMounts = []specs.Mount{
			{Destination: agent.InitPath, Type: "bind", Source: r.Init, Options: []string{"bind", "ro"}},
			{Destination: "/run/cyac/config.json", Type: "bind", Source: initConfig(m), Options: []string{"bind", "ro"}},
		}
	}
	for _, v := range m.Init.Volumes {
		initMounts = append(initMounts, specs.Mount{Destination: v, Type: "bind",
			Source: filepath.Join(dataDir(m), agent.VolumeDir(v)), Options: []string{"rbind"}})
	}
	// VPNs like tailscale can run in the box, as they can in a VM.
	mode := os.FileMode(0o666)
	tun := specs.LinuxDevice{Path: "/dev/net/tun", Type: "c", Major: 10, Minor: 200, FileMode: &mode}
	return &specs.Spec{
		Version:  specs.Version,
		Root:     &specs.Root{Path: "rootfs"},
		Hostname: m.Init.Hostname,
		Process: &specs.Process{
			Args: args,
			// systemd reads $container to skip units that make no sense here.
			Env:          []string{"container=cyac", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			Cwd:          "/",
			Capabilities: &specs.LinuxCapabilities{Bounding: boxCaps, Effective: boxCaps, Permitted: boxCaps},
		},
		Mounts: append(baseMounts(), initMounts...),
		Linux: &specs.Linux{
			Namespaces: []specs.LinuxNamespace{
				{Type: specs.PIDNamespace}, {Type: specs.IPCNamespace}, {Type: specs.UTSNamespace},
				{Type: specs.MountNamespace}, {Type: specs.CgroupNamespace},
				{Type: specs.NetworkNamespace, Path: m.Link.Netns},
			},
			Devices:     []specs.LinuxDevice{tun},
			CgroupsPath: "/cyac/" + m.Name,
			Resources: &specs.LinuxResources{
				Memory: &specs.LinuxMemory{Limit: &mem},
				CPU:    &specs.LinuxCPU{Quota: &quota, Period: &period},
			},
			MaskedPaths:   []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/sys/firmware"},
			ReadonlyPaths: []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"},
		},
	}
}

// boxCaps are docker's defaults and what systemd as PID 1 needs.
var boxCaps = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_SETFCAP",
	"CAP_NET_BIND_SERVICE", "CAP_AUDIT_WRITE",
	"CAP_DAC_READ_SEARCH", "CAP_NET_RAW", "CAP_NET_ADMIN", "CAP_IPC_LOCK",
	"CAP_SYS_CHROOT", "CAP_SYS_ADMIN", "CAP_SYS_NICE", "CAP_SYS_RESOURCE",
	"CAP_MKNOD", "CAP_LEASE",
}

// baseMounts is the container's /proc, /dev, /sys, cgroup and tmpfs mounts.
func baseMounts() []specs.Mount {
	return []specs.Mount{
		{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=65536k"}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		{Destination: "/run", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=755"}},
		{Destination: "/tmp", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "nodev", "mode=1777"}},
		// With a cgroup namespace, systemd gets a writable view of its own subtree only.
		{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev", "rw"}},
	}
}

// checkVolumes makes sure each volume's directory on the data disk at
// data is one. The box writes that disk (a VM's guest as well), and runc
// would follow a symlink there on the host when it bind-mounts it.
func checkVolumes(data string, vols []string) error {
	for _, v := range vols {
		fi, err := os.Lstat(filepath.Join(data, agent.VolumeDir(v)))
		if err != nil {
			return fmt.Errorf("volume %s: %w", v, err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("volume %s: %s on the data disk is not a directory", v, agent.VolumeDir(v))
		}
	}
	return nil
}
