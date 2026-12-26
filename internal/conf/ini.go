package conf

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// parseSection reads systemd-style INI syntax containing at most one [want]
// section (comments starting with # or ;, trailing backslash continuations).
func parseSection(r io.Reader, want string) ([]Setting, error) {
	var settings []Setting
	seen := false
	sc := bufio.NewScanner(r)
	for n := 0; sc.Scan(); {
		n++
		line := strings.TrimSpace(sc.Text())
		start := n
		for strings.HasSuffix(line, `\`) && sc.Scan() {
			n++
			line = strings.TrimSpace(strings.TrimSuffix(line, `\`)) + " " + strings.TrimSpace(sc.Text())
		}
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
		case line[0] == '[':
			if !strings.HasSuffix(line, "]") || len(line) < 3 {
				return nil, fmt.Errorf("line %d: bad section header %q", start, line)
			}
			name := line[1 : len(line)-1]
			if name != want {
				return nil, fmt.Errorf("unknown section [%s]", name)
			}
			if seen {
				return nil, fmt.Errorf("section [%s] given more than once", name)
			}
			seen = true
		default:
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				return nil, fmt.Errorf("line %d: want Key=Value, got %q", start, line)
			}
			k = strings.TrimSpace(k)
			if !seen {
				return nil, fmt.Errorf("line %d: %s= outside a section", start, k)
			}
			settings = append(settings, Setting{k, strings.TrimSpace(v)})
		}
	}
	return settings, sc.Err()
}

// fields holds the settings of one object, with a sticky first error so
// callers can read typed keys without repeated checks.
type fields struct {
	settings []Setting
	byKey    map[string][]string // those not read yet
	err      error
}

func newFields(settings []Setting) *fields {
	f := &fields{settings: settings, byKey: map[string][]string{}}
	for _, s := range settings {
		// Parse would read these back as something else.
		if s.Value != strings.TrimSpace(s.Value) || strings.ContainsAny(s.Value, "\r\n") || strings.HasSuffix(s.Value, `\`) {
			f.fail(fmt.Errorf("%s=%q: want one line, without spaces around it or a backslash at the end", s.Key, s.WithoutSecret().Value))
		}
		f.byKey[s.Key] = append(f.byKey[s.Key], s.Value)
	}
	return f
}

func (f *fields) fail(err error) {
	if f.err == nil && err != nil {
		f.err = err
	}
}

func (f *fields) one(key string) string {
	vs := f.all(key)
	if len(vs) > 1 {
		f.fail(fmt.Errorf("%s= given more than once", key))
		return ""
	}
	if len(vs) == 1 {
		return vs[0]
	}
	return ""
}

func (f *fields) all(key string) []string {
	vs := f.byKey[key]
	delete(f.byKey, key)
	return vs
}

func (f *fields) intIn(key string, lo, hi int) int {
	s := f.one(key)
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < lo || v > hi {
		f.fail(bad(key, s, fmt.Sprintf("want a number from %d to %d", lo, hi)))
		return 0
	}
	return v
}

// sizeMB parses a size with an M or G suffix (a bare number is MiB).
func (f *fields) sizeMB(key string) int {
	raw := f.one(key)
	if raw == "" {
		return 0
	}
	s, mult := raw, 1
	switch {
	case strings.HasSuffix(s, "G"):
		mult, s = 1024, strings.TrimSuffix(s, "G")
	case strings.HasSuffix(s, "M"):
		s = strings.TrimSuffix(s, "M")
	}
	v, err := strconv.Atoi(s)
	if err != nil || v <= 0 || v > 1<<30/mult {
		f.fail(bad(key, raw, "want a size like 512M or 4G"))
		return 0
	}
	return v * mult
}

func (f *fields) boolean(key string) bool {
	switch s := f.one(key); s {
	case "", "no", "false", "0":
		return false
	case "yes", "true", "1":
		return true
	default:
		f.fail(bad(key, s, "want yes or no"))
		return false
	}
}

// done returns any sticky error, or reports the first unknown key left over.
func (f *fields) done() error {
	if f.err != nil {
		return f.err
	}
	for _, s := range f.settings {
		if _, left := f.byKey[s.Key]; left {
			return fmt.Errorf("unknown key %s=", s.Key)
		}
	}
	return nil
}
