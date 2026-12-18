package server

import (
	"bufio"
	"bytes"
	"cmp"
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
// terminal, makes it mode $2, and makes its directory mode $3. Used only for
// runtimes without a guest agent (runc).
const writeFile = `PATH=$PATH:/run/current-system/sw/bin; stty raw -echo && umask 077 && mkdir -p "${1%/*}" && chmod "$3" "${1%/*}" && echo ready && head -c "$4" >"$1.new" && chmod "$2" "$1.new" && mv -f "$1.new" "$1"`

const (
	boxFileRefresh = time.Minute
	credentialDir  = "/run/cyac/credentials"
)

type boxFile struct {
	path      string
	mode, dir os.FileMode
	data      string
}

type boxFileWrite struct {
	data string
	at   time.Time
	ok   bool
	err  string
}

// SyncBoxFiles writes each running box's box.json and requested credentials,
// and removes credentials the box no longer gets.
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

func (s *Server) boxFiles(name string, r proxy.Route) []boxFile {
	data, err := json.Marshal(boxInfoForEndpoints(name, s.Domain, s.activeEndpoints(), r))
	if err != nil {
		return nil
	}
	files := []boxFile{{"/run/cyac/box.json", 0o644, 0o755, string(data) + "\n"}}
	img := s.Run.Image(conf.KindBox, name)
	if img == nil {
		return files
	}
	for _, c := range img.Credentials {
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

func (s *Server) setBoxFile(name, path string, w boxFileWrite) (prev boxFileWrite) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.files == nil {
		s.files = map[string]map[string]boxFileWrite{}
	}
	if s.files[name] == nil {
		s.files[name] = map[string]boxFileWrite{}
	}
	prev = s.files[name][path]
	s.files[name][path] = w
	return prev
}

func (s *Server) syncBoxFile(name string, f boxFile) {
	s.stateMu.Lock()
	last := s.files[name][f.path]
	s.stateMu.Unlock()
	if last.ok && last.data == f.data && time.Since(last.at) < boxFileRefresh {
		return
	}
	if err := s.writeBoxFile(name, f); err != nil {
		// Record the attempted path (ok=false) so a later removal still sends
		// DELETE in case the guest committed the write after our timeout.
		msg := err.Error()
		if prev := s.setBoxFile(name, f.path, boxFileWrite{err: msg}); prev.err != msg {
			slog.Warn("box file not written", "box", name, "file", f.path, "err", err)
		}
		return
	}
	if !last.ok || last.data != f.data {
		slog.Info("wrote box file", "box", name, "file", f.path)
	}
	s.setBoxFile(name, f.path, boxFileWrite{data: f.data, at: time.Now(), ok: true})
}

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

// boxInfoForEndpoints builds BoxInfo for box name across all active endpoints,
// preferring non-.internal hosts and then remote edges for each port's primary
// Host and URL.
func boxInfoForEndpoints(name, domain string, endpoints []endpoint, r proxy.Route) api.BoxInfo {
	info := api.BoxInfo{Name: conf.NameOf(name), Tenant: conf.TenantOf(name), Domain: domain, Internal: conf.NameOf(name) + "." + render.Domain, Ports: map[string]api.BoxPort{}}
	type candidate struct {
		host, edge string
		rank       int // 0: public remote, 1: public local, 2: internal remote, 3: internal local
	}
	for n, port := range r.Ports {
		var cands []candidate
		for _, ep := range endpoints {
			if !r.OnEdge(n, ep.Name) {
				continue
			}
			if h, ok := ep.hostFor(name, n); ok && h != "" {
				rank := 0
				if isInternalHost(h) {
					rank += 2
				}
				if ep.Name == proxy.LocalEdge {
					rank++
				}
				cands = append(cands, candidate{host: h, edge: ep.Name, rank: rank})
			}
		}
		if len(cands) == 0 {
			continue
		}
		slices.SortFunc(cands, func(a, b candidate) int {
			return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(a.edge, b.edge))
		})
		hosts := make([]string, len(cands))
		urls := make([]string, len(cands))
		for i, c := range cands {
			hosts[i], urls[i] = c.host, "https://"+c.host+"/"
		}
		bp := api.BoxPort{Port: port, Host: hosts[0], URL: urls[0]}
		if len(hosts) > 1 {
			bp.Hosts, bp.URLs = hosts, urls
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
	return runOnPty(cmd, &f.data)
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
	return runOnPty(cmd, nil)
}

func writeFileArgs(f boxFile) []string {
	return []string{"sh", "-c", writeFile, "sh", f.path, fmt.Sprintf("%04o", f.mode.Perm()), fmt.Sprintf("%04o", f.dir.Perm()), strconv.Itoa(len(f.data))}
}

// runOnPty runs cmd on a pty; when data != nil it switches the pty to raw
// mode and writes *data once the script prints "ready".
func runOnPty(cmd *exec.Cmd, data *string) error {
	tty, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer tty.Close()
	if data != nil {
		if _, err := term.MakeRaw(int(tty.Fd())); err != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return err
		}
	}
	stuck := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
	defer stuck.Stop()
	var out bytes.Buffer
	r := io.TeeReader(io.LimitReader(tty, 4<<10), &out)
	if data != nil && ready(r) {
		io.WriteString(tty, *data)
	}
	io.Copy(io.Discard, r) // EIO once it exits
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, bytes.TrimSpace(out.Bytes()))
	}
	return nil
}

func ready(r io.Reader) bool {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "ready" {
			return true
		}
	}
	return false
}
