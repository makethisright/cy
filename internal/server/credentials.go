package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/credential"
	"github.com/makethisright/cy/internal/token"
)

// tenant is box's tenant. There is only token.DefaultTenant for now.
func (s *Server) tenant(box string) string { return token.DefaultTenant }

// credentialScope checks the scope a request names: a box that exists,
// or a tenant there is.
func (s *Server) credentialScope(tenant, box string) (credential.Scope, error) {
	switch {
	case box != "":
		if _, err := s.box(box); err != nil {
			return credential.Scope{}, err
		}
		t := s.tenant(box)
		if tenant != "" && tenant != t {
			return credential.Scope{}, fmt.Errorf("box %s is in tenant %q", box, t)
		}
		return credential.Scope{Tenant: t, Box: box}, nil
	case tenant == "":
		return credential.Scope{}, errors.New("name a box, or the tenant for every box")
	case tenant != token.DefaultTenant:
		return credential.Scope{}, fmt.Errorf("no tenant %q; there is only %q for now", tenant, token.DefaultTenant)
	}
	return credential.Scope{Tenant: tenant}, nil
}

func (s *Server) listCredentials(w http.ResponseWriter, r *http.Request) {
	infos, err := s.Credentials.List(token.DefaultTenant)
	out := []api.Credential{}
	for _, i := range infos {
		out = append(out, api.Credential{Tenant: i.Tenant, Box: i.Box, Name: i.Name, Size: i.Size, Modified: i.Modified})
	}
	reply(w, out, err)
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
