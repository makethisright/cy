// Command cradle-init is the /init of a box's initramfs. It mounts the
// box's disk, writes its resolv.conf and networkd config, switches root to
// it, and starts the exec agent ("cradle-init agent", see agent.go). Then it
// runs the box's init, its command, or nothing (see agent.Config.Mode).
//
// It must be a static binary: it runs before, and beside, any image.
package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/agent"
)

const (
	self       = agent.InitPath
	configPath = "/run/cyac/config.json"
	defaultEnv = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "agent" {
		fatal(serveAgent())
	}
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		fatal(connectVsock(agent.MCPPort))
	}
	if len(os.Args) > 1 && os.Args[1] == "vsock" {
		if len(os.Args) != 3 {
			fatal(errors.New("usage: init vsock <port>"))
		}
		fatal(connectVsockArg(os.Args[2]))
	}
	if len(os.Args) > 2 && os.Args[1] == "exec" {
		fatal(execResetOOM(os.Args[2:]))
	}
	if os.Getpid() != 1 {
		fatal(fmt.Errorf("must run as PID 1"))
	}
	cfg, err := switchRoot()
	if err != nil {
		powerOff("boot: " + err.Error())
	}
	if cfg.Mode != "pause" && len(cfg.Args) == 0 {
		powerOff("no command in " + configPath)
	}
	// Without the agent the box still boots; only host control is missing.
	if err := startAgent(); err != nil {
		logf("agent: %v", err)
	}
	if cfg.Mode == "" {
		err := syscall.Exec(cfg.Args[0], cfg.Args, os.Environ())
		powerOff(fmt.Sprintf("exec %s: %v", cfg.Args[0], err))
	}
	supervise(cfg)
}

// switchRoot mounts the box's disk at /newroot, mounts its volumes, sets up its API
// filesystems and /run/cyac, and makes it the root.
func switchRoot() (agent.Config, error) {
	var cfg agent.Config
	if err := syscall.Mount("devtmpfs", "/dev", "devtmpfs", 0, ""); err != nil {
		return cfg, fmt.Errorf("mount /dev: %w", err)
	}
	if err := syscall.Mount("/dev/vda", "/newroot", "ext4", 0, ""); err != nil {
		return cfg, fmt.Errorf("mount /dev/vda: %w", err)
	}
	data, err := os.ReadFile("/cradle.json")
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	if err := mountVolumes(cfg.Volumes); err != nil {
		return cfg, err
	}
	// systemd and NixOS's stage 2 take these over as they find them.
	for _, m := range []struct{ dir, fstype, opts string }{
		{"dev", "devtmpfs", ""},
		{"dev/pts", "devpts", "mode=0620,ptmxmode=0666"},
		{"proc", "proc", ""},
		{"sys", "sysfs", ""},
		{"run", "tmpfs", "mode=0755"},
	} {
		dir := "/newroot/" + m.dir
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return cfg, err
		}
		if err := syscall.Mount(m.fstype, dir, m.fstype, syscall.MS_NOSUID, m.opts); err != nil {
			return cfg, fmt.Errorf("mount %s: %w", dir, err)
		}
	}
	// The agent and command mode run from here once the initramfs is gone.
	if err := os.MkdirAll("/newroot/run/cyac", 0o755); err != nil {
		return cfg, err
	}
	bin, err := os.ReadFile("/init")
	if err != nil {
		return cfg, err
	}
	if err := os.WriteFile("/newroot"+self, bin, 0o755); err != nil {
		return cfg, err
	}
	if err := os.WriteFile("/newroot"+configPath, data, 0o644); err != nil {
		return cfg, err
	}
	if err := agent.WriteNetConfig("/newroot", cfg); err != nil {
		return cfg, err
	}
	// Not every image runs networkd, whose config says the same.
	const noIPv6 = "/newroot/proc/sys/net/ipv6/conf/eth0/disable_ipv6"
	if err := os.WriteFile(noIPv6, []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		logf("disable IPv6 on eth0: %v", err)
	}
	if err := os.Chdir("/newroot"); err != nil {
		return cfg, err
	}
	if err := syscall.Mount(".", "/", "", syscall.MS_MOVE, ""); err != nil {
		return cfg, fmt.Errorf("move /newroot: %w", err)
	}
	if err := syscall.Chroot("."); err != nil {
		return cfg, err
	}
	volumes = cfg.Volumes
	return cfg, os.Chdir("/")
}

