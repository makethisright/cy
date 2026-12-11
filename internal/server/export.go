package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/archive"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/proxy"
	"github.com/makethisright/cy/internal/run"
	"github.com/makethisright/cy/internal/sh"
)

// An export file (see package archive) holds, after its manifest:
//
//	box.cybox        the box's file from the conf
//	route.json       its exposed ports, if it has any (proxy.Route)
//	credentials/<n>  its own credentials, if asked for
//	box/             its dataset's own files, as zfs send (see run.Export)
//	disk/<disk>/     each of its disks (root, data, prev), as zfs send
//
// Its tokens and its address stay on the host: an import gets an address
// on its first start, and tokens are made anew.

// systemctl runs systemctl; tests swap it out.
var systemctl = func(args ...string) error { return sh.Run("systemctl", args...) }

// export streams box {name} as an export file.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	files, err := s.exportFiles(name, r.URL.Query().Get("credentials") == "yes")
	if err != nil {
		reply(w, nil, err)
		return
	}
	exp, err := s.Run.ExportBox(name)
	if err != nil {
		reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	err = func() error {
		a, err := archive.NewWriter(w, archive.Manifest{Name: name, Snapshot: exp.Snap})
		if err != nil {
			return err
		}
		for _, f := range files {
			if err := a.File(f.name, f.data); err != nil {
				return err
			}
		}
		if err := exp.Each(a.Stream); err != nil {
			return err
		}
		return a.Close()
	}()
	err = errors.Join(err, exp.Close())
	if err != nil {
		// The client sees the file end early, which import refuses.
		slog.Error("export failed", "box", name, "error", err)
		panic(http.ErrAbortHandler)
	}
	slog.Info("exported box", "box", name)
}

type file struct {
	name string
	data []byte
}

// exportFiles are the files of box name's export, all but its dataset.
func (s *Server) exportFiles(name string, credentials bool) ([]file, error) {
	data, err := os.ReadFile(conf.Path(s.Conf, conf.KindBox, name))
	if err != nil {
		return nil, err
	}
	files := []file{{"box.cybox", data}}
	routes, err := proxy.LoadRoutes(s.Routes)
	if err != nil {
		return nil, err
	}
	if rt, ok := routes[name]; ok {
		data, err := json.Marshal(rt)
		if err != nil {
			return nil, err
		}
		files = append(files, file{"route.json", data})
	}
	if !credentials {
		return files, nil
	}
	tenant := conf.TenantOf(name)
	infos, err := s.Credentials.List(tenant)
	if err != nil {
		return nil, err
	}
	for _, i := range infos {
		if i.Box != name {
			continue
		}
		data, err := s.Credentials.Get(credential.Scope{Tenant: tenant, Box: name}, i.Name)
		if err != nil {
			return nil, err
		}
		files = append(files, file{"credentials/" + i.Name, data})
	}
	return files, nil
}

// importBox makes a box from the export file in the request body, named
// as ?name= says (in any tenant there is), or as it was exported.
// ?machine_id=new gives it a machine ID of its own, and ?host_keys=new
// new SSH host keys.
func (s *Server) importBox(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for _, k := range []string{"machine_id", "host_keys"} {
		if v := q.Get(k); v != "" && v != "keep" && v != "new" {
			reply(w, nil, fmt.Errorf("%s=%q: want keep or new", k, v))
			return
		}
	}
	id := run.Identity{NewMachineID: q.Get("machine_id") == "new", NewHostKeys: q.Get("host_keys") == "new"}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	name, err := s.importFile(r.Body, q.Get("name"), id)
	reply(w, api.Imported{Name: name}, err)
}

