package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/sh"
)

// A workload's disks are sparse zvols with volmode=dev, under a dataset
// of its own (see Store): the host never scans what the workload writes
// to them for partitions. Its root disk is a clone of its image's
// snapshot (see Images).

func (s Store) dataset(name string) string      { return s.Dataset + "/" + name }
func (s Store) volume(name, disk string) string { return s.dataset(name) + "/" + disk }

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

// makeVolume creates parent datasets, runs `zfs <args...>`, and waits
// for udev to link vol's device. Only -p on parents: `zfs create -p`
// succeeds on an existing target, which would overwrite an existing disk.
func makeVolume(vol string, args ...string) error {
	if err := sh.Run("zfs", "create", "-p", path.Dir(vol)); err != nil {
		return err
	}
	if err := sh.Run("zfs", args...); err != nil {
		return err
	}
	return waitDevice(vol)
}

// formatExt4 creates a sparse zvol of size bytes and formats it with
// mkfs.ext4, destroying the zvol if mkfs fails or ctx ends.
func formatExt4(ctx context.Context, vol string, size int64, mkfsArgs ...string) error {
	if err := makeVolume(vol, "create", "-s", "-V", strconv.FormatInt(size, 10), "-o", "volmode=dev", vol); err != nil {
		return err
	}
	if err := sh.RunContext(ctx, "mkfs.ext4", append(mkfsArgs, device(vol))...); err != nil {
		return errors.Join(err, discard(vol))
	}
	return nil
}

// discard destroys vol, a zvol that was just written. udev opens it for a
// moment to probe it, and it is busy meanwhile.
func discard(vol string) error {
	var err error
	for range 50 {
		err = sh.Run("zfs", "destroy", vol)
		if err == nil || !strings.Contains(err.Error(), "busy") {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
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

// HasDataset reports whether name has a dataset.
func (s Store) HasDataset(name string) (bool, error) { return exists(s.dataset(name)) }

// DestroyAll destroys name's dataset, with its disks and files.
func (s Store) DestroyAll(name string) error {
	if err := sh.Run("zfs", "destroy", "-r", s.dataset(name)); err != nil {
		return err
	}
	os.Remove(s.Files(name)) // the mount point, which zfs can leave behind
	return nil
}

// exists reports whether ds exists, failing when zfs can't say.
func exists(ds string) (bool, error) {
	err := sh.Run("zfs", "list", "-H", "-o", "name", ds)
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "dataset does not exist") {
		return false, nil
	}
	return false, err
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
// would cut off the end of its filesystem. The VM grows the filesystem.
func (s Store) Grow(name string, size int64) error {
	_, err := grow(s.volume(name, Root), size, s.op)
	return err
}

// grow raises vol to size bytes, telling op first if it has to, and
// returns vol's resulting size.
func grow(vol string, size int64, op func(string)) (int64, error) {
	cur, err := volsize(vol)
	if err != nil || size <= cur {
		return cur, err
	}
	op(api.OpResizing)
	return size, sh.Run("zfs", "set", "volsize="+strconv.FormatInt(size, 10), vol)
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
	out, err := sh.Output("zfs", "get", "-Hp", "-o", "value", "volsize", vol)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(out, 10, 64)
}
