package archive

import (
	"bytes"
	"io"
	"testing"
)

// Files and streams come back as they went in: a stream longer than a
// chunk in one piece, an empty one, and one right after another.
func TestRoundTrip(t *testing.T) {
	old := chunkSize
	chunkSize = 1024
	t.Cleanup(func() { chunkSize = old })
	long := bytes.Repeat([]byte("0123456789abcdef"), chunkSize/16*2+1)
	var buf bytes.Buffer
	w, err := NewWriter(&buf, Manifest{Name: "a.t", Snapshot: "cyac-export-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		w.File("box.cybox", []byte("[Box]\n")),
		w.Stream("long", bytes.NewReader(long)),
		w.Stream("empty", bytes.NewReader(nil)),
		w.Stream("short", bytes.NewReader([]byte("hi"))),
		w.Close(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	r, err := NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if r.Manifest.Name != "a.t" || r.Manifest.Snapshot != "cyac-export-1" {
		t.Errorf("manifest %+v", r.Manifest)
	}
	want := []struct {
		name string
		data []byte
	}{{"box.cybox", []byte("[Box]\n")}, {"long", long}, {"empty", nil}, {"short", []byte("hi")}}
	for _, w := range want {
		name, body, err := r.Next()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(body)
		if name != w.name || err != nil || !bytes.Equal(data, w.data) {
			t.Errorf("got %s (%d bytes, %v), want %s (%d bytes)", name, len(data), err, w.name, len(w.data))
		}
	}
	if name, _, err := r.Next(); err != io.EOF {
		t.Errorf("after the end: %s, %v", name, err)
	}
}

// Something that isn't an export, or names a bad box, is refused.
func TestNotAnExport(t *testing.T) {
	var buf bytes.Buffer
	w, _ := NewWriter(&buf, Manifest{Name: "../x", Snapshot: "s"})
	w.Close()
	for name, in := range map[string]io.Reader{"empty": bytes.NewReader(nil), "bad name": &buf} {
		if _, err := NewReader(in); err == nil {
			t.Errorf("%s: read as an export", name)
		}
	}
}

// A file that came as a stream, and is too long for one, is refused
// rather than cut short.
func TestReadFileTooLong(t *testing.T) {
	var buf bytes.Buffer
	w, _ := NewWriter(&buf, Manifest{Name: "a", Snapshot: "s"})
	w.Stream("box.cybox", bytes.NewReader(make([]byte, maxFile+1)))
	w.Close()
	r, err := NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	_, body, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(body); err == nil {
		t.Error("read a file longer than MaxFile")
	}
}
