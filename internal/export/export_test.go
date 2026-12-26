package export

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/archive"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/core/boxes"
	"github.com/makethisright/cradle/internal/core/objects"
	"github.com/makethisright/cradle/internal/credential"
	"github.com/makethisright/cradle/internal/run"
	"github.com/makethisright/cradle/internal/state"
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

// daemon has the network dev, its boxes a and b, and the plugins for exports and
// credentials.
type daemon struct {
	t         *testing.T
	api       *http.ServeMux
	objects   *objects.Objects
	run       *run.Runner
	creds     credential.Store
	systemctl []string // the calls
	broken    bool     // systemctl fails
}

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	dir := t.TempDir()
	st, err := state.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d := &daemon{
		t: t, api: http.NewServeMux(), creds: credential.Store{Dir: filepath.Join(dir, "credentials")},
		run: &run.Runner{State: filepath.Join(dir, "state"), Dir: filepath.Join(dir, "run"), Dataset: "tank"},
	}
	d.objects = &objects.Objects{
		State: st, Run: d.run, Units: filepath.Join(dir, "units"), Zones: filepath.Join(dir, "zones"), Cradle: "/bin/cradle",
		Systemctl: func(args ...string) error {
			d.systemctl = append(d.systemctl, strings.Join(args, " "))
			if d.broken {
				return errors.New("boom")
			}
			return nil
		},
	}
	bx := &boxes.Boxes{Objects: d.objects, Run: d.run}
	creds := credential.New(d.creds, d.objects, bx)
	New(d.objects, bx, []Part{creds}, "home").Routes(d.api, nil)
	box := []conf.Setting{{Key: "Image", Value: "i"}, {Key: "Network", Value: "dev"}}
	if _, err := d.objects.Apply(core.Change{Put: []conf.Object{
		{Kind: conf.KindNetwork, Name: "dev"}, {Kind: conf.KindBox, Name: "a", Settings: box}, {Kind: conf.KindBox, Name: "b", Settings: box},
	}}); err != nil {
		t.Fatal(err)
	}
	return d
}

// has reports whether there is a box name.
func (d *daemon) has(name string) bool {
	d.t.Helper()
	st, err := d.objects.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	_, err = st.Box(name)
	return err == nil
}

func (d *daemon) export(query string) []byte {
	d.t.Helper()
	w := httptest.NewRecorder()
	d.api.ServeHTTP(w, httptest.NewRequest("GET", "/v1/boxes/a/export"+query, nil))
	if w.Code != 200 {
		d.t.Fatalf("export: %d %s", w.Code, w.Body)
	}
	return w.Body.Bytes()
}

func (d *daemon) importAs(file []byte, query string) (int, string) {
	w := httptest.NewRecorder()
	d.api.ServeHTTP(w, httptest.NewRequest("POST", "/v1/boxes/import?"+query, bytes.NewReader(file)))
	return w.Code, w.Body.String()
}

// A box exports with its settings, its exposed ports and, if asked, its
// credentials, and imports under another name, with or without a new machine ID.
// Names in use, missing tenants and exports without a dataset are refused.
func TestExportImport(t *testing.T) {
	d := newDaemon(t)
	disk := filepath.Join(d.run.State, "disks", "a")
	if err := os.MkdirAll(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(disk, "image.json")
	if err := os.WriteFile(record, []byte(`{"name":"a","image":"i","machine_id":"0123456789abcdef0123456789abcdef"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	log := fakeHost(t, record)
	if _, err := d.objects.Apply(core.Change{AddRules: []core.Rule{core.Expose("public", "a", "web", 80, true)}}); err != nil {
		t.Fatal(err)
	}
	d.creds.Set(credential.Scope{Tenant: "default", Box: "a"}, "ssh", []byte("secret"))
	d.creds.Set(credential.Scope{Tenant: "default", Box: "removed"}, "ssh", []byte("old"))

	withCreds := d.export("?credentials=yes")
	d.systemctl = nil
	if code, body := d.importAs(withCreds, "name=c&machine_id=new"); code != 200 {
		t.Fatalf("import: %d %s", code, body)
	}
	if b := d.run.Image("c"); b == nil || b.Name != "c" || b.MachineID == "" || b.MachineID == "0123456789abcdef0123456789abcdef" {
		t.Errorf("image record %+v", b)
	}
	if !d.has("c") {
		t.Error("the box isn't saved")
	}
	if data, _, _ := d.creds.For("default", "c", "ssh"); string(data) != "secret" {
		t.Errorf("credential %q", data)
	}
	st, err := d.objects.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := st.Exposed("c"), []core.Rule{core.Expose("public", "c", "web", 80, true)}; !slices.Equal(got, want) {
		t.Errorf("exposed %+v, want %+v", got, want)
	}
	if !slices.Equal(d.systemctl, []string{"daemon-reload"}) {
		t.Errorf("systemctl %q", d.systemctl)
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{
		"snapshot -r tank/boxes/a@cradle-export-",
		"send tank/boxes/a/root@cradle-export-",
		"receive -u -o mountpoint=" + filepath.Join(d.run.State, "disks", "c") + " tank/boxes/c\n",
		"receive -u -o volmode=dev tank/boxes/c/root\n",
		"destroy -r tank/boxes/c@cradle-export-",
		"destroy -r tank/boxes/a@cradle-export-",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("zfs not called with %q:\n%s", want, calls)
		}
	}

	if code, _ := d.importAs(d.export(""), "name=d"); code != 200 {
		t.Fatal("import without credentials failed")
	}
	if b := d.run.Image("d"); b == nil || b.MachineID != "0123456789abcdef0123456789abcdef" {
		t.Errorf("kept machine ID: %+v", b)
	}
	if _, ok, _ := d.creds.For("default", "d", "ssh"); ok {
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
		"name=removed":    withCreds,                    // would get old credentials
		"name=e":          noDataset.Bytes(),            // nothing to make it of
		"name=e&x=broken": withCreds[:len(withCreds)/2], // cut short
	} {
		if code, _ := d.importAs(file, query); code == 200 {
			t.Errorf("imported with %q", query)
		}
	}
	if d.has("e") {
		t.Error("a failed import left its box")
	}

	// The box is saved, so its disks must stay.
	d.broken = true
	if code, body := d.importAs(withCreds, "name=f"); code != 500 || !strings.Contains(body, "saved, but not applied") {
		t.Errorf("import that wasn't applied: %d %s", code, body)
	}
	if data, _, _ := d.creds.For("default", "f", "ssh"); !d.has("f") || d.run.Image("f") == nil || string(data) != "secret" {
		t.Errorf("import that wasn't applied left credential %q", data)
	}
}
