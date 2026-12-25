package egress

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/dns"
)

// Limits that keep at least a day of a box's records, whatever it does.
// The set of its other connections has a limit of its own.
const (
	maxFile     = 32 << 20 // then the file replaces the previous one
	lookupRate  = 200      // bytes per second
	lookupBurst = 1 << 20  // bytes
	repeatAfter = time.Hour
	maxSeen     = 4096
)

// Log writes each box's records to a file of its own in Dir, one JSON
// object per line.
type Log struct {
	Dir string

	mu    sync.Mutex
	boxes map[string]*lookups
}

// lookups is what limits the records of one box's lookups.
type lookups struct {
	seen   map[string]time.Time // when an answer was last recorded
	budget float64              // bytes left
	filled time.Time            // when budget was last raised
	missed int                  // lookups not recorded since the last that was
}

func (l *Log) lookup(box string, lk dns.Lookup) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b := l.boxes[box]
	if b == nil {
		if l.boxes == nil {
			l.boxes = map[string]*lookups{}
		}
		b = &lookups{budget: lookupBurst, filled: now}
		l.boxes[box] = b
	}
	key := fmt.Sprint(lk.Type, " ", lk.Name, " ", lk.Addresses)
	if at, ok := b.seen[key]; ok && now.Sub(at) < repeatAfter {
		return nil
	}
	line, err := json.Marshal(struct {
		Time      time.Time    `json:"time"`
		Name      string       `json:"name"`
		Type      string       `json:"type"`
		Addresses []netip.Addr `json:"addresses"`
		Missed    int          `json:"missed,omitempty"`
	}{now.UTC().Truncate(time.Second), lk.Name, lk.Type, lk.Addresses, b.missed})
	if err != nil {
		return err
	}
	b.budget = min(lookupBurst, b.budget+now.Sub(b.filled).Seconds()*lookupRate)
	b.filled = now
	size := float64(len(line) + 1)
	if b.budget < size {
		b.missed++
		return nil
	}
	b.budget -= size
	if err := l.write(box, line); err != nil {
		b.missed++
		return err
	}
	b.missed = 0
	if b.seen == nil || len(b.seen) >= maxSeen {
		b.seen = map[string]time.Time{}
	}
	b.seen[key] = now
	return nil
}

func (l *Log) unresolved(box string, d Destination, first time.Time) error {
	line, err := json.Marshal(struct {
		Time time.Time `json:"time"`
		Destination
	}{first.UTC().Truncate(time.Second), d})
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.write(box, line)
}

// write appends line to box's file.
func (l *Log) write(box string, line []byte) error {
	path := filepath.Join(l.Dir, box+".jsonl")
	info, err := os.Stat(path)
	if err == nil && info.Size()+int64(len(line)+1) > maxFile {
		err = os.Rename(path, path+".1")
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return errors.Join(err, f.Close())
}
