package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/driver"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/render"
)

// writeFile replaces file $1 in a box with $4 bytes it reads from its
// terminal, makes it mode $2, and makes its directory mode $3. It is used
// only for runtimes without a guest agent (runc). It reads the bytes rather
// than taking them as an argument, so credentials don't show in the box's
// process list. NixOS keeps its tools out of the PATH runc gives commands.
const writeFile = `PATH=$PATH:/run/current-system/sw/bin; stty raw -echo && umask 077 && mkdir -p "${1%/*}" && chmod "$3" "${1%/*}" && echo ready && head -c "$4" >"$1.new" && chmod "$2" "$1.new" && mv -f "$1.new" "$1"`

// boxFileRefresh is how often a box gets its files again though they
// didn't change: a VM that reboots in place keeps running to the host but
// starts with an empty /run.
const boxFileRefresh = time.Minute

// boxFile is a file the daemon keeps in a running box.
type boxFile struct {
	path      string
	mode, dir os.FileMode // permissions of the file and its directory
	data      string
}

// credentialDir is where a box finds the credentials it asks for.
const credentialDir = "/run/cyac/credentials"

// SyncBoxFiles writes each running box's files into it, where they
// changed since the last write or that was boxFileRefresh ago: its
// api.BoxInfo, so what runs in a box can find the hosts it answers at,
// and the credentials its image asks for, its own or its tenant's. It
// removes credentials the box no longer gets. The daemon calls it
// every few seconds, which also catches boxes that just started, and
// after every route change. A box that isn't up far enough to accept
// writes yet gets them next time.
func (s *Server) SyncBoxFiles() {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	c, _, err := conf.Load(s.Conf)
	if err != nil {
		slog.Error("box files", "err", err)
		return
	}
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		slog.Error("box files", "err", err)
		return
	}
	var wg sync.WaitGroup
	for name := range c.Boxes {
		if s.state(conf.KindBox, name).Phase != api.Running {
			continue
		}
		files := s.boxFiles(name, routes[name])
		wg.Go(func() {
			for _, f := range files {
				s.syncBoxFile(name, f)
			}
			s.dropBoxFiles(name, files)
		})
	}
	wg.Wait()
}

// boxFiles is what SyncBoxFiles keeps in box name, with r its route.
func (s *Server) boxFiles(name string, r proxy.Route) []boxFile {
	data, err := json.Marshal(boxInfoForEndpoints(name, s.Domain, s.Endpoints().Active(), r))
	if err != nil {
		return nil
	}
	files := []boxFile{{"/run/cyac/box.json", 0o644, 0o755, string(data) + "\n"}}
	img := s.Run.Image(conf.KindBox, name)
	if img == nil {
		return files
	}
	for _, c := range img.Credentials {
		// Read every time, so a credential set or replaced reaches the box.
		data, ok, err := s.Credentials.For(conf.TenantOf(name), name, c)
		if err != nil {
			slog.Error("credential", "box", name, "name", c, "err", err)
		}
		if ok {
			files = append(files, boxFile{credentialDir + "/" + c, 0o600, 0o700, string(data)})
		}
	}
	return files
}

func (s *Server) syncBoxFile(name string, f boxFile) {
	key := name + ":" + f.path
	s.stateMu.Lock()
	last := s.files[name][f.path]
	same := last.ok && last.data == f.data && time.Since(last.at) < boxFileRefresh
	s.stateMu.Unlock()
	if same {
		return
	}
	if err := s.writeBoxFile(name, f); err != nil {
		// Booting boxes fail for a while; say so once per error. Record the
		// attempted path (ok=false) so a later removal still sends DELETE in
		// case the guest committed the write after our timeout.
		s.stateMu.Lock()
		if s.fileErrs == nil {
			s.fileErrs = map[string]string{}
		}
		if s.files == nil {
			s.files = map[string]map[string]boxFileWrite{}
		}
		if s.files[name] == nil {
			s.files[name] = map[string]boxFileWrite{}
		}
		s.files[name][f.path] = boxFileWrite{}
		prev := s.fileErrs[key]
		s.fileErrs[key] = err.Error()
		s.stateMu.Unlock()
		if prev != err.Error() {
			slog.Warn("box file not written", "box", name, "file", f.path, "err", err)
		}
		return
	}
	if !last.ok || last.data != f.data {
		slog.Info("wrote box file", "box", name, "file", f.path)
	}
	s.stateMu.Lock()
	delete(s.fileErrs, key)
	if s.files == nil {
		s.files = map[string]map[string]boxFileWrite{}
	}
	if s.files[name] == nil {
		s.files[name] = map[string]boxFileWrite{}
	}
	s.files[name][f.path] = boxFileWrite{f.data, time.Now(), true}
	s.stateMu.Unlock()
}

// dropBoxFiles removes the files SyncBoxFiles wrote into box name in
// this run that it no longer keeps there: credentials removed, or that the
// box no longer gets.
func (s *Server) dropBoxFiles(name string, keep []boxFile) {
	s.stateMu.Lock()
	var drop []string
	for path := range s.files[name] {
		if !slices.ContainsFunc(keep, func(f boxFile) bool { return f.path == path }) {
			drop = append(drop, path)
		}
	}
	s.stateMu.Unlock()
	for _, path := range drop {
		if err := s.removeBoxFile(name, path); err != nil {
			slog.Warn("box file not removed", "box", name, "file", path, "err", err)
			continue
		}
		slog.Info("removed box file", "box", name, "file", path)
		s.stateMu.Lock()
		delete(s.files[name], path)
		s.stateMu.Unlock()
	}
}

