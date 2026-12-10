package box

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/makethisright/cy/internal/sh"
)

// Snapshot snapshots name's dataset and its disks as snap, all at one
// instant: a running workload's disks as if its power was cut then. It
// returns the disks there are to send (see Send), the dataset's own files
// as "" first.
func (s Store) Snapshot(name, snap string) ([]string, error) {
	if err := sh.Run("zfs", "snapshot", "-r", s.dataset(name)+"@"+snap); err != nil {
		return nil, err
	}
	disks := []string{""}
	for _, d := range []string{Root, Data, Prev} {
		ok, err := exists(s.volume(name, d) + "@" + snap)
		if err == nil && !ok && d == Root {
			// A reseed is between its renames.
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

// Send returns a zfs send of disk of name as at snap, or of the dataset's
// own files for "": a full stream, even of a disk cloned from an image,
// so a host without that image can receive it. Closing it waits for zfs
// send.
func (s Store) Send(name, disk, snap string) (io.ReadCloser, error) {
	at := s.of(name, disk) + "@" + snap
	cmd := exec.Command("zfs", "send", at)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		return nil, err
	}
	return &send{ReadCloser: out, cmd: cmd, stderr: &stderr, at: at}, nil
}

type send struct {
	io.ReadCloser
	cmd    *exec.Cmd
	stderr *strings.Builder
	at     string
}

func (s *send) Close() error {
	s.ReadCloser.Close()
	if err := s.cmd.Wait(); err != nil {
		return fmt.Errorf("zfs send %s: %v: %s", s.at, err, strings.TrimSpace(s.stderr.String()))
	}
	return nil
}

// of is name's dataset, or its zvol disk.
func (s Store) of(name, disk string) string {
	if disk == "" {
		return s.dataset(name)
	}
	return s.volume(name, disk)
}

// Receive makes disk of name, or its dataset for "", from a stream Send
// made, of this or another workload, on this host or another. The
// dataset comes first, and must not exist yet; it is left unmounted, for
// Mount to mount. The stream may come from anywhere, so what it made
// must be what was asked for: a filesystem with nothing in it, or a zvol.
func (s Store) Receive(name, disk string, r io.Reader) error {
	args := []string{"receive", "-u", "-o", "volmode=dev", s.volume(name, disk)}
	want := "volume"
	switch {
	case disk == "":
		if err := sh.Run("zfs", "create", "-p", path.Dir(s.dataset(name))); err != nil {
			return err
		}
		args = []string{"receive", "-u", "-o", "mountpoint=" + s.Files(name), s.dataset(name)}
		want = "filesystem"
	case disk != Root && disk != Data && disk != Prev:
		return fmt.Errorf("no disk %q", disk)
	}
	ds := s.of(name, disk)
	cmd := exec.Command("zfs", args...)
	cmd.Stdin = r
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("zfs receive %s: %v: %s", ds, err, strings.TrimSpace(string(out)))
	}
	out, err := exec.Command("zfs", "list", "-H", "-o", "name,type", "-r", "-t", "filesystem,volume", ds).Output()
	if err != nil {
		return fmt.Errorf("zfs list %s: %w", ds, err)
	}
	if got := strings.TrimSpace(string(out)); got != ds+"\t"+want {
		return fmt.Errorf("the stream for %s made %q, not one %s", ds, got, want)
	}
	if disk == "" {
		return nil
	}
	return waitDevice(ds)
}

// HasDataset reports whether name has a dataset, failing when zfs can't
// say.
func (s Store) HasDataset(name string) (bool, error) { return exists(s.dataset(name)) }

// DestroyAll destroys name's dataset, with its disks and files.
func (s Store) DestroyAll(name string) error {
	return sh.Run("zfs", "destroy", "-r", s.dataset(name))
}

// exists reports whether ds exists. Unlike Exists, it fails when zfs
// can't say, rather than take that for no.
func exists(ds string) (bool, error) {
	out, err := exec.Command("zfs", "list", "-H", "-o", "name", ds).CombinedOutput()
	switch {
	case err == nil:
		return true, nil
	case strings.Contains(string(out), "dataset does not exist"):
		return false, nil
	}
	return false, fmt.Errorf("zfs list %s: %v: %s", ds, err, strings.TrimSpace(string(out)))
}

// Reidentify changes what the workload's root disk says about who it is,
// for a copy that should be told apart from the workload it came from:
// with hostKeys, it removes its SSH host keys, which sshd makes anew on
// the next boot; and if oldHost is set and its hostname is still that, it
// removes it and /etc/hosts, which the next start writes for the new name.
func (s Store) Reidentify(name, oldHost string, hostKeys bool) error {
	return s.mounted(name, func(dirs []string) error {
		root, err := os.OpenRoot(dirs[0])
		if err != nil {
			return err
		}
		defer root.Close()
		var drop []string
		if hostKeys {
			keys, err := fs.ReadDir(root.FS(), "etc/ssh")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			for _, k := range keys {
				if strings.HasPrefix(k.Name(), "ssh_host_") {
					drop = append(drop, "etc/ssh/"+k.Name())
				}
			}
		}
		if host, err := fs.ReadFile(root.FS(), "etc/hostname"); err == nil && oldHost != "" && strings.TrimSpace(string(host)) == oldHost {
			drop = append(drop, "etc/hostname", "etc/hosts")
		}
		for _, name := range drop {
			if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return nil
	}, mount{s.DiskPath(name), "rw"})
}
