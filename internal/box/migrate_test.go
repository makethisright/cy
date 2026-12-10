package box

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The old layout's files move into the dataset's mount point, and an
// image record's FillFrom follows the prev disk's new name.
func TestMigrateFiles(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	old := filepath.Join(s.Dir, "disks")
	os.MkdirAll(s.Files("a"), 0o700)
	rec, _ := json.Marshal(Box{Name: "a", Image: "i", FillFrom: "a.prev"})
	os.WriteFile(filepath.Join(old, "a.json"), rec, 0o600)
	os.WriteFile(filepath.Join(old, "a.reseed"), []byte("force"), 0o600)
	os.WriteFile(filepath.Join(old, "ab.json"), rec, 0o600)

	files, err := s.oldFiles("a")
	if err != nil || len(files) != 2 {
		t.Fatalf("old files %v, %v", files, err)
	}
	for from, to := range files {
		if err := s.moveOldFile("a", from, to); err != nil {
			t.Fatal(err)
		}
	}
	var b Box
	data, _ := os.ReadFile(filepath.Join(s.Files("a"), "image.json"))
	if err := json.Unmarshal(data, &b); err != nil || b.FillFrom != Prev || b.Image != "i" {
		t.Errorf("image.json %s, %v", data, err)
	}
	if mark, _ := os.ReadFile(filepath.Join(s.Files("a"), "reseed")); string(mark) != "force" {
		t.Errorf("reseed %q", mark)
	}
	if files, _ := s.oldFiles("a"); len(files) != 0 {
		t.Errorf("left behind %v", files)
	}
	if _, err := os.Stat(filepath.Join(old, "ab.json")); err != nil {
		t.Error("moved another box's file")
	}
}

// A name whose old disks could also be another workload's is left for
// a person to move, whichever of the two starts first.
func TestMigrateAmbiguous(t *testing.T) {
	for name, other := range map[string]string{"a": "a.data", "a.data": "a"} {
		log := fakeZFS(t, true)
		s := Store{Dir: t.TempDir(), Dataset: "tank/boxes", Workload: func(full string) bool { return full == other }}
		os.MkdirAll(filepath.Join(s.Dir, "disks"), 0o700)
		os.WriteFile(filepath.Join(s.Dir, "disks", name+".json"), []byte("{}"), 0o600)
		if err := s.migrate(name); err == nil || !strings.Contains(err.Error(), "move it by hand") {
			t.Errorf("migrated %s beside workload %s: %v", name, other, err)
		}
		if calls, _ := os.ReadFile(log); strings.TrimSpace(string(calls)) != "list -H -o name,type -d 1 tank/boxes" {
			t.Errorf("%s: zfs calls:\n%s", name, calls)
		}
	}
}
