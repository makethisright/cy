package run

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/conf"
)

// Export is a box's dataset, snapshotted for sending.
type Export struct {
	st    box.Store
	name  string
	Snap  string
	disks []string
}

// ExportBox snapshots box name's dataset (its disks, image record and
// reseed state) for sending. Close destroys the snapshot.
func (r *Runner) ExportBox(name string) (*Export, error) {
	st := r.store(conf.KindBox)
	if _, err := loadImage(imagePath(st, name)); err != nil {
		return nil, fmt.Errorf("%s has no disk yet: %w", name, err)
	}
	// The new disk isn't exported, so an import couldn't tell whether it was swapped in.
	if pending, err := reseedPending(st, name); err != nil {
		return nil, err
	} else if pending {
		return nil, fmt.Errorf("a reseed of %s hasn't finished; start it first", name)
	}
	snap := "cyac-export-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	disks, err := st.Snapshot(name, snap)
	if err != nil {
		return nil, err
	}
	return &Export{st: st, name: name, Snap: snap, disks: disks}, nil
}

// Each calls fn with each stream of the export, in the order ImportBox
// takes them: "box" for the dataset's own files, then "disk/<disk>".
func (e *Export) Each(fn func(stream string, r io.Reader) error) error {
	for _, d := range e.disks {
		name := "box"
		if d != "" {
			name = "disk/" + d
		}
		if err := e.st.Send(e.name, d, e.Snap, func(r io.Reader) error { return fn(name, r) }); err != nil {
			return err
		}
	}
	return nil
}

func (e *Export) Close() error { return e.st.DropSnapshot(e.name, e.Snap) }

// Identity is what an imported box keeps of the box it was exported as.
type Identity struct {
	// From is the box's full name where it was exported.
	From string
	// NewMachineID gives it a machine ID of its own.
	NewMachineID bool
	// NewHostKeys has it make new SSH host keys on its next boot.
	NewHostKeys bool
}

// Import receives an export's streams into box name's dataset, which
// must not exist yet. If anything fails once it was made, Abort destroys
// it.
type Import struct {
	st      box.Store
	name    string
	created bool
}

func (r *Runner) ImportBox(name string) (*Import, error) {
	st := r.store(conf.KindBox)
	if ok, err := st.HasDataset(name); err != nil {
		return nil, err
	} else if ok {
		return nil, fmt.Errorf("%s already has a dataset", name)
	}
	return &Import{st: st, name: name}, nil
}

// Receive takes one of the streams Export.Each gave.
func (i *Import) Receive(stream string, r io.Reader) error {
	switch disk, ok := strings.CutPrefix(stream, "disk/"); {
	case stream == "box" && !i.created:
		i.created = true // even a failed receive may have made some
		return i.st.Receive(i.name, "", r)
	case ok && i.created:
		return i.st.Receive(i.name, disk, r)
	}
	return fmt.Errorf("unexpected stream %s", stream)
}

// Finish drops the snapshot the streams were sent from and makes the
// box name's: its image record takes the name, and as id says, a new
// machine ID and new host keys. Its hostname follows the new name if it
// still had the old one.
func (i *Import) Finish(snap string, id Identity) error {
	if !i.created {
		return fmt.Errorf("the export has no dataset for %s", i.name)
	}
	st, name := i.st, i.name
	if err := st.DropSnapshot(name, snap); err != nil {
		return err
	}
	if err := st.Mount(name); err != nil {
		return err
	}
	// The dataset came from elsewhere: the host later writes and reads
	// its files as root, so none may be a link or anything but a file.
	entries, err := os.ReadDir(st.Files(name))
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return fmt.Errorf("the export's %s isn't a regular file", e.Name())
		}
		if e.Name() == filepath.Base(st.NextRecord(name)) {
			return errors.New("the box was exported during a reseed; start it and export it again")
		}
	}
	if !st.Exists(name, box.Root) {
		return fmt.Errorf("the export has no root disk for %s", name)
	}
	path := imagePath(st, name)
	b, err := loadImage(path)
	if err != nil {
		return err
	}
	b.Name = name
	if id.NewMachineID {
		b.MachineID = box.NewMachineID()
	}
	if err := saveImage(path, b); err != nil {
		return err
	}
	oldHost := conf.NameOf(id.From)
	if oldHost == conf.NameOf(name) {
		oldHost = ""
	}
	if !id.NewHostKeys && oldHost == "" {
		return nil
	}
	return st.Reidentify(name, oldHost, id.NewHostKeys)
}

// Abort destroys what the import made, if anything.
func (i *Import) Abort() error {
	if !i.created {
		return nil
	}
	if ok, err := i.st.HasDataset(i.name); err != nil || !ok {
		return err
	}
	return i.st.DestroyAll(i.name)
}
