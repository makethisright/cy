package box

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"

	"github.com/makethisright/cy/internal/sh"
)

// Send snapshots name's dataset and everything under it as snap, and
// returns a zfs send -R of that, which Receive takes. Closing it waits
// for zfs send and destroys the snapshots. The disks of a running
// workload are snapshotted together, at one instant, as if its power was
// cut then.
func (s Store) Send(name, snap string) (io.ReadCloser, error) {
	at := s.dataset(name) + "@" + snap
	if err := sh.Run("zfs", "snapshot", "-r", at); err != nil {
		return nil, err
	}
	cmd := exec.Command("zfs", "send", "-R", at)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		sh.Run("zfs", "destroy", "-r", at)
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
	err := s.cmd.Wait()
	if err != nil {
		err = fmt.Errorf("zfs send -R %s: %v: %s", s.at, err, strings.TrimSpace(s.stderr.String()))
	}
	return errors.Join(err, sh.Run("zfs", "destroy", "-r", s.at))
}

// Receive makes name's dataset, which must not exist, from what r reads:
// a stream that Send made, of this or another workload, on this host or
// another. snap is the snapshot the stream was sent from, which goes once
// it has been received. The dataset is left unmounted; Open mounts it.
func (s Store) Receive(name, snap string, r io.Reader) error {
	cmd := exec.Command("zfs", "receive", "-u", "-o", "mountpoint="+s.Files(name), s.dataset(name))
	cmd.Stdin = r
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("zfs receive %s: %v: %s", s.dataset(name), err, strings.TrimSpace(string(out)))
	}
	return sh.Run("zfs", "destroy", "-r", s.dataset(name)+"@"+snap)
}

// DestroyAll destroys name's dataset, with its disks and files.
func (s Store) DestroyAll(name string) error {
	return sh.Run("zfs", "destroy", "-r", s.dataset(name))
}

// Reidentify changes what the workload's root disk says about who it is,
// for a copy that should be told apart from the workload it came from:
// with hostKeys, it removes its SSH host keys, which sshd makes anew on
// the next boot; and if its hostname is still oldHost, it removes it and
// /etc/hosts, which the next start writes for the new name.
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
		if host, err := fs.ReadFile(root.FS(), "etc/hostname"); err == nil && strings.TrimSpace(string(host)) == oldHost {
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
