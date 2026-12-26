package link

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	// OwnPrefix is the proxy's on every host: nothing under it reaches a box,
	// public or not. On the root domain, the source's pages are under it.
	OwnPrefix = "/__cradle/"
	LoginPath = OwnPrefix + "login"
)

// Site is where a proxy serves the ports of a source: a root domain, and the
// port that browsers reach it on.
type Site struct {
	Domain    string // in lower case
	HTTPSPort int    // 0 is 443
}

var validDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// Domain returns s as a Site has it, if it is a domain name.
func Domain(s string) (string, error) {
	d := strings.TrimSuffix(strings.ToLower(s), ".")
	if !validDomain.MatchString(d) {
		return "", fmt.Errorf("%q is not a domain name like boxes.example.com", s)
	}
	return d, nil
}

// ParseSite reads https://<domain>[:<port>].
func ParseSite(s string) (Site, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Site{}, fmt.Errorf("bad URL %q, want https://<domain>[:<port>]", s)
	}
	site := Site{HTTPSPort: 443}
	if p := u.Port(); p != "" {
		if site.HTTPSPort, err = strconv.Atoi(p); err != nil || site.HTTPSPort < 1 || site.HTTPSPort > 65535 {
			return Site{}, fmt.Errorf("bad port in %q", s)
		}
	}
	site.Domain, err = Domain(u.Hostname())
	return site, err
}

// Has reports whether host is the root domain or below it.
func (s Site) Has(host string) bool {
	return host == s.Domain || strings.HasSuffix(host, "."+s.Domain)
}

// Separate fails if one of sites has another's domain, because a hostname could
// then belong to both.
func Separate(sites []Site) error {
	for i, a := range sites {
		for j, b := range sites {
			if i != j && a.Has(b.Domain) {
				return fmt.Errorf("%s and %s must not be the same or below one another", a.Domain, b.Domain)
			}
		}
	}
	return nil
}

// Host is where port name of box answers: <name>.<box>.<domain>.
func (s Site) Host(box, name string) string {
	return strings.ToLower(name + "." + box + "." + s.Domain)
}

// URL is that of path on host, which is the root domain or below it.
func (s Site) URL(host, path string) string {
	return "https://" + AddPort(host, s.HTTPSPort) + path
}

// LoginURL is a link that logs a browser in with tok on the root domain. It
// goes on to host to, or if that is empty, to next on the root domain.
func (s Site) LoginURL(tok, to, next string) string {
	q := url.Values{"token": {tok}}
	if to != "" {
		q.Set("to", to)
	}
	if next != "" {
		q.Set("next", next)
	}
	return s.URL(s.Domain, LoginPath+"?"+q.Encode())
}

// AddPort is host as URLs have it: with the port, unless that is 443, or 0
// for the default.
func AddPort(host string, port int) string {
	if port == 0 || port == 443 {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
