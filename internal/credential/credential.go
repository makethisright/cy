// Package credential keeps the credentials boxes ask for, as files in
// the daemon's state dir, each scoped to a whole tenant or one box:
//
//	<dir>/<tenant>/tenant/<name>     every box of the tenant
//	<dir>/<tenant>/box/<box>/<name>  one box, over the tenant's
//
// A box gets them at /run/cyac/credentials/<name> once its image asks
// for them (see box.Defaults.Credentials).
package credential

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// MaxSize is the largest credential: they are keys and tokens, not data.
const MaxSize = 64 << 10

var validName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)

// ValidName reports whether name can name a credential: a file name, no
// dot first.
func ValidName(name string) bool { return validName.MatchString(name) }

// Scope is who gets a credential: every box of Tenant, or only Box.
type Scope struct {
	Tenant string `json:"tenant"`
	Box    string `json:"box,omitempty"`
}

// Info describes a stored credential, without its contents.
type Info struct {
	Scope
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// Store keeps credentials under Dir.
type Store struct{ Dir string }

func (s Store) path(sc Scope, name string) string {
	if sc.Box != "" {
		return filepath.Join(s.Dir, sc.Tenant, "box", sc.Box, name)
	}
	return filepath.Join(s.Dir, sc.Tenant, "tenant", name)
}

// Set stores data as credential name of sc, replacing any it had.
func (s Store) Set(sc Scope, name string, data []byte) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid credential name %q", name)
	}
	if len(data) > MaxSize {
		return fmt.Errorf("credential is %d bytes, more than %d", len(data), MaxSize)
	}
	p := s.path(sc, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(p+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".new", p)
}

// Get returns credential name of sc.
func (s Store) Get(sc Scope, name string) ([]byte, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid credential name %q", name)
	}
	return os.ReadFile(s.path(sc, name))
}

// Remove deletes credential name of sc.
func (s Store) Remove(sc Scope, name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid credential name %q", name)
	}
	err := os.Remove(s.path(sc, name))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no credential %q for %s", name, sc)
	}
	return err
}

// List describes every credential of tenant, its own first, then its
// boxes', by name.
func (s Store) List(tenant string) ([]Info, error) {
	var out []Info
	root := filepath.Join(s.Dir, tenant)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || d.IsDir() || filepath.Ext(p) == ".new" {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		sc := Scope{Tenant: tenant}
		switch dir := filepath.Dir(rel); {
		case dir == "tenant":
		case filepath.Dir(dir) == "box":
			sc.Box = filepath.Base(dir)
		default:
			return nil
		}
		out = append(out, Info{sc, d.Name(), st.Size(), st.ModTime()})
		return nil
	})
	slices.SortStableFunc(out, func(a, b Info) int {
		if a.Box != b.Box {
			if a.Box == "" {
				return -1
			}
			if b.Box == "" {
				return 1
			}
		}
		return 0
	})
	return out, err
}

// For returns box's credential name: its own if it has one, else its
// tenant's. ok is false if neither has it.
func (s Store) For(tenant, box, name string) (data []byte, ok bool, err error) {
	sc, ok, err := s.Which(tenant, box, name)
	if !ok {
		return nil, false, err
	}
	data, err = os.ReadFile(s.path(sc, name))
	return data, err == nil, err
}

// Which returns whose credential name box gets: its own if it has one,
// else its tenant's. ok is false if neither has it.
func (s Store) Which(tenant, box, name string) (sc Scope, ok bool, err error) {
	if !ValidName(name) {
		return Scope{}, false, fmt.Errorf("invalid credential name %q", name)
	}
	for _, sc := range []Scope{{tenant, box}, {Tenant: tenant}} {
		_, err := os.Stat(s.path(sc, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		return sc, err == nil, err
	}
	return Scope{}, false, nil
}

func (sc Scope) String() string {
	if sc.Box != "" {
		return "box " + sc.Box
	}
	return "tenant " + sc.Tenant
}
