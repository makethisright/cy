package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/credential"
)

// scopeTenant checks the scope a request names, a box that exists or a
// tenant there is, and returns its tenant. A box's tenant comes from its
// name; a tenant given with it must be the same.
func (s *Server) scopeTenant(tenant, box string) (string, error) {
	switch {
	case box != "":
		if _, err := s.box(box); err != nil {
			return "", err
		}
		t := conf.TenantOf(box)
		if tenant != "" && tenant != t {
			return "", fmt.Errorf("box %s is in tenant %q", box, t)
		}
		return t, nil
	case tenant == "":
		return "", errors.New("name a box, or the tenant for every box")
	case !conf.HasTenant(s.Conf, tenant):
		return "", fmt.Errorf("no tenant %q (no %s)", tenant, filepath.Join(s.Conf, tenant))
	}
	return tenant, nil
}

// credentialScope is the scope of a credential request (see scopeTenant).
func (s *Server) credentialScope(tenant, box string) (credential.Scope, error) {
	t, err := s.scopeTenant(tenant, box)
	return credential.Scope{Tenant: t, Box: box}, err
}

func (s *Server) listCredentials(w http.ResponseWriter, r *http.Request) {
	// ?tenant= picks the tenant; the default tenant without it.
	tenant := cmp.Or(r.URL.Query().Get("tenant"), conf.DefaultTenant)
	if !conf.HasTenant(s.Conf, tenant) {
		reply(w, nil, fmt.Errorf("no tenant %q", tenant))
		return
	}
	infos, err := s.Credentials.List(tenant)
	out := []api.Credential{}
	for _, i := range infos {
		out = append(out, api.Credential{Tenant: i.Tenant, Box: i.Box, Name: i.Name, Size: i.Size, Modified: i.Modified})
	}
	reply(w, out, err)
}

// credentialSlots lists the credentials box {name}'s image asks for, as
// its disk was last seeded, and whose each one gets.
func (s *Server) credentialSlots(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.box(name); err != nil {
		reply(w, nil, err)
		return
	}
	img := s.Run.Image(conf.KindBox, name)
	if img == nil {
		reply(w, nil, fmt.Errorf("box %s isn't seeded yet: its image's credentials are read on its first start", name))
		return
	}
	out := []api.CredentialSlot{}
	for _, c := range img.Credentials {
		sc, ok, err := s.Credentials.Which(conf.TenantOf(name), name, c)
		if err != nil {
			reply(w, nil, err)
			return
		}
		slot := api.CredentialSlot{Name: c, About: img.CredentialAbout[c]}
		switch {
		case ok && sc.Box != "":
			slot.From = "box"
		case ok:
			slot.From = "tenant"
		}
		out = append(out, slot)
	}
	reply(w, out, nil)
}

func (s *Server) setCredential(w http.ResponseWriter, r *http.Request) {
	var req api.SetCredential
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*credential.MaxSize)).Decode(&req); err != nil {
		reply(w, nil, err)
		return
	}
	name := r.PathValue("name")
	sc, err := s.credentialScope(req.Tenant, req.Box)
	if err == nil {
		err = s.Credentials.Set(sc, name, req.Data)
	}
	if err == nil {
		slog.Info("set credential", "name", name, "scope", sc.String(), "size", len(req.Data))
		go s.SyncBoxFiles()
	}
	reply(w, struct{}{}, err)
}

func (s *Server) removeCredential(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	q := r.URL.Query()
	sc, err := s.credentialScope(q.Get("tenant"), q.Get("box"))
	if err == nil {
		err = s.Credentials.Remove(sc, name)
	}
	if err == nil {
		slog.Info("removed credential", "name", name, "scope", sc.String())
		go s.SyncBoxFiles()
	}
	reply(w, struct{}{}, err)
}
