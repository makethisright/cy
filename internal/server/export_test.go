package server

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/archive"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/proxy"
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
	s.Run.Dataset = "tank"
	h := s.Handler()
	systemd := fakeSystemctl(s)

	imgPath := writeImageRecord(t, s, "a", box.Record{Name: "a", Image: "i", MachineID: "0123456789abcdef0123456789abcdef"})
	log := fakeHost(t, imgPath)
	mustCall(t, h, "PUT", "/v1/boxes/a/route", api.Expose{Ports: map[string]int{"web": 80}, Public: true}, nil)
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
	systemd.calls = nil
	if code, body := importAs(withCreds, "name=c&machine_id=new"); code != 200 {
		t.Fatalf("import: %d %s", code, body)
	}
	if b := s.Run.Image("c"); b == nil || b.Name != "c" || b.MachineID == "" || b.MachineID == "0123456789abcdef0123456789abcdef" {
		t.Errorf("image record %+v", b)
	}
	if err := s.hasBox("c"); err != nil {
		t.Error(err)
	}
	if data, _, _ := s.Credentials.For("default", "c", "ssh"); string(data) != "secret" {
		t.Errorf("credential %q", data)
	}
	if got, want := exposed(t, s, "c"), []core.Rule{core.Expose(proxy.LocalEdge, "c", "web", 80, true)}; !slices.Equal(got, want) {
		t.Errorf("exposed %+v, want %+v", got, want)
	}
	if !slices.Equal(systemd.calls, []string{"daemon-reload"}) {
		t.Errorf("systemctl %q", systemd.calls)
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{
		"snapshot -r tank/boxes/a@cradle-export-",
		"send tank/boxes/a/root@cradle-export-",
		"receive -u -o mountpoint=" + filepath.Join(s.Run.State, "disks", "c") + " tank/boxes/c\n",
		"receive -u -o volmode=dev tank/boxes/c/root\n",
		"destroy -r tank/boxes/c@cradle-export-",
		"destroy -r tank/boxes/a@cradle-export-",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("zfs not called with %q:\n%s", want, calls)
		}
	}

	if code, _ := importAs(export(""), "name=d"); code != 200 {
		t.Fatal("import without credentials failed")
	}
	if b := s.Run.Image("d"); b == nil || b.MachineID != "0123456789abcdef0123456789abcdef" {
		t.Errorf("kept machine ID: %+v", b)
	}
	if _, ok, _ := s.Credentials.For("default", "d", "ssh"); ok {
		t.Error("credentials came without being asked for")
	}

	var noDataset bytes.Buffer
	a, _ := archive.NewWriter(&noDataset, archive.Manifest{Name: "a", Snapshot: "s"})
	a.File("box.ini", []byte("[Box]\nImage=i\nNetwork=dev\n"))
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
	if err := s.hasBox("e"); err == nil {
		t.Error("a failed import left its box")
	}

	// The box is saved, so its disks must stay.
	systemd.fail = "daemon-reload"
	if code, body := importAs(withCreds, "name=f"); code != 500 || !strings.Contains(body, "saved, but not applied") {
		t.Errorf("import that wasn't applied: %d %s", code, body)
	}
	if err := s.hasBox("f"); err != nil || s.Run.Image("f") == nil {
		t.Errorf("import that wasn't applied: %v", err)
	}
}
