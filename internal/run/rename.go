package run

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
)

// RenameBox moves what the stopped box from keeps on the host to the
// name to: its zvols, what seeding learned from its image, its console
// log and its address lease. Each step skips what from no longer has, so
// a rename that failed partway can run again.
func (r *Runner) RenameBox(from, to string) error {
	st := r.store(conf.KindBox)
	if err := st.Rename(from, to); err != nil {
		return err
	}
	// The saved image names the box, and maybe its previous disk: it is
	// rewritten in place, then moves like the rest.
	if b, err := loadImage(imagePath(st, from)); err == nil {
		if err := absent(imagePath(st, to)); err != nil {
			return err
		}
		b.Name = to
		if b.FillFrom != "" {
			b.FillFrom = to + ".prev"
		}
		if err := saveImage(imagePath(st, from), b); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, path := range []func(string) string{
		func(n string) string { return imagePath(st, n) },
		func(n string) string { return prevPath(st, n) },
		func(n string) string { return reseedPath(st, n) },
		st.ConsoleLog,
	} {
		if err := Move(path(from), path(to)); err != nil {
			return err
		}
	}
	return lease.Rename(r.Leases, conf.KindBox, from, to)
}

// Move renames from to to, for renames that may run again after failing
// partway: it does nothing if from is gone, and fails if to exists.
func Move(from, to string) error {
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := absent(to); err != nil {
		return err
	}
	return os.Rename(from, to)
}

// absent fails if path exists.
func absent(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