// boxFileWrite is what SyncBoxFiles last wrote to a file in a box, and when.
// ok is false when a write attempt was unacknowledged (e.g. timed out).
type boxFileWrite struct {
	data string
	at   time.Time
	ok   bool
}

// boxInfo is what box name learns about itself, with r its route on domain.
func boxInfo(name, domain string, r proxy.Route) api.BoxInfo {
	return boxInfoForEndpoints(name, domain, []Endpoint{&LocalEndpoint{domain: strings.ToLower(domain)}}, r)
}

// boxInfoForEndpoints builds BoxInfo for box name across all active endpoints,
// preferring non-.internal hosts and then remote edges for each port's primary
// Host and URL.
func boxInfoForEndpoints(name, domain string, endpoints []Endpoint, r proxy.Route) api.BoxInfo {
	info := api.BoxInfo{Name: conf.NameOf(name), Tenant: conf.TenantOf(name), Domain: domain, Internal: conf.NameOf(name) + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	for n, port := range r.Ports {
		type candidate struct {
			host     string
			internal bool
			remote   bool
			edge     string
		}
		var cands []candidate
		for _, ep := range endpoints {
			if !ep.Active() || !r.OnEdge(n, ep.Name()) {
				continue
			}
			if h, ok := ep.HostFor(name, n); ok && h != "" {
				cands = append(cands, candidate{
					host:     h,
					internal: isInternalHost(h),
					remote:   ep.Name() != proxy.LocalEdge,
					edge:     ep.Name(),
				})
			}
		}
		if len(cands) == 0 {
			continue
		}
		slices.SortFunc(cands, func(a, b candidate) int {
			if a.internal != b.internal {
				if !a.internal {
					return -1
				}
				return 1
			}
			if a.remote != b.remote {
				if a.remote {
					return -1
				}
				return 1
			}
			return strings.Compare(a.edge, b.edge)
		})
		hosts := make([]string, len(cands))
		urls := make([]string, len(cands))
		for i, c := range cands {
			hosts[i] = c.host
			urls[i] = "https://" + c.host + "/"
		}
		bp := api.BoxPort{Port: port, Host: hosts[0], URL: urls[0]}
		if len(hosts) > 1 {
			bp.Hosts = hosts
			bp.URLs = urls
		}
		info.Ports[n] = bp
	}
	return info
}

func isInternalHost(h string) bool {
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h == "internal" || strings.HasSuffix(h, ".internal")
}

func (s *Server) writeBoxFile(name string, f boxFile) error {
	if rt, m := s.Run.Running(conf.KindBox, name); rt != nil {
		if fs, ok := rt.(driver.FileSyncer); ok {
			return fs.WriteFile(m, f.path, f.mode, f.dir, []byte(f.data))
		}
	}
	cmd, err := s.command(name, writeFileArgs(f), true, "")
	if err != nil {
		return err
	}
	return runWriteFile(cmd, f.data)
}

func (s *Server) removeBoxFile(name, path string) error {
	if rt, m := s.Run.Running(conf.KindBox, name); rt != nil {
		if fs, ok := rt.(driver.FileSyncer); ok {
			return fs.RemoveFile(m, path)
		}
	}
	cmd, err := s.command(name, []string{"rm", "-f", path}, true, "")
	if err != nil {
		return err
	}
	return runOnPty(cmd)
}

func writeFileArgs(f boxFile) []string {
	return []string{"sh", "-c", writeFile, "sh", f.path, fmt.Sprintf("%04o", f.mode.Perm()), fmt.Sprintf("%04o", f.dir.Perm()), strconv.Itoa(len(f.data))}
}

// runWriteFile runs cmd, a writeFile script, and gives it data once it is
// ready. It runs on a pty, as exec runs commands: runc's -t and the VM
// agent want one.
func runWriteFile(cmd *exec.Cmd, data string) error {
	tty, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer tty.Close()
	// Raw here too, so this pty passes data as it is, whether or not
	// what runs on it (runc, the agent) makes it raw.
	if _, err := term.MakeRaw(int(tty.Fd())); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	stuck := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer stuck.Stop()
	// No echo once the script says it's ready, so the output never holds
	// data: it can go in errors.
	var out bytes.Buffer
	r := io.TeeReader(io.LimitReader(tty, 4<<10), &out)
	if ready(r) {
		io.WriteString(tty, data)
	}
	io.Copy(io.Discard, r) // EIO once it exits
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out.Bytes()))
	}
	return nil
}

// runOnPty runs cmd on a pty, as runc's -t and the VM agent want.
func runOnPty(cmd *exec.Cmd) error {
	tty, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer tty.Close()
	stuck := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer stuck.Stop()
	out, _ := io.ReadAll(io.LimitReader(tty, 4<<10)) // EIO once it exits
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// ready reads r up to the script's "ready" line, and says whether it
// came.
func ready(r io.Reader) bool {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "ready" {
			return true
		}
	}
	return false
}
