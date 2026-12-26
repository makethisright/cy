package conf

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// ServiceType is a prefab for services. A service with its name as Type= has
// the type's settings instead of Unit=, and runs in a unit that cradle writes.
type ServiceType struct {
	Name     string        `json:"name"`
	About    string        `json:"about"` // completes "<name> is ..."
	Settings []TypeSetting `json:"settings"`
	// Process is what a service runs. It gets the settings that the service
	// has, by key, and fails if they can't work.
	Process func(settings map[string]string) (Process, error) `json:"-"`
}

// TypeSetting is a key that services of a type have, once at most.
type TypeSetting struct {
	Key      string `json:"key"`
	Usage    string `json:"usage"`
	Required bool   `json:"required,omitempty"`
	File     bool   `json:"file,omitempty"` // an absolute path on the host, or secret:<name>
}

// Process is a program that accepts connections in a service's netns. It runs
// without privileges, and can't write to the host.
type Process struct {
	Program string // a binary that is installed next to cradle
	Args    []string
	// Files are paths of files on the host, which can be for root only, by the
	// flag of Program that gets the path of a copy. The copy is made when the
	// process starts.
	Files map[string]string
	Hosts []string // that it connects to: DNS names, or IP addresses
}

// Unreachable lists the hosts that s's process connects to, but that none of
// its routes leads to. Names are as in a Route.
func (s *Service) Unreachable() []string {
	if s.Process == nil {
		return nil
	}
	var out []string
	for _, host := range s.Process.Hosts {
		host, isName := DNSName(host)
		if !slices.ContainsFunc(s.Routes, func(r Route) bool {
			if r.Name == "" {
				return !strings.HasSuffix("."+host, "."+Domain) // the resolver keeps those from an exit
			}
			return isName && r.Name == host
		}) {
			out = append(out, host)
		}
	}
	return out
}

// SecretsDir has the secrets that services use, as <tenant>/<name>.
const SecretsDir = "/var/lib/cradle/secrets"

// SecretPrefix is before the name of a secret in a setting that is a File.
const SecretPrefix = "secret:"

// Secrets are the full names of the secrets that service o's settings refer to:
// secret:<name> is one of o's tenant.
func (o Object) Secrets() []string {
	var out []string
	for _, s := range o.Settings {
		// Unit=secret:x.service is a unit.
		if name, ok := strings.CutPrefix(s.Value, SecretPrefix); ok && o.Kind == KindService && ValidName(name) {
			out = append(out, FullName(name, TenantOf(o.Name)))
		}
	}
	return out
}

// checkFile checks the setting key=v of a type that has a File.
func checkFile(key, v string) error {
	if name, ok := strings.CutPrefix(v, SecretPrefix); ok {
		if !ValidName(name) {
			return bad(key, v, "want secret:<name>")
		}
		return nil
	}
	// systemd's LoadCredential= can't have a path with a space.
	if !filepath.IsAbs(v) || filepath.Clean(v) != v || strings.ContainsAny(v, " \t\"'\\") {
		return bad(key, v, "want secret:<name>, or a clean absolute path without spaces, quotes or backslashes")
	}
	return nil
}

// needsType fails if a service without Type= has a setting of one of types.
func needsType(types []ServiceType, f *fields) {
	for _, t := range types {
		for _, s := range t.Settings {
			if len(f.byKey[s.Key]) > 0 {
				f.fail(fmt.Errorf("%s= needs Type=%s", s.Key, t.Name))
			}
		}
	}
}

// parseType reads the settings of a service of tenant with Type=name.
func parseType(name, tenant string, types []ServiceType, f *fields) *Process {
	i := slices.IndexFunc(types, func(t ServiceType) bool { return t.Name == name })
	if i < 0 {
		var known []string
		for _, t := range types {
			known = append(known, t.Name)
		}
		f.fail(bad("Type", name, "unknown type, want one of: "+strings.Join(known, ", ")))
		return nil
	}
	settings := map[string]string{}
	for _, s := range types[i].Settings {
		v := f.one(s.Key)
		switch {
		case v == "" && s.Required:
			f.fail(fmt.Errorf("needs %s= for Type=%s", s.Key, name))
		case v != "":
			if s.File {
				f.fail(checkFile(s.Key, v))
			}
			settings[s.Key] = v
		}
	}
	if f.err != nil {
		return nil
	}
	p, err := types[i].Process(settings)
	f.fail(err)
	for flag, file := range p.Files {
		if secret, ok := strings.CutPrefix(file, SecretPrefix); ok {
			p.Files[flag] = filepath.Join(SecretsDir, tenant, secret)
		}
	}
	return &p
}
