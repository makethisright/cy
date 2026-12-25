// Package conftest reads objects from files, for tests.
package conftest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
)

// Objects are the objects in dir, a file <tenant>/<name>.<kind> each.
func Objects(t *testing.T, dir string) []conf.Object {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*.*"))
	if err != nil {
		t.Fatal(err)
	}
	var objs []conf.Object
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		name, kind, _ := strings.Cut(filepath.Base(path), ".")
		settings, err := conf.Parse(kind, f)
		f.Close()
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		objs = append(objs, conf.Object{Kind: kind, Name: conf.FullName(name, filepath.Base(filepath.Dir(path))), Settings: settings})
	}
	return objs
}
