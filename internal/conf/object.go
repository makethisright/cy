package conf

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
)

// Setting is one key of an object. Some keys can repeat, such as Env=.
type Setting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// WithoutSecret is s as messages and the admin panel show it. Of Env= that is
// only the variable's name, because its value can be a secret.
func (s Setting) WithoutSecret() Setting {
	if s.Key == "Env" {
		name, _, ok := strings.Cut(s.Value, "=")
		if !ok || name == "" || strings.ContainsFunc(name, unicode.IsSpace) {
			name = "(not shown)"
		}
		s.Value = name
	}
	return s
}

// Object is a network, service or box as it was declared: its settings,
// in order, not yet checked (see Build).
type Object struct {
	Kind     string    `json:"kind"`
	Name     string    `json:"name"` // full name (see FullName)
	Settings []Setting `json:"settings"`
}

// Key is what an object goes by.
type Key struct{ Kind, Name string }

func (o Object) Key() Key { return Key{o.Kind, o.Name} }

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
func Label(kind, name string) string { return kind + " " + name }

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
