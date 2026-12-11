package server

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/archive"
	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/credential"
)

// fakeHost puts a zfs on PATH whose only datasets are root disks, which
// sends a box's image record as its dataset's files and receives it into
// the new dataset's mount point, and a mount and umount that do nothing.
// Received disks appear under box.DevDir. It returns zfs's log.
func fakeHost(t *testing.T, imageRecord string) string {
	t.Helper()
	bin := t.TempDir()
	old := box.DevDir
	box.DevDir = t.TempDir()
	t.Cleanup(func() { box.DevDir = old })
	log := filepath.Join(bin, "log")
	zfs := `#!/bin/sh
echo "$*" >> ` + log + `
for a; do last="$a"; done
case "$1" in
get) case "$*" in *volsize*) echo 1073741824 ;; *) echo yes ;; esac ;;
list)
	case "$*,$last" in
	*-r*,*/root) printf '%s\tvolume\n' "$last" ;;
	*-r*) printf '%s\tfilesystem\n' "$last" ;;
	*,*/root*) echo "$last" ;;
	*) echo "dataset does not exist" >&2; exit 1 ;;
	esac ;;
send)
	case "$last" in */root@*) echo disk ;; *) cat ` + imageRecord + ` ;; esac ;;
receive)
	mp=
	for a; do case "$a" in mountpoint=*) mp="${a#mountpoint=}" ;; esac; done
	if [ -n "$mp" ]; then mkdir -p "$mp" && cat > "$mp/image.json"
	else cat > /dev/null; mkdir -p "` + box.DevDir + `/$last"; fi ;;
esac
`
	for name, script := range map[string]string{"zfs": zfs, "mount": "#!/bin/sh\n", "umount": "#!/bin/sh\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return log
}

// A box exports with its file, route and, if asked, credentials, and
// imports under another name, with or without a new machine ID. Names
// in use, missing tenants and exports without a dataset are refused.
func TestExportImport(t *testing.T) {
	s := testServer(t)
	s.Credentials = credential.Store{Dir: t.TempDir()}
	s.Run.Dataset = "tank"
	h := s.Handler()
	var reloads int
	old := systemctl
	systemctl = func(args ...string) error { reloads++; return nil }
	t.Cleanup(func() { systemctl = old })

	files := filepath.Join(s.Run.State, "disks", "a")
	os.MkdirAll(files, 0o700)
	rec, _ := json.Marshal(box.Record{Name: "a", Image: "i", MachineID: "0123456789abcdef0123456789abcdef"})
	os.WriteFile(filepath.Join(files, "image.json"), rec, 0o600)
	log := fakeHost(t, filepath.Join(files, "image.json"))
	if _, err := s.addRoute("a", api.Expose{Ports: map[string]int{"web": 80}, Public: true}); err != nil {
		t.Fatal(err)
	}
	s.Credentials.Set(credential.Scope{Tenant: "default", Box: "a"}, "ssh", []byte("secret"))

	export := func(query string) []byte {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/boxes/a/export"+query, nil))
		if w.Code != 200 {
			t.Fatalf("export: %d %s", w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	importAs := func(file []byte, query string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/boxes/import?"+query, bytes.NewReader(file)))
		return w.Code, w.Body.String()
	}

	withCreds := export("?credentials=yes")
	if code, body := importAs(withCreds, "name=c&machine_id=new"); code != 200 {
		t.Fatalf("import: %d %s", code, body)
	}
	if b := s.Run.Image("cybox", "c"); b == nil || b.Name != "c" || b.MachineID == "" || b.MachineID == "0123456789abcdef0123456789abcdef" {
		t.Errorf("image record %+v", b)
	}
	if _, err := s.box("c"); err != nil {
		t.Error(err)
	}
	if data, _, _ := s.Credentials.For("default", "c", "ssh"); string(data) != "secret" {
		t.Errorf("credential %q", data)
	}
	var e struct{ Ports map[string]int }
	if data, err := os.ReadFile(filepath.Join(s.Routes, "c.json")); err != nil || json.Unmarshal(data, &e) != nil || e.Ports["web"] != 80 {
		t.Errorf("route %s, %v", data, err)
	}
	if reloads != 1 {
		t.Errorf("%d daemon-reloads", reloads)
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{
		"snapshot -r tank/boxes/a@cyac-export-",
		"send tank/boxes/a/root@cyac-export-",
		"receive -u -o mountpoint=" + filepath.Join(s.Run.State, "disks", "c") + " tank/boxes/c\n",
		"receive -u -o volmode=dev tank/boxes/c/root\n",
		"destroy -r tank/boxes/c@cyac-export-",
		"destroy -r tank/boxes/a@cyac-export-",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("zfs not called with %q:\n%s", want, calls)
		}
	}

	if code, _ := importAs(export(""), "name=d"); code != 200 {
		t.Fatal("import without credentials failed")
	}
	if b := s.Run.Image("cybox", "d"); b == nil || b.MachineID != "0123456789abcdef0123456789abcdef" {
		t.Errorf("kept machine ID: %+v", b)
	}
	if _, ok, _ := s.Credentials.For("default", "d", "ssh"); ok {
		t.Error("credentials came without being asked for")
	}

	var noDataset bytes.Buffer
	a, _ := archive.NewWriter(&noDataset, archive.Manifest{Name: "a", Snapshot: "s"})
	a.File("box.cybox", []byte("[Box]\nImage=i\nNetwork=dev\n"))
	a.Close()
	for query, file := range map[string][]byte{
		"name=b":          withCreds,                    // a box already has it
		"":                withCreds,                    // so does a
		"name=e.nowhere":  withCreds,                    // no such tenant
		"name=e":          noDataset.Bytes(),            // nothing to make it of
		"name=e&x=broken": withCreds[:len(withCreds)/2], // cut short
	} {
		if code, _ := importAs(file, query); code == 200 {
			t.Errorf("imported with %q", query)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Conf, "default", "e.cybox")); err == nil {
		t.Error("a failed import left its file")
	}
}