func (s *Server) importFile(body io.Reader, name string, id run.Identity) (string, error) {
	a, err := archive.NewReader(body)
	if err != nil {
		return "", err
	}
	id.From = a.Manifest.Name
	name = cmp.Or(name, id.From)
	if err := s.importable(name); err != nil {
		return "", err
	}
	var (
		cybox []byte
		route *proxy.Route
		creds = map[string][]byte{}
		imp   *run.Import
	)
	err = func() error {
		for {
			entry, r, err := a.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			switch cred, isCred := strings.CutPrefix(entry, "credentials/"); {
			case imp != nil:
				err = imp.Receive(entry, r)
			case entry == "box.cybox":
				if cybox, err = archive.ReadFile(r); err == nil {
					err = conf.CheckNew(s.Conf, conf.KindBox, name, cybox)
				}
			case entry == "route.json":
				route = &proxy.Route{}
				var data []byte
				if data, err = archive.ReadFile(r); err == nil {
					err = json.Unmarshal(data, route)
				}
				if err == nil {
					err = s.checkRoute(name, route)
				}
			case isCred && credential.ValidName(cred):
				if creds[cred], err = archive.ReadFile(r); err == nil && len(creds[cred]) > credential.MaxSize {
					err = fmt.Errorf("%d bytes, more than %d", len(creds[cred]), credential.MaxSize)
				}
			case entry == "box" && cybox != nil:
				// The rest is checked: the disks come last.
				if imp, err = s.Run.ImportBox(name); err == nil {
					err = imp.Receive(entry, r)
				}
			default:
				err = fmt.Errorf("unexpected %s in the export", entry)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", entry, err)
			}
		}
		if imp == nil {
			return errors.New("the export has no box dataset")
		}
		if err := imp.Finish(a.Manifest.Snapshot, id); err != nil {
			return err
		}
		return s.adoptFiles(name, cybox, route, creds)
	}()
	if err != nil {
		if imp != nil {
			err = errors.Join(err, imp.Abort())
		}
		return "", err
	}
	slog.Info("imported box", "box", name, "from", id.From, "new_machine_id", id.NewMachineID, "new_host_keys", id.NewHostKeys)
	if err := systemctl("daemon-reload"); err != nil {
		return name, fmt.Errorf("imported %s, but %w; run systemctl daemon-reload before starting it", name, err)
	}
	return name, s.RoutesChanged()
}

// checkRoute checks an export's route as expose would have made it: at
// least one port, and public ones only among them.
func (s *Server) checkRoute(name string, route *proxy.Route) error {
	if len(route.Ports) == 0 {
		return errors.New("no ports")
	}
	for n, public := range route.Public {
		if _, ok := route.Ports[n]; !ok || !public {
			return fmt.Errorf("public port %q isn't exposed", n)
		}
	}
	return s.checkPorts(name, route.Ports)
}

// importable fails unless a box can be imported as name: nothing on the
// host has that name yet.
func (s *Server) importable(name string) error {
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	if !conf.HasTenant(s.Conf, conf.TenantOf(name)) {
		return fmt.Errorf("no tenant %q", conf.TenantOf(name))
	}
	// Boxes and services share names (see conf.Config.check).
	for _, kind := range []string{conf.KindBox, conf.KindService} {
		if _, err := os.Lstat(conf.Path(s.Conf, kind, name)); err == nil {
			return fmt.Errorf("%s already exists", conf.Path(s.Conf, kind, name))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if routes, err := proxy.LoadRoutes(s.Routes); err != nil {
		return err
	} else if _, ok := routes[name]; ok {
		return fmt.Errorf("%s is still exposed: cyac unexpose %s", name, name)
	}
	infos, err := s.Credentials.List(conf.TenantOf(name))
	if err != nil {
		return err
	}
	for _, i := range infos {
		if i.Box == name {
			return fmt.Errorf("%s still has credential %s: cyac credential rm", name, i.Name)
		}
	}
	return nil
}

// adoptFiles writes what an imported box keeps outside its dataset: its
// credentials, its route and, last, its file, which makes it a box.
func (s *Server) adoptFiles(name string, cybox []byte, route *proxy.Route, creds map[string][]byte) (err error) {
	sc := credential.Scope{Tenant: conf.TenantOf(name), Box: name}
	defer func() {
		if err != nil {
			for c := range creds {
				s.Credentials.Remove(sc, c)
			}
		}
	}()
	for c, data := range creds {
		if err := s.Credentials.Set(sc, c, data); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if route != nil {
		if err := proxy.SaveRoute(s.Routes, name, route); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				proxy.SaveRoute(s.Routes, name, nil)
			}
		}()
	}
	path := conf.Path(s.Conf, conf.KindBox, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(cybox)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(path)
	}
	return err
}
