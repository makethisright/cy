// Package archive writes and reads a box's export file: a tar whose
// first entry is manifest.json (Manifest), then small files, then
// streams. A stream, such as a zfs send of the box's dataset, is of
// unknown length, so it goes in as chunks <name>/00000000, <name>/00000001, ... of at
// most ChunkSize bytes; `cat <name>/*` puts it back together.
package archive

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"time"

	"github.com/makethisright/cy/internal/conf"
)

// Format names this layout, in Manifest.Format.
const Format = "cyac-box/1"

var validSnapshot = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// ChunkSize is the most a stream chunk holds; Writer keeps one in memory.
const ChunkSize = 4 << 20

// MaxFile is the most a file that isn't a stream may hold.
const MaxFile = 1 << 20

// Manifest says what the file holds.
type Manifest struct {
	Format string `json:"format"`
	// Name is the box's full name where it was exported.
	Name string `json:"name"`
	// Snapshot is the ZFS snapshot the box's dataset was sent from.
	Snapshot string `json:"snapshot"`
}

// Writer writes an export file.
type Writer struct {
	tw  *tar.Writer
	now time.Time
}

// NewWriter starts an export file on w with the manifest m, whose Format
// it fills in.
func NewWriter(w io.Writer, m Manifest) (*Writer, error) {
	a := &Writer{tw: tar.NewWriter(w), now: time.Now()}
	m.Format = Format
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return a, a.File("manifest.json", data)
}

// File adds the file name holding data.
func (a *Writer) File(name string, data []byte) error {
	if len(data) > MaxFile {
		return fmt.Errorf("%s is %d bytes, more than %d", name, len(data), MaxFile)
	}
	return a.entry(name, data)
}

// Stream adds what r reads until EOF as the stream name.
func (a *Writer) Stream(name string, r io.Reader) error {
	buf := make([]byte, ChunkSize)
	for i := 0; ; i++ {
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		// An empty stream still gets its first chunk, so it is there.
		if n > 0 || i == 0 {
			if err := a.entry(chunk(name, i), buf[:n]); err != nil {
				return err
			}
		}
		if n < len(buf) {
			return nil
		}
	}
}

func (a *Writer) entry(name string, data []byte) error {
	h := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: a.now, Format: tar.FormatPAX}
	if err := a.tw.WriteHeader(h); err != nil {
		return err
	}
	_, err := a.tw.Write(data)
	return err
}

// Close ends the file.
func (a *Writer) Close() error { return a.tw.Close() }

func chunk(name string, i int) string { return fmt.Sprintf("%s/%08d", name, i) }

// Reader reads an export file.
type Reader struct {
	Manifest Manifest
	tr       *tar.Reader
	next     *tar.Header // read ahead by a stream that ended
}

// NewReader starts reading an export file from r, and checks its manifest.
func NewReader(r io.Reader) (*Reader, error) {
	a := &Reader{tr: tar.NewReader(r)}
	name, body, err := a.Next()
	if err != nil {
		return nil, fmt.Errorf("not a box export: %w", err)
	}
	if name != "manifest.json" {
		return nil, fmt.Errorf("not a box export: starts with %s", name)
	}
	data, err := ReadFile(body)
	if err == nil {
		err = json.Unmarshal(data, &a.Manifest)
	}
	if err != nil {
		return nil, fmt.Errorf("manifest.json: %w", err)
	}
	if a.Manifest.Format != Format {
		return nil, fmt.Errorf("export format %q, not %q", a.Manifest.Format, Format)
	}
	if !conf.ValidFullName(a.Manifest.Name) || !validSnapshot.MatchString(a.Manifest.Snapshot) {
		return nil, fmt.Errorf("manifest.json names box %q, snapshot %q", a.Manifest.Name, a.Manifest.Snapshot)
	}
	return a, nil
}

// Next returns the next file or stream and what it holds, which is only
// good until the following Next. It returns io.EOF at the end of the
// file, and io.ErrUnexpectedEOF if the file was cut short.
func (a *Reader) Next() (name string, body io.Reader, err error) {
	h, err := a.header()
	if err != nil {
		return "", nil, err
	}
	dir, base := path.Split(h.Name)
	if base != fmt.Sprintf("%08d", 0) {
		if h.Size > MaxFile {
			return "", nil, fmt.Errorf("%s is %d bytes, more than %d", h.Name, h.Size, MaxFile)
		}
		return h.Name, a.tr, nil
	}
	name = path.Clean(dir)
	return name, &stream{a: a, name: name}, nil
}

func (a *Reader) header() (*tar.Header, error) {
	if h := a.next; h != nil {
		a.next = nil
		return h, nil
	}
	h, err := a.tr.Next()
	if err != nil {
		return nil, err
	}
	if h.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%s isn't a regular file", h.Name)
	}
	return h, nil
}

// stream reads the chunks of one stream in a row.
type stream struct {
	a    *Reader
	name string
	i    int
	done bool
}

func (s *stream) Read(p []byte) (int, error) {
	for !s.done {
		n, err := s.a.tr.Read(p)
		if err == io.EOF && n > 0 {
			return n, nil // the chunk ended; the stream may not have
		}
		if n > 0 || err != io.EOF {
			return n, err
		}
		h, err := s.a.header()
		if err == io.EOF {
			s.done = true
			break
		}
		if err != nil {
			return 0, err
		}
		dir, base := path.Split(h.Name)
		if path.Clean(dir) != s.name {
			s.a.next, s.done = h, true
			break
		}
		if i, err := strconv.Atoi(base); err != nil || i != s.i+1 {
			return 0, fmt.Errorf("%s follows chunk %d of %s", h.Name, s.i, s.name)
		}
		s.i++
	}
	return 0, io.EOF
}

// ReadFile reads a whole file that Next returned.
func ReadFile(body io.Reader) ([]byte, error) {
	var b bytes.Buffer
	if _, err := io.Copy(&b, io.LimitReader(body, MaxFile+1)); err != nil {
		return nil, err
	}
	if b.Len() > MaxFile {
		return nil, fmt.Errorf("more than %d bytes", MaxFile)
	}
	return b.Bytes(), nil
}
