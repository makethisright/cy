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
	"strings"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/archive"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/httpapi"
	"github.com/makethisright/cradle/internal/run"
)

// An export file (see package archive) holds, after its manifest:
//
//	box.ini          the box's settings (conf.Object.String)
//	route.json       its exposed ports, if it has any (route)
//	credentials/<n>  its own credentials, if asked for
//	box/             its dataset's own files, as zfs send (see run.Export)
//	disk/<disk>/     each of its disks (root, data, prev), as zfs send
//
// Its grants and its address stay on the host: an import gets a new
// address, and tokens are made anew.

// export streams box {name} as an export file.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.hasBox(name); err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	files, err := s.exportFiles(name, r.URL.Query().Get("credentials") == "yes")
	if err != nil {
		httpapi.Reply(w, nil, err)
		return
	}
	exp, err := s.Run.ExportBox(name)
	if err != nil {
		httpapi.Reply(w, nil, err)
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

// route has the exposed ports of an exported box, by name.
type route struct {
	Ports  map[string]int  `json:"ports,omitempty"`
	Public map[string]bool `json:"public_ports,omitempty"`
	// Endpoints is absent for a port of the default endpoint in old exports.
	Endpoints map[string][]string `json:"edges,omitempty"`
}

func routeOf(rules []core.Rule) route {
	rt := route{Ports: map[string]int{}, Public: map[string]bool{}, Endpoints: map[string][]string{}}
	for _, r := range rules {
		rt.Ports[r.Name] = r.To.Port
		if r.Public {
			rt.Public[r.Name] = true
		}
		rt.Endpoints[r.Name] = append(rt.Endpoints[r.Name], r.From.Name)
	}
	return rt
}

// rules are the rules that expose rt's ports as those of box name.
func (rt route) rules(name, defaultEndpoint string) ([]core.Rule, error) {
	var out []core.Rule
	for n, port := range rt.Ports {
		endpoints := rt.Endpoints[n]
		if len(endpoints) == 0 && defaultEndpoint == "" {
			return nil, fmt.Errorf("port %q has no endpoint, and neither has the daemon", n)
		}
		if len(endpoints) == 0 {
			endpoints = []string{defaultEndpoint}
		}
		for _, e := range endpoints {
			out = append(out, core.Expose(e, name, n, port, rt.Public[n]))
		}
	}
	return out, nil
}

// exportFiles are the files of box name's export, all but its dataset.
func (s *Server) exportFiles(name string, credentials bool) ([]file, error) {
	st, err := s.Objects.Load()
	if err != nil {
		return nil, err
	}
	o, err := st.Object(conf.KindBox, name)
	if err != nil {
		return nil, err
	}
	files := []file{{"box.ini", []byte(o.String())}}
	if rules := st.Exposed(name); len(rules) > 0 {
		data, err := json.Marshal(routeOf(rules))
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
		rules []core.Rule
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
			case entry == "route.json" && decl != nil:
				rules, err = s.readRoute(*decl, r)
			case isCred && box.ValidCredential(cred):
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
		notApplied, err = s.adopt(*decl, rules, creds)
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
	return &o, s.Objects.Check(core.Change{Put: []conf.Object{o}})
}

// readRoute reads an export's route.json as the rules to box decl, and checks
// that they can be added with it.
func (s *Server) readRoute(decl conf.Object, r io.Reader) ([]core.Rule, error) {
	data, err := archive.ReadFile(r)
	if err != nil {
		return nil, err
	}
	var rt route
	if err := json.Unmarshal(data, &rt); err != nil {
		return nil, err
	}
	if len(rt.Ports) == 0 {
		return nil, errors.New("no ports")
	}
	for n := range rt.Public {
		if _, ok := rt.Ports[n]; !ok {
			return nil, fmt.Errorf("public port %q isn't exposed", n)
		}
	}
	rules, err := rt.rules(decl.Name, s.DefaultEndpoint)
	if err != nil {
		return nil, err
	}
	return rules, s.Objects.Check(core.Change{Put: []conf.Object{decl}, AddRules: rules})
}

// importable fails unless a box can be imported as name: nothing on the
// host has that name yet.
func (s *Server) importable(name string) error {
	if !conf.ValidFullName(name) {
		return fmt.Errorf("invalid name %q", name)
	}
	st, err := s.Objects.Load()
	if err != nil {
		return err
	}
	if err := st.HasTenant(conf.TenantOf(name)); err != nil {
		return err
	}
	if _, err := st.Object(conf.KindBox, name); err == nil {
		return fmt.Errorf("box %s already exists", name)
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
// credentials, and its settings and rules, which make it a box.
// notApplied is why the host doesn't follow what was saved.
func (s *Server) adopt(decl conf.Object, rules []core.Rule, creds map[string][]byte) (notApplied, err error) {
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
	_, after, err := core.Update(s.Objects, func(st *core.State) (core.Change, error) {
		c, err := addNew(decl)(st)
		c.AddRules = rules
		return c, err
	})
	if after == nil {
		return nil, err
	}
	return err, nil
}
