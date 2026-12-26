package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"

	"github.com/makethisright/cradle/internal/proxy/auth"
)

// Sites is a proxy for several root domains, which must be separate (see
// link.Separate).
type Sites []*Server

func (ss Sites) find(host string) *Server {
	for _, s := range ss {
		if s.Has(host) {
			return s
		}
	}
	return nil
}

func (ss Sites) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := ss.find(auth.Hostname(r.Host))
	if s == nil {
		http.NotFound(w, r)
		return
	}
	s.ServeHTTP(w, r)
}

// HostPolicy only lets ACME issue certificates for the root domains and
// exposed hosts.
func (ss Sites) HostPolicy(_ context.Context, host string) error {
	host = auth.Hostname(host)
	if s := ss.find(host); s != nil {
		if _, ok := s.port(host); ok || host == s.Domain {
			return nil
		}
	}
	return errors.New("unknown host")
}

// KnownNamesOnly wraps getCert so that a handshake without a server name,
// or for one HostPolicy refuses, ends in an unrecognized_name alert
// (RFC 6066, section 3). crypto/tls sends that alert when GetCertificate
// returns no certificate and no error, and the config has no
// Certificates of its own; for any error it sends internal_error.
func (ss Sites) KnownNamesOnly(getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		if hello.ServerName == "" || ss.HostPolicy(hello.Context(), hello.ServerName) != nil {
			return nil, nil
		}
		return getCert(hello)
	}
}
