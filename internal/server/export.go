package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/archive"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/proxy"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/sh"
	"github.com/makethisright/cradle/internal/state"
)

// An export file (see package archive) holds, after its manifest:
//
//	box.ini          the box's settings (conf.Object.String)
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
	objs, err := s.State.Objects()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(objs, func(o conf.Object) bool { return o.Kind == conf.KindBox && o.Name == name })
	if i < 0 {
		return nil, fmt.Errorf("no box %q", name)
	}
	files := []file{{"box.ini", []byte(objs[i].String())}}
	routes, err := s.State.Exposed()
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
func (s *Server) importBox(r *http.Request) (any, error) {
	q := r.URL.Query()
	for _, k := range []string{"machine_id", "host_keys"} {
		if v := q.Get(k); v != "" && v != "keep" && v != "new" {
			return nil, fmt.Errorf("%s=%q: want keep or new", k, v)
		}
	}
	id := run.Identity{NewMachineID: q.Get("machine_id") == "new", NewHostKeys: q.Get("host_keys") == "new"}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	name, err := s.importFile(r.Body, q.Get("name"), id)
	return api.Imported{Name: name}, err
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
		decl  *conf.Object
		route *proxy.Route
		creds = map[string][]byte{}
		imp   *run.Import

		notApplied error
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
			case entry == "box.ini":
				decl, err = s.readBox(name, r)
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
			case entry == "box" && decl != nil:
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
		notApplied, err = s.adopt(*decl, route, creds)
		return err
	}()
	if err != nil {
		if imp != nil {
			err = errors.Join(err, imp.Abort())
		}
		return "", err
	}
	slog.Info("imported box", "box", name, "from", id.From, "new_machine_id", id.NewMachineID, "new_host_keys", id.NewHostKeys)
	return name, notApplied
}

// readBox reads an export's box.ini as box name, and checks that it can
// be added.
func (s *Server) readBox(name string, r io.Reader) (*conf.Object, error) {
	data, err := archive.ReadFile(r)
	if err != nil {
		return nil, err
	}
	settings, err := conf.Parse(conf.KindBox, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	o := conf.Object{Kind: conf.KindBox, Name: name, Settings: settings}
	return &o, s.State.Check(s.Run.InUse, func(objs state.Objects) error { return objs.Add(o) })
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
	if err := s.hasTenant(conf.TenantOf(name)); err != nil {
		return err
	}
	objs, err := s.State.Objects()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(objs, func(o conf.Object) bool { return o.Kind == conf.KindBox && o.Name == name }) {
		return fmt.Errorf("box %s already exists", name)
	}
	if routes, err := s.State.Exposed(); err != nil {
		return err
	} else if _, ok := routes[name]; ok {
		return fmt.Errorf("%s is still exposed: cradle unexpose %s", name, name)
	}
	infos, err := s.Credentials.List(conf.TenantOf(name))
	if err != nil {
		return err
	}
	for _, i := range infos {
		if i.Box == name {
			return fmt.Errorf("%s still has credential %s: cradle credential rm", name, i.Name)
		}
	}
	return nil
}

// adopt saves what an imported box keeps outside its dataset: its
// credentials, its route and, last, its settings, which make it a box.
// notApplied is why the host doesn't follow what was saved.
func (s *Server) adopt(decl conf.Object, route *proxy.Route, creds map[string][]byte) (notApplied, err error) {
	name := decl.Name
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
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if route != nil {
		if err := s.State.SaveExposed(name, route); err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				s.State.SaveExposed(name, nil)
			}
		}()
	}
	ch, err := s.change(func(objs state.Objects) error { return objs.Add(decl) })
	if ch != nil {
		return err, nil
	}
	return nil, err
}
