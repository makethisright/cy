package units

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Dir is where the units go. Like the objects they start, they are gone
// after a reboot.
const Dir = "/run/systemd/system"

// ours are the names that Generate gives: what doesn't match is not cradle's
// to touch.
var ours = regexp.MustCompile(`^(cradle\.target|cradle\.target\.wants/[^/]+|` +
	`cradle-(network|service|box|router|netns|attach|map|egress|dns)@[^/]+\.service|` +
	`[^/]+\.service\.d/50-cradle\.conf)$`)

// written lists the files and symlinks in dir that are ours, sorted.
func written(dir string) ([]string, error) {
	var out []string
	for _, pattern := range []string{"*", "*/*"} {
		paths, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return nil, err
		}
		for _, p := range paths {
			name, err := filepath.Rel(dir, p)
			if err != nil {
				return nil, err
			}
			if ours.MatchString(name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

func (o Output) has(name string) bool {
	_, file := o.Files[name]
	_, link := o.Symlinks[name]
	return file || link
}

// Stale lists the units in dir that must stop because o no longer has them:
// those of objects that are gone, and services' own units that no longer
// belong in a service's netns.
func (o Output) Stale(dir string) ([]string, error) {
	names, err := written(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, name := range names {
		if o.has(name) || strings.HasPrefix(name, Target) {
			continue
		}
		if u := strings.TrimSuffix(name, ".d/50-cradle.conf"); !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	return out, nil
}

// Sync makes dir contain o, and reports whether that changed anything.
func (o Output) Sync(dir string) (changed bool, err error) {
	names, err := written(dir)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if o.has(name) {
			continue
		}
		changed = true
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return changed, err
		}
		if d := filepath.Dir(name); d != "." {
			os.Remove(filepath.Join(dir, d)) // fails unless it is empty
		}
	}
	for name, content := range o.Files {
		path := filepath.Join(dir, name)
		if old, err := os.ReadFile(path); err == nil && string(old) == content {
			continue
		}
		changed = true
		if err := replace(path, func(tmp string) error { return os.WriteFile(tmp, []byte(content), 0o644) }); err != nil {
			return changed, err
		}
	}
	for name, target := range o.Symlinks {
		path := filepath.Join(dir, name)
		if old, err := os.Readlink(path); err == nil && old == target {
			continue
		}
		changed = true
		if err := replace(path, func(tmp string) error { return os.Symlink(target, tmp) }); err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// replace makes path what create makes at a temporary path.
func replace(path string, create func(tmp string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".cradle-tmp" // systemd ignores that suffix
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := create(tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
