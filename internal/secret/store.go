// Package secret stores service secrets under <dir>/<tenant>/<name>. Only
// service processes receive copies; boxes use credentials (see package
// credential).
package secret

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/makethisright/cradle/internal/conf"
)

// MaxSize is the maximum size of a secret in bytes.
const MaxSize = 64 << 10

// Store keeps secrets under Dir, by full name.
type Store struct{ Dir string }

func (s Store) path(name string) (string, error) {
	own, tenant, ok := conf.SplitName(name)
	if !ok {
		return "", fmt.Errorf("invalid name %q", name)
	}
	return filepath.Join(s.Dir, tenant, own), nil
}

// Set creates or replaces secret name, without a line break at the end of value.
func (s Store) Set(name string, value []byte) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	value = bytes.TrimSuffix(bytes.TrimSuffix(value, []byte("\n")), []byte("\r"))
	if len(value) == 0 || len(value) > MaxSize {
		return fmt.Errorf("a secret has 1 to %d bytes, not %d", MaxSize, len(value))
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(p+".new", value, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".new", p)
}

// Remove deletes secret name.
func (s Store) Remove(name string) error {
	p, err := s.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fmt.Errorf("no secret %s", name)
}

// Has reports whether secret name exists.
func (s Store) Has(name string) (bool, error) {
	p, err := s.path(name)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Info is a stored secret without its value.
type Info struct {
	Name     string // full name
	Modified time.Time
}

// List returns all secrets for tenant, sorted by name.
func (s Store) List(tenant string) ([]Info, error) {
	files, err := os.ReadDir(filepath.Join(s.Dir, tenant))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []Info
	for _, f := range files {
		if !conf.ValidName(f.Name()) {
			continue // .new
		}
		st, err := f.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed meanwhile
		}
		if err != nil {
			return nil, err
		}
		out = append(out, Info{conf.FullName(f.Name(), tenant), st.ModTime()})
	}
	return out, nil
}
