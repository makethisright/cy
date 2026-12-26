package boxes

import (
	"bytes"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/driver"
)

// refresh is how often a file is written again, although it didn't change.
const refresh = time.Minute

// write is what SyncFiles last did with a file.
type write struct {
	data []byte
	at   time.Time
	ok   bool
	err  string
}

func (b *Boxes) AddFiles(fn func(box string) ([]core.File, error)) {
	b.addFiles = append(b.addFiles, fn)
}

// SyncFiles writes each running box's files, and removes those that the box no
// longer gets.
func (b *Boxes) SyncFiles() {
	b.syncMu.Lock()
	defer b.syncMu.Unlock()
	st, err := b.Objects.Load()
	if err != nil {
		slog.Error("box files", "error", err)
		return
	}
	var wg sync.WaitGroup
	for name := range st.Config.Boxes {
		if b.State(name).Phase != api.Running {
			continue
		}
		wg.Go(func() {
			files, err := b.filesOf(name)
			if err != nil {
				slog.Error("box files", "box", name, "error", err)
				return
			}
			for _, f := range files {
				b.syncFile(name, f)
			}
			b.dropFiles(name, files)
		})
	}
	wg.Wait()
}

func (b *Boxes) filesOf(name string) ([]core.File, error) {
	var out []core.File
	for _, fn := range b.addFiles {
		files, err := fn(name)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	return out, nil
}

func (b *Boxes) setWrite(name, path string, w write) (prev write) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.files == nil {
		b.files = map[string]map[string]write{}
	}
	if b.files[name] == nil {
		b.files[name] = map[string]write{}
	}
	prev = b.files[name][path]
	b.files[name][path] = w
	return prev
}

func (b *Boxes) syncFile(name string, f core.File) {
	b.mu.Lock()
	last := b.files[name][f.Path]
	b.mu.Unlock()
	same := last.ok && bytes.Equal(last.data, f.Data)
	if same && time.Since(last.at) < refresh {
		return
	}
	if err := b.reach(name, func(rt driver.Runtime, vm *driver.Machine) error {
		return rt.WriteFile(vm, f.Path, f.Mode, f.DirMode, f.Data)
	}); err != nil {
		// Record the attempted path (ok=false) so a later removal still sends
		// DELETE in case the guest committed the write after our timeout.
		msg := err.Error()
		if prev := b.setWrite(name, f.Path, write{err: msg}); prev.err != msg {
			slog.Warn("box file not written", "box", name, "file", f.Path, "error", err)
		}
		return
	}
	if !same {
		slog.Info("wrote box file", "box", name, "file", f.Path)
	}
	b.setWrite(name, f.Path, write{data: f.Data, at: time.Now(), ok: true})
}

func (b *Boxes) dropFiles(name string, keep []core.File) {
	b.mu.Lock()
	var drop []string
	for path := range b.files[name] {
		if !slices.ContainsFunc(keep, func(f core.File) bool { return f.Path == path }) {
			drop = append(drop, path)
		}
	}
	b.mu.Unlock()
	for _, path := range drop {
		if err := b.reach(name, func(rt driver.Runtime, vm *driver.Machine) error { return rt.RemoveFile(vm, path) }); err != nil {
			slog.Warn("box file not removed", "box", name, "file", path, "error", err)
			continue
		}
		slog.Info("removed box file", "box", name, "file", path)
		b.mu.Lock()
		delete(b.files[name], path)
		b.mu.Unlock()
	}
}
