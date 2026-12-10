package box

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/sh"
)

// A workload's disks are sparse zvols with volmode=dev, under a dataset
// of its own (see Store): the host never scans what the workload writes
// to them for partitions. Its root disk is either a clone of its image's
// snapshot (see Images) or, if the workload asked for a smaller disk than
// the image's, a zvol of its own.

func (s Store) dataset(name string) string      { return s.Dataset + "/" + name }
func (s Store) volume(name, disk string) string { return s.dataset(name) + "/" + disk }

// Open readies name's dataset, making it if it has none, and mounting it
// at Files(name) if it isn't. An old layout's disks and files move into
// it first (see migrate).
func (s Store) Open(name string) error {
	if err := s.migrate(name); err != nil {
		return fmt.Errorf("moving %s to the dataset layout: %w", name, err)
	}
	return s.Mount(name)
}

// Mount mounts name's dataset at Files(name) if it isn't, making it if
// it has none.
func (s Store) Mount(name string) error {
	ds := s.dataset(name)
	out, err := exec.Command("zfs", "get", "-H", "-o", "value", "mounted", ds).CombinedOutput()
	switch {
	case err == nil && strings.TrimSpace(string(out)) == "yes":
		return nil
	case err == nil:
		return sh.Run("zfs", "mount", ds)
	case !strings.Contains(string(out), "dataset does not exist"):
		return fmt.Errorf("zfs get mounted %s: %v: %s", ds, err, strings.TrimSpace(string(out)))
	}
	if err := sh.Run("zfs", "create", "-p", path.Dir(ds)); err != nil {
		return err
	}
	return sh.Run("zfs", "create", "-o", "mountpoint="+s.Files(name), ds)
}

// createVolume makes the sparse zvol vol, and its parent datasets if need
// be, and waits for udev to link its device. It fails if vol already
// exists: only -p on the parents, since `zfs create -p` succeeds on an
// existing target, and a seed would then mkfs over a disk it didn't make.
func createVolume(vol string, size int64) error {
	if err := sh.Run("zfs", "create", "-p", path.Dir(vol)); err != nil {
		return err
	}
	if err := sh.Run("zfs", "create", "-s", "-V", strconv.FormatInt(size, 10),
		"-o", "volmode=dev", vol); err != nil {
		return err
	}
	return waitDevice(vol)
}

// cloneVolume makes vol a clone of the snapshot snap, as createVolume
// makes a new one. vol starts with snap's size and contents.
func cloneVolume(snap, vol string) error {
	if err := sh.Run("zfs", "create", "-p", path.Dir(vol)); err != nil {
		return err
	}
	if err := sh.Run("zfs", "clone", "-o", "volmode=dev", snap, vol); err != nil {
		return err
	}
	return waitDevice(vol)
}

// DevDir is where udev links zvols by name.
var DevDir = "/dev/zvol"

func device(vol string) string { return DevDir + "/" + vol }

func waitDevice(vol string) error {
	for range 100 {
		if _, err := os.Stat(device(vol)); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("%s did not appear", device(vol))
}

// Exists reports whether name has the zvol disk.
func (s Store) Exists(name, disk string) bool {
	_, err := volsize(s.volume(name, disk))
	return err == nil
}

// Destroy removes name's zvol disk, if it has one.
func (s Store) Destroy(name, disk string) error {
	if !s.Exists(name, disk) {
		return nil
	}
	return sh.Run("zfs", "destroy", s.volume(name, disk))
}

// Grow raises name's root disk to size bytes. It never shrinks one, which
// would cut off the end of its filesystem. The filesystem grows
// separately: a VM grows its own, and runc grows a container's on start.
func (s Store) Grow(name string, size int64) error { return grow(s.volume(name, Root), size, s.op) }

// grow raises vol to size bytes, telling op first if it has to.
func grow(vol string, size int64, op func(string)) error {
	cur, err := volsize(vol)
	if err != nil || size <= cur {
		return err
	}
	op(api.OpResizing)
	return sh.Run("zfs", "set", "volsize="+strconv.FormatInt(size, 10), vol)
}

// rename renames the zvol from to to, and waits for udev to move its
// device link.
func rename(from, to string) error {
	if err := sh.Run("zfs", "rename", from, to); err != nil {
		return err
	}
	return waitDevice(to)
}

func volsize(vol string) (int64, error) {
	out, err := exec.Command("zfs", "get", "-Hp", "-o", "value", "volsize", vol).Output()
	if err != nil {
		return 0, fmt.Errorf("zfs get volsize %s: %w", vol, err)
	}
	return strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
}