var volumes []string // where the data disk is mounted

// mountVolumes bind-mounts each of paths into /newroot from the data disk (/dev/vdb).
func mountVolumes(paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	const data = "/data"
	if err := os.MkdirAll(data, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("/dev/vdb", data, "ext4", 0, "discard"); err != nil {
		return fmt.Errorf("mount /dev/vdb: %w", err)
	}
	for _, p := range paths {
		dst := filepath.Join("/newroot", p)
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return fmt.Errorf("volume %s: %w", p, err)
		}
		if err := syscall.Mount(filepath.Join(data, agent.VolumeDir(p)), dst, "", syscall.MS_BIND, ""); err != nil {
			return fmt.Errorf("volume %s: %w", p, err)
		}
	}
	// The bind mounts keep the data disk mounted.
	return syscall.Unmount(data, 0)
}

var agentPid int

func startAgent() error {
	p, err := os.StartProcess(self, []string{"cradle-init", "agent"}, &os.ProcAttr{
		Dir: "/", Env: []string{defaultEnv}, Files: []*os.File{nil, os.Stdout, os.Stderr},
	})
	if err == nil {
		agentPid = p.Pid
	}
	return err
}

// supervise is PID 1 in command and pause mode: it runs the command,
// reaps orphans, restarts the agent if it dies, and ends the box when the
// command exits or a stop signal arrives (SIGRTMIN+4 from POST /poweroff).
func supervise(cfg agent.Config) {
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGCHLD, syscall.SIGINT, syscall.SIGTERM, agent.PowerOffSignal)
	os.MkdirAll("/dev/shm", 0o1777)
	syscall.Mount("shm", "/dev/shm", "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=1777")
	var cmd *os.Process
	var output <-chan struct{}
	if cfg.Mode == "command" {
		var err error
		if cmd, output, err = startCommand(cfg); err != nil {
			powerOff(err.Error())
		}
		logf("started %s (pid %d)", strings.Join(cfg.Args, " "), cmd.Pid)
	} else {
		logf("pause: no command; the box stays up for exec")
	}
	var deadline <-chan time.Time
	for {
		select {
		case <-deadline:
			cmd.Kill()
		case sig := <-sigs:
			if sig != syscall.SIGCHLD {
				if cmd == nil {
					powerOff("stopped")
				}
				if deadline != nil {
					continue // the host repeats its request
				}
				logf("stopping: %v", sig)
				cmd.Signal(syscall.SIGTERM)
				deadline = time.After(10 * time.Second)
				continue
			}
			for {
				var ws syscall.WaitStatus
				pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
				if pid <= 0 || err != nil {
					break
				}
				switch {
				case cmd != nil && pid == cmd.Pid:
					select { // let its last output reach the console
					case <-output:
					case <-time.After(time.Second):
					}
					powerOff(fmt.Sprintf("%s exited (%s)", cfg.Args[0], describe(ws)))
				case pid == agentPid:
					logf("agent exited (%s), restarting it", describe(ws))
					time.Sleep(time.Second)
					startAgent()
				}
			}
		}
	}
}

func describe(ws syscall.WaitStatus) string {
	if ws.Signaled() {
		return "signal " + ws.Signal().String()
	}
	return "status " + strconv.Itoa(ws.ExitStatus())
}

