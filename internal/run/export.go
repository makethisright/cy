package run

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/makethisright/cy/internal/box"
	"github.com/makethisright/cy/internal/conf"
)

// SendBox returns box name's dataset (its disks, image record and reseed
// state) as a stream for ImportBox, sent from a snapshot it names snap.
// Closing it destroys the snapshot.
func (r *Runner) SendBox(name string) (stream io.ReadCloser, snap string, err error) {
	st := r.store(conf.KindBox)
	if _, err := loadImage(imagePath(st, name)); err != nil {
		return nil, "", fmt.Errorf("%s has no disk yet: %w", name, err)
	}
	snap = "cyac-export-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	stream, err = st.Send(name, snap)
	return stream, snap, err
}

// Identity is what an imported box keeps of the box it was exported as.
type Identity struct {
	// From is the box's full name where it was exported.
	From string
	// NewMachineID gives it a machine ID of its own.
	NewMachineID bool
	// NewHostKeys has it make new SSH host keys on its next boot.
	NewHostKeys bool
}

// ImportBox makes box name's dataset from a SendBox stream, sent from
// snap, and makes it name's: its image record takes the name, and as id
// says, a new machine ID and new host keys. Its hostname follows the new
// name if it still had the old one. A failed import leaves no dataset.
func (r *Runner) ImportBox(name, snap string, stream io.Reader, id Identity) error {
	st := r.store(conf.KindBox)
	if err := st.Receive(name, snap, stream); err != nil {
		return err
	}
	if err := r.adopt(st, name, id); err != nil {
		if derr := st.DestroyAll(name); derr != nil {
			return fmt.Errorf("%w; and the received dataset is left: %w", err, derr)
		}
		return err
	}
	return nil
}

func (r *Runner) adopt(st box.Store, name string, id Identity) error {
	if err := st.Open(name); err != nil {
		return err
	}
	b, err := loadImage(imagePath(st, name))
	if err != nil {
		return err
	}
	b.Name = name
	if id.NewMachineID {
		b.MachineID = box.NewMachineID()
	}
	if err := saveImage(imagePath(st, name), b); err != nil {
		return err
	}
	if !id.NewHostKeys && conf.NameOf(id.From) == conf.NameOf(name) {
		return nil
	}
	return st.Reidentify(name, conf.NameOf(id.From), id.NewHostKeys)
}

// DestroyBox destroys box name's dataset, for an import that failed after
// ImportBox.
func (r *Runner) DestroyBox(name string) error { return r.store(conf.KindBox).DestroyAll(name) }
