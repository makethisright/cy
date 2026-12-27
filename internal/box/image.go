package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/makethisright/cradle/internal/sh"
)

// Images is where images are kept unpacked, once per image ID, for every
// kind of workload to clone its disk from:
//
//	<dataset>/<id>        the image's ext4 filesystem, as a sparse zvol
//	<dataset>/<id>@base   its snapshot, which workload disks are cloned from
//	<dir>/<id>.json       its defaults and when it was last used (Image)
//	<dir>/<id>.lock       held while a workload is seeded from it
//
// <id> is the image ID, the digest of the image's config, without its
// "sha256:". It names one platform's image, never a multi-platform index.
//
// A clone pins its image's snapshot: ZFS won't destroy an image while
// any disk cloned from it exists, so Prune leaves those images be.
type Images struct {
	Dir     string
	Dataset string
}

// Image is what <dir>/<id>.json holds.
type Image struct {
	Defaults
	// LastUsed is when a workload was last seeded from the image.
	LastUsed time.Time `json:"last_used"`
}

func (i *Image) UnmarshalJSON(data []byte) error {
	type image Image // without this method
	return errors.Join(json.Unmarshal(data, (*image)(i)), i.readOldLabels(data))
}

func (i Images) volume(id v1.Hash) string   { return i.Dataset + "/" + id.Hex }
func (i Images) snapshot(id v1.Hash) string { return i.volume(id) + "@base" }
func (i Images) file(id v1.Hash) string     { return filepath.Join(i.Dir, id.Hex+".json") }

// lock holds id's lock until the returned func is called, so two
// workloads seeded from a new image at once unpack it only once.
func (i Images) lock(ctx context.Context, id v1.Hash) (func(), error) {
	if err := os.MkdirAll(i.Dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(i.Dir, id.Hex+".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if err == syscall.EWOULDBLOCK {
			err = ctx.Err()
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// get returns id's record and its zvol size, unpacking img first if id
// has none. The zvol and the file come and go together; one without the
// other is a seed that died part way, or a state dir that lost its
// files, and get leaves it be for someone to look at.
func (i Images) get(ctx context.Context, img v1.Image, id v1.Hash) (*Image, int64, error) {
	size, volErr := volsize(i.volume(id))
	data, err := os.ReadFile(i.file(id))
	switch {
	case err == nil && volErr == nil:
		var rec Image
		return &rec, size, json.Unmarshal(data, &rec)
	case err == nil:
		return nil, 0, fmt.Errorf("%s exists but %s doesn't; remove the file to unpack the image again", i.file(id), i.volume(id))
	case !errors.Is(err, os.ErrNotExist):
		return nil, 0, err
	case volErr == nil:
		return nil, 0, fmt.Errorf("%s exists but %s doesn't; destroy the zvol (zfs destroy -r) to unpack the image again", i.volume(id), i.file(id))
	}

	log.Printf("unpacking image %s to %s", id, i.volume(id))
	d, size, err := unpack(ctx, img, i.Dir, i.volume(id))
	if err != nil {
		return nil, 0, err
	}
	if err := sh.Run("zfs", "snapshot", i.snapshot(id)); err != nil {
		return nil, 0, errors.Join(err, discard(i.volume(id)))
	}
	// Written now, not once the workload's disk is made, so the image is
	// complete even if that fails.
	rec := &Image{Defaults: d}
	return rec, size, i.used(id, rec)
}

// used records that a workload was just seeded from id, or, for a newly
// unpacked image, that it is complete.
func (i Images) used(id v1.Hash, rec *Image) error {
	rec.LastUsed = time.Now().UTC()
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(i.file(id)+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(i.file(id)+".tmp", i.file(id))
}

// Prune destroys each image that no workload was seeded from since
// before and that no disk is cloned from, and returns their IDs. A
// reseed's prev disk is a clone too: an image stays while one holds it.
func (i Images) Prune(before time.Time) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(i.Dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var pruned []string
	for _, f := range files {
		id := v1.Hash{Algorithm: "sha256", Hex: strings.TrimSuffix(filepath.Base(f), ".json")}
		ok, err := i.prune(id, before)
		if err != nil {
			return pruned, err
		}
		if ok {
			pruned = append(pruned, id.String())
		}
	}
	return pruned, nil
}

// prune destroys id's image if Prune should, under its lock, so a
// workload seeded from it meanwhile has cloned it first or unpacks it
// again after.
func (i Images) prune(id v1.Hash, before time.Time) (bool, error) {
	unlock, err := i.lock(context.Background(), id)
	if err != nil {
		return false, err
	}
	defer unlock()
	data, err := os.ReadFile(i.file(id))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var rec Image
	if err := json.Unmarshal(data, &rec); err != nil {
		return false, fmt.Errorf("%s: %w", i.file(id), err)
	}
	if !rec.LastUsed.Before(before) {
		return false, nil
	}
	clones, err := sh.Output("zfs", "get", "-H", "-o", "value", "clones", i.snapshot(id))
	if err != nil {
		return false, err
	}
	if clones != "" && clones != "-" {
		return false, nil
	}
	if err := sh.Run("zfs", "destroy", "-r", i.volume(id)); err != nil {
		return false, err
	}
	return true, os.Remove(i.file(id))
}

// treeSize is how big a disk the unpacked tree at dir needs.
func treeSize(dir string) (int64, error) {
	var blocks, entries int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries++
		blocks += (info.Size() + 4095) / 4096
		return nil
	})
	return treeDiskSize(blocks, entries), err
}

// treeDiskSize rounds blocks (4 KiB) + 50% slack and 16 KiB/inode (min
// 1 GiB so mkfs.ext4 uses 4 KiB blocks) up to a whole MiB.
func treeDiskSize(blocks, entries int64) int64 {
	size := max(1<<30, blocks*4096*3/2+256<<20, entries*16<<10*5/4)
	return (size + 1<<20 - 1) &^ (1<<20 - 1)
}