// startCommand runs the box's command with the image's environment,
// working directory and user. Its output goes through a pipe it owns, as
// under Docker, so it can reopen /dev/stdout (nginx's log files are
// symlinks to it); PID 1 copies that to the console, and closes the
// returned channel when the pipe is drained.
func startCommand(cfg agent.Config) (*os.Process, <-chan struct{}, error) {
	env := cfg.Env
	if _, ok := envLookup(env, "PATH"); !ok {
		env = append(env, defaultEnv)
	}
	cred, home, err := credential(cfg.User)
	if err != nil {
		return nil, nil, err
	}
	if _, ok := envLookup(env, "HOME"); !ok {
		env = append(env, "HOME="+home)
	}
	path, err := lookPath(cfg.Args[0], env)
	if err != nil {
		return nil, nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer w.Close()
	if cred != nil {
		if err := w.Chown(int(cred.Uid), int(cred.Gid)); err != nil {
			r.Close()
			return nil, nil, err
		}
	}
	p, err := os.StartProcess(path, cfg.Args, &os.ProcAttr{
		Dir: cmp.Or(cfg.Cwd, "/"), Env: env, Files: []*os.File{os.Stdin, w, w},
		Sys: &syscall.SysProcAttr{Setsid: true, Credential: cred},
	})
	if err != nil {
		r.Close()
		return nil, nil, err
	}
	done := make(chan struct{})
	go func() {
		defer r.Close()
		io.Copy(os.Stdout, r)
		close(done)
	}()
	return p, done, nil
}

func envLookup(env []string, name string) (string, bool) {
	prefix := name + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v, true
		}
	}
	return "", false
}

// lookPath finds name on the PATH in env, as exec.LookPath would with it.
func lookPath(name string, env []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	if p, ok := envLookup(env, "PATH"); ok {
		for _, dir := range filepath.SplitList(p) {
			path := filepath.Join(dir, name)
			if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
				return path, nil
			}
		}
	}
	return "", fmt.Errorf("%s not found on the image's PATH", name)
}

// credential resolves an image USER (user, uid, user:group or uid:gid)
// against the image's /etc/passwd and /etc/group.
func credential(spec string) (*syscall.Credential, string, error) {
	if spec == "" || spec == "root" || spec == "0" {
		return nil, "/root", nil
	}
	user, group, _ := strings.Cut(spec, ":")
	cred := &syscall.Credential{Groups: []uint32{}}
	home := "/"
	if f := lookup("/etc/passwd", user); len(f) >= 7 {
		cred.Uid, cred.Gid, home = atoi(f[2]), atoi(f[3]), f[5]
	} else if uid, err := strconv.ParseUint(user, 10, 32); err == nil {
		cred.Uid, cred.Gid = uint32(uid), uint32(uid)
	} else {
		return nil, "", fmt.Errorf("user %s isn't in the image's /etc/passwd", user)
	}
	if group != "" {
		if f := lookup("/etc/group", group); f != nil {
			cred.Gid = atoi(f[2])
		} else if gid, err := strconv.ParseUint(group, 10, 32); err == nil {
			cred.Gid = uint32(gid)
		} else {
			return nil, "", fmt.Errorf("group %s isn't in the image's /etc/group", group)
		}
	}
	return cred, home, nil
}

// lookup returns the fields of the line in a passwd-style file whose name
// or id is key.
func lookup(file, key string) []string {
	data, _ := os.ReadFile(file)
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 4 && (f[0] == key || f[2] == key) {
			return f
		}
	}
	return nil
}

func atoi(s string) uint32 { n, _ := strconv.ParseUint(s, 10, 32); return uint32(n) }

// powerOff ends the box: it stops everything, syncs, makes the disks
// read-only, and powers off, which ends the VMM.
func powerOff(reason string) {
	fmt.Fprintf(os.Stderr, "cradle-init: powering off: %s\n", reason)
	syscall.Kill(-1, syscall.SIGTERM)
	time.Sleep(2 * time.Second)
	syscall.Kill(-1, syscall.SIGKILL)
	syscall.Sync()
	for _, dir := range append([]string{"/"}, volumes...) {
		if err := remountReadOnly(dir); err != nil {
			logf("remount %s read-only: %v", dir, err)
		}
	}
	syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
	select {}
}

// remountReadOnly retries while killed processes still have files open.
func remountReadOnly(dir string) (err error) {
	for range 20 {
		if err = syscall.Mount("", dir, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != syscall.EBUSY {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "cradle-init: "+format+"\n", args...)
}

func fatal(err error) {
	if err != nil {
		logf("%v", err)
		os.Exit(1)
	}
	os.Exit(0)
}
