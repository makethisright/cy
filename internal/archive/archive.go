// Package archive writes and reads a box's export file: a tar whose
// first entry is manifest.json (Manifest), then small files, then
// streams. A stream, such as a zfs send of the box's dataset, is of
// unknown length, so it goes in as chunks <name>/00000000, <name>/00000001, ... of at
// most chunkSize bytes; `cat <name>/*` puts it back together.
package archive

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/conf"
)

const (
	format  = "cradle-box/1"
	maxFile = 1 << 20
)

var (
	validSnapshot = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	chunkSize     = 4 << 20
)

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
	buf []byte
}

// NewWriter starts an export file on w with the manifest m, whose Format
// it fills in.
func NewWriter(w io.Writer, m Manifest) (*Writer, error) {
	a := &Writer{tw: tar.NewWriter(w), now: time.Now()}
	m.Format = format
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return a, a.File("manifest.json", data)
}

// File adds the file name holding data.
func (a *Writer) File(name string, data []byte) error {
	if len(data) > maxFile {
		return fmt.Errorf("%s is %d bytes, more than %d", name, len(data), maxFile)
	}
	return a.entry(name, data)
}

// Stream adds what r reads until EOF as the stream name.
func (a *Writer) Stream(name string, r io.Reader) error {
	if len(a.buf) != chunkSize {
		a.buf = make([]byte, chunkSize)
	}
	for i := 0; ; i++ {
		n, err := io.ReadFull(r, a.buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		// An empty stream still gets its first chunk, so it is there.
		if n > 0 || i == 0 {
			if err := a.entry(fmt.Sprintf("%s/%08d", name, i), a.buf[:n]); err != nil {
				return err
			}
		}
		if n < len(a.buf) {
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
	if a.Manifest.Format != format {
		return nil, fmt.Errorf("export format %q, not %q", a.Manifest.Format, format)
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
	if name, ok := strings.CutSuffix(h.Name, "/00000000"); ok {
		return name, &stream{a: a, name: name}, nil
	}
	if h.Size > maxFile {
		return "", nil, fmt.Errorf("%s is %d bytes, more than %d", h.Name, h.Size, maxFile)
	}
	return h.Name, a.tr, nil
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
		rest, ok := strings.CutPrefix(h.Name, s.name+"/")
		if !ok || strings.Contains(rest, "/") {
			s.a.next, s.done = h, true
			break
		}
		if rest != fmt.Sprintf("%08d", s.i+1) {
			return 0, fmt.Errorf("%s follows chunk %d of %s", h.Name, s.i, s.name)
		}
		s.i++
	}
	return 0, io.EOF
}

// ReadFile reads a whole file that Next returned.
func ReadFile(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFile {
		return nil, fmt.Errorf("more than %d bytes", maxFile)
	}
	return data, nil
}
