package box

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"syscall"

	"github.com/makethisright/cradle/internal/sh"
)

// Snapshot snapshots name's dataset and its disks as snap, all at one
// instant, returning the disks to send ("" for the dataset's own files first).
func (s Store) Snapshot(name, snap string) ([]string, error) {
	if err := sh.Run("zfs", "snapshot", "-r", s.dataset(name)+"@"+snap); err != nil {
		return nil, err
	}
	disks := []string{""}
	for _, d := range []string{Root, Data, Prev} {
		ok, err := exists(s.volume(name, d) + "@" + snap)
		if err == nil && !ok && d == Root {
			err = fmt.Errorf("%s has no root disk right now; try again", name)
		}
		if err != nil {
			return nil, errors.Join(err, s.DropSnapshot(name, snap))
		}
		if ok {
			disks = append(disks, d)
		}
	}
	return disks, nil
}

// DropSnapshot destroys what Snapshot or Receive left of snap.
func (s Store) DropSnapshot(name, snap string) error {
	return sh.Run("zfs", "destroy", "-r", s.dataset(name)+"@"+snap)
}

// Send streams a full `zfs send` of disk of name at snap (or the dataset
// itself for "") to fn and waits for zfs send to finish.
func (s Store) Send(name, disk, snap string, fn func(io.Reader) error) error {
	at := s.of(name, disk) + "@" + snap
	cmd := exec.Command("zfs", "send", at)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	fnErr := fn(out)
	out.Close()
	waitErr := cmd.Wait()
	if waitErr != nil {
		waitErr = fmt.Errorf("zfs send %s: %v: %s", at, waitErr, strings.TrimSpace(stderr.String()))
	}
	return errors.Join(fnErr, waitErr)
}

func (s Store) of(name, disk string) string {
	if disk == "" {
		return s.dataset(name)
	}
	return s.volume(name, disk)
}

// Receive creates disk of name (or its unmounted dataset for "") from a
// Send stream. Streams may come from untrusted exports, so it verifies the
// received object is strictly a single filesystem or volume as requested.
func (s Store) Receive(name, disk string, r io.Reader) error {
	ds := s.of(name, disk)
	args := []string{"receive", "-u", "-o", "volmode=dev", ds}
	want := "volume"
	switch disk {
	case "":
		if err := sh.Run("zfs", "create", "-p", path.Dir(ds)); err != nil {
			return err
		}
		args = []string{"receive", "-u", "-o", "mountpoint=" + s.Files(name), ds}
		want = "filesystem"
	case Root, Data, Prev:
	default:
		return fmt.Errorf("no disk %q", disk)
	}
	cmd := exec.Command("zfs", args...)
	cmd.Stdin = r
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("zfs receive %s: %v: %s", ds, err, strings.TrimSpace(string(out)))
	}
	got, err := sh.Output("zfs", "list", "-H", "-o", "name,type", "-r", "-t", "filesystem,volume", ds)
	if err != nil {
		return err
	}
	if got != ds+"\t"+want {
		return fmt.Errorf("the stream for %s made %q, not one %s", ds, got, want)
	}
	if disk == "" {
		return nil
	}
	return waitDevice(ds)
}

// HasDataset reports whether name has a dataset.
func (s Store) HasDataset(name string) (bool, error) { return exists(s.dataset(name)) }

// DestroyAll destroys name's dataset, with its disks and files.
func (s Store) DestroyAll(name string) error {
	return sh.Run("zfs", "destroy", "-r", s.dataset(name))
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

// Reidentify removes SSH host keys (when newKeys) and /etc/hostname +
// /etc/hosts (when hostname still equals oldHost) on the workload's root disk.
func (s Store) Reidentify(name, oldHost string, newKeys bool) error {
	return s.mounted(name, func(dirs []string) error {
		root, err := os.OpenRoot(dirs[0])
		if err != nil {
			return err
		}
		defer root.Close()
		var drop []string
		if newKeys {
			if drop, err = hostKeys(root); err != nil {
				return err
			}
		}
		if oldHost != "" && hostnameMatches(root, oldHost) {
			drop = append(drop, "etc/hostname", "etc/hosts")
		}
		for _, name := range drop {
			if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}, mount{s.DiskPath(name), "rw"})
}

const maxHostnameFile = 4096

// hostnameMatches checks whether root's etc/hostname is a regular file whose
// trimmed content equals oldHost. Lstat rejects symlinks (os.Root follows
// in-root symlinks even with O_NOFOLLOW); O_NOFOLLOW|O_NONBLOCK, SameFile,
// and a size cap guard against TOCTOU races, FIFOs, and oversized files.
func hostnameMatches(root *os.Root, oldHost string) bool {
	lfi, err := root.Lstat("etc/hostname")
	if err != nil || !lfi.Mode().IsRegular() || lfi.Size() > maxHostnameFile {
		return false
	}
	f, err := root.OpenFile("etc/hostname", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) || fi.Size() > maxHostnameFile {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxHostnameFile+1))
	if err != nil || len(data) > maxHostnameFile {
		return false
	}
	return strings.TrimSpace(string(data)) == oldHost
}
