package conf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Setting is one key of an object. Some keys can repeat, such as Env=.
type Setting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Object is a network, service or box as it was declared: its settings,
// in order, not yet checked (see Build).
type Object struct {
	Kind     string    `json:"kind"`
	Name     string    `json:"name"` // full name (see FullName)
	Settings []Setting `json:"settings"`
}

// String is o in the format that Parse reads.
func (o Object) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", sections[o.Kind])
	for _, s := range o.Settings {
		fmt.Fprintf(&b, "%s=%s\n", s.Key, s.Value)
	}
	return b.String()
}

// Get lists the values of key.
func (o Object) Get(key string) []string {
	var out []string
	for _, s := range o.Settings {
		if s.Key == key {
			out = append(out, s.Value)
		}
	}
	return out
}

// Set replaces every value of key, where the first one was, or removes
// key if values is empty.
func (o *Object) Set(key string, values ...string) {
	at := slices.IndexFunc(o.Settings, func(s Setting) bool { return s.Key == key })
	kept := slices.DeleteFunc(slices.Clone(o.Settings), func(s Setting) bool { return s.Key == key })
	if at < 0 {
		at = len(kept)
	}
	added := make([]Setting, len(values))
	for i, v := range values {
		added[i] = Setting{key, v}
	}
	o.Settings = slices.Insert(kept, at, added...)
}

// Label is how messages refer to an object: "box web".
func Label(kind, name string) string { return strings.TrimPrefix(kind, "cy") + " " + name }

// sections is the one section each kind keeps its keys in.
var sections = map[string]string{
	KindNetwork: "Network",
	KindService: "Service",
	KindBox:     "Box",
}

// ValidKind reports whether objects of kind are declared, rather than
// derived from others.
func ValidKind(kind string) bool { return sections[kind] != "" }

// Parse reads the settings of an object of kind from an INI file.
func Parse(kind string, r io.Reader) ([]Setting, error) {
	if !ValidKind(kind) {
		return nil, fmt.Errorf("unknown kind %q", kind)
	}
	return parseSection(r, sections[kind])
}

// ReadDir reads a conf dir, where every object was a file
// <tenant>/<name>.<kind> before cyac had a database. It returns the tenants
// and their objects. It fails if any of the files can't be read as
// an object, but doesn't check the settings.
func ReadDir(dir string) (tenants []string, objs []Object, err error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var errs []error
	for _, e := range ents {
		tenant := e.Name()
		if !e.IsDir() || !ValidName(tenant) {
			continue
		}
		tenants = append(tenants, tenant)
		files, err := os.ReadDir(filepath.Join(dir, tenant))
		if err != nil {
			return nil, nil, err
		}
		for _, f := range files {
			name, kind, _ := strings.Cut(f.Name(), ".")
			if f.IsDir() || !ValidKind(kind) && kind != kindGateway {
				continue
			}
			path := filepath.Join(dir, tenant, f.Name())
			settings, err := readFile(path, kind, name)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", path, err))
				continue
			}
			objs = append(objs, Object{kind, FullName(name, tenant), settings})
		}
	}
	return tenants, objs, errors.Join(errs...)
}

func readFile(path, kind, name string) ([]Setting, error) {
	if kind == kindGateway {
		return nil, fmt.Errorf("%s is replaced by Route= and %s: see docs/networking-and-services.md", kindGateway, KindService)
	}
	if !ValidName(name) {
		return nil, errors.New("invalid name")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(kind, bytes.NewReader(data))
}
