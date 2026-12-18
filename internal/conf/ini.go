package conf

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type entry struct {
	key, value string
	line       int
}

// fields holds the parsed key/value pairs of one expected INI section, with a
// sticky first error so callers can read typed keys without repeated checks.
type fields struct {
	section string
	byKey   map[string][]entry
	err     error
}

// parseSection reads systemd-style INI syntax containing at most one [want]
// section (comments starting with # or ;, trailing backslash continuations).
func parseSection(r io.Reader, want string) (*fields, error) {
	f := &fields{section: want, byKey: map[string][]entry{}}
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
			f.byKey[k] = append(f.byKey[k], entry{k, strings.TrimSpace(v), start})
		}
	}
	return f, sc.Err()
}

func (f *fields) fail(err error) {
	if f.err == nil && err != nil {
		f.err = err
	}
}

func (f *fields) one(key string) string {
	es := f.byKey[key]
	delete(f.byKey, key)
	if len(es) > 1 {
		f.fail(fmt.Errorf("line %d: [%s] %s= given more than once", es[1].line, f.section, key))
		return ""
	}
	if len(es) == 1 {
		return es[0].value
	}
	return ""
}

func (f *fields) all(key string) []string {
	var vs []string
	for _, e := range f.byKey[key] {
		vs = append(vs, e.value)
	}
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
	var first *entry
	for _, es := range f.byKey {
		if first == nil || es[0].line < first.line {
			first = &es[0]
		}
	}
	if first != nil {
		return fmt.Errorf("line %d: [%s] unknown key %s=", first.line, f.section, first.key)
	}
	return nil
}
