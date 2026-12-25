package box

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/sh"
)

// Reseed replaces b's root disk with a new one seeded from b.Image, as
// Seed would make it, carrying over the box's SSH host keys (see carry);
// its machine ID is the host's to write (Record.MachineID). Everything else
// the old disk held is gone from the box. The new disk is made as new and
// swapped in by renaming, so the old one is untouched until then, and it
// stays as prev until the next reseed. The box must not be running.
// save, called once the new disk is ready, writes b to NextRecord.
func (s Store) Reseed(b *Record, sizeBytes int64, save func() error) error {
	if err := s.Recover(b.Name); err != nil {
		return err
	}
	s.op(api.OpReseeding)
	root, nextVol, prev := s.volume(b.Name, Root), s.volume(b.Name, next), s.volume(b.Name, Prev)
	if err := s.seed(b, nextVol, sizeBytes); err != nil {
		s.Destroy(b.Name, next)
		return err
	}
	log.Printf("carrying the SSH host keys over to %s", nextVol)
	if err := s.mounted(b.Name, func(dirs []string) error { return carryFiles(dirs[0], dirs[1]) },
		mount{device(root), "ro"}, mount{device(nextVol), "rw"}); err != nil {
		s.Destroy(b.Name, next)
		return err
	}
	if err := save(); err != nil {
		s.Destroy(b.Name, next)
		return err
	}
	if err := s.Destroy(b.Name, Prev); err != nil {
		return err
	}
	if err := rename(root, prev); err != nil {
		return err
	}
	log.Printf("replaced %s; the old disk is %s until the next reseed", root, prev)
	if err := sh.Run("zfs", "rename", nextVol, root); err != nil {
		return err
	}
	if err := waitDevice(root); err != nil {
		return fmt.Errorf("%w: %w", ErrReplaced, err)
	}
	return nil
}

// ErrReplaced is in a Reseed error that came after the new disk took the
// root disk's name: the old disk is prev, and Recover leaves it there.
var ErrReplaced = errors.New("the disk was already replaced")

// Recover cleans up after a reseed of name that died: it destroys a new
// disk, and if the root disk was already renamed to prev but the new one
// never took its name, renames it back. The box is then as it was before
// the reseed. NextRecord is removed before the new disk is, so if it is
// there afterwards, the new disk did take the root disk's name.
func (s Store) Recover(name string) error {
	vol := s.volume(name, next)
	if ok, err := exists(vol); err != nil {
		return err
	} else if ok {
		if err := os.Remove(s.NextRecord(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := sh.Run("zfs", "destroy", vol); err != nil {
			return err
		}
	}
	if !s.Exists(name, Root) && s.Exists(name, Prev) {
		return rename(s.volume(name, Prev), s.volume(name, Root))
	}
	return nil
}

// ResolveID returns the ID of the image ref names now, as Seed would
// record it in Record.ImageID, without unpacking it, and ref pinned to
// that image's manifest digest, for Record.Pinned (a file ref stays as it is).
// ctx bounds the registry requests.
func ResolveID(ctx context.Context, ref string) (id, pinned string, err error) {
	img, err := pull(ref, crane.WithContext(ctx))
	if err != nil {
		return "", "", fmt.Errorf("pull %s: %w", ref, err)
	}
	cfg, err := img.ConfigName()
	if err != nil {
		return "", "", err
	}
	if filepath.IsAbs(ref) {
		return cfg.String(), ref, nil
	}
	r, err := name.ParseReference(ref)
	if err != nil {
		return "", "", err
	}
	digest, err := img.Digest()
	if err != nil {
		return "", "", err
	}
	return cfg.String(), r.Context().Digest(digest.String()).String(), nil
}

type mount struct{ dev, opts string }

// mounted mounts each of ms on a dir of its own under <dir>/tmp, calls
// fn with those dirs, and unmounts them again.
func (s Store) mounted(name string, fn func(dirs []string) error, ms ...mount) error {
	if err := os.MkdirAll(s.tmp(), 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.tmp(), name+"-")
	if err != nil {
		return err
	}
	// os.Remove, never RemoveAll: if an unmount failed, the dirs still
	// hold the disks.
	defer os.Remove(dir)
	var dirs []string
	for i, m := range ms {
		d := filepath.Join(dir, strconv.Itoa(i))
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
		defer os.Remove(d)
		if err := sh.Run("mount", "-o", m.opts, m.dev, d); err != nil {
			return err
		}
		defer sh.Run("umount", d)
		dirs = append(dirs, d)
	}
	return fn(dirs)
}

// carryFiles copies the SSH host keys from the tree at
// src to the one at dst, where they replace the image's. Both trees are
// box content, so every path goes through os.Root, and only regular files
// are copied.
func carryFiles(src, dst string) error {
	from, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer to.Close()
	names, err := hostKeys(from)
	if err != nil || len(names) == 0 {
		return err
	}
	if err := to.MkdirAll("etc/ssh", 0o755); err != nil {
		return err
	}
	for _, name := range names {
		fi, err := from.Lstat(name)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		data, err := from.ReadFile(name)
		if err != nil {
			return err
		}
		if err := to.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := to.WriteFile(name, data, fi.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

// hostKeys lists the SSH host keys in the tree at root.
func hostKeys(root *os.Root) ([]string, error) {
	keys, err := fs.ReadDir(root.FS(), "etc/ssh")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var names []string
	for _, k := range keys {
		if strings.HasPrefix(k.Name(), "ssh_host_") {
			names = append(names, "etc/ssh/"+k.Name())
		}
	}
	return names, err
}

// NewMachineID is a random machine ID, as systemd would make one.
func NewMachineID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
