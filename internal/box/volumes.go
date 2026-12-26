package box

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/sh"
)

// Volumes is every volume b's data disk should hold: the ones it holds
// already, its image's VOLUMEs and extra (the file's Volume=s), each
// once, shortest path first, so a volume inside another mounts after it.
// An image's VOLUME that can't be one (see agent.VolumeOK) is left out.
func Volumes(b *Record, extra []string) []string {
	var all []string
	for _, v := range slices.Concat(b.Kept, b.Volumes, extra) {
		if v = filepath.Clean(v); agent.VolumeOK(v) {
			all = append(all, v)
		}
	}
	slices.SortFunc(all, cmpLen)
	return slices.Compact(all)
}

func cmpLen(x, y string) int { return cmp.Or(len(x)-len(y), strings.Compare(x, y)) }

// FillVolumes readies name's data disk for want (see Volumes): makes or
// grows it to sizeBytes, and fills any volume b.Kept lacks from b.FillFrom
// or the root disk. It reports whether b changed.
func (s Store) FillVolumes(ctx context.Context, b *Record, want []string, sizeBytes int64) (changed bool, err error) {
	defer func() {
		if err == nil && b.FillFrom != "" {
			b.FillFrom, changed = "", true
		}
	}()
	if len(want) == 0 {
		return false, nil
	}
	data := s.volume(b.Name, Data)
	if !s.Exists(b.Name, Data) {
		// Made as data.new and renamed once formatted, so a partial start leaves no raw disk.
		s.op(api.OpVolumes)
		log.Printf("making the data disk %s", data)
		if err := s.Destroy(b.Name, nextData); err != nil {
			return false, err
		}
		next := s.volume(b.Name, nextData)
		if err := formatExt4(ctx, next, sizeBytes, "-q", "-L", "cradle-data"); err != nil {
			return false, err
		}
		if err := rename(next, data); err != nil {
			return false, err
		}
	} else if err := growData(data, sizeBytes, s.op); err != nil {
		return false, err
	}
	var fresh []string
	for _, v := range want {
		if !slices.Contains(b.Kept, v) {
			fresh = append(fresh, v)
		}
	}
	if len(fresh) == 0 {
		return false, nil
	}
	s.op(api.OpVolumes)
	ms := []mount{{device(data), "rw"}}
	if b.FillFrom != "" && s.Exists(b.Name, b.FillFrom) {
		ms = append(ms, mount{device(s.volume(b.Name, b.FillFrom)), "ro"})
	}
	ms = append(ms, mount{s.DiskPath(b.Name), "ro"})
	err = s.mounted(b.Name, func(dirs []string) error {
		for _, v := range fresh {
			if err := fillVolume(ctx, sources(b.Kept, dirs[0], dirs[1:], v), dirs[0], v); err != nil {
				return err
			}
			b.Kept = append(b.Kept, v)
		}
		return nil
	}, ms...)
	slices.SortFunc(b.Kept, cmpLen)
	return true, err
}

// growData grows the data disk zvol and its offline ext4 filesystem to sizeBytes.
func growData(data string, sizeBytes int64, op func(string)) error {
	vol, err := grow(data, sizeBytes, op)
	if err != nil {
		return err
	}
	dev := device(data)
	out, err := sh.Output("dumpe2fs", "-h", dev)
	if err != nil {
		return err
	}
	fs, err := parseExt4Size(out)
	if err != nil || fs >= vol {
		return err
	}
	op(api.OpResizing)
	if err := sh.Run("e2fsck", "-fp", dev); err != nil {
		return err
	}
	return sh.Run("resize2fs", dev)
}

func parseExt4Size(s string) (int64, error) {
	var count, size int64
	for line := range strings.Lines(s) {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		switch k {
		case "Block count":
			count = n
		case "Block size":
			size = n
		}
	}
	if count == 0 || size == 0 {
		return 0, fmt.Errorf("no block count and size in dumpe2fs output")
	}
	return count * size, nil
}

type source struct{ dir, path string }

// sources lists where the new volume at path is filled from: the kept
// volume it is inside, if any; otherwise each root disk mounted at roots.
func sources(kept []string, data string, roots []string, path string) []source {
	var parent string
	for _, k := range kept {
		if strings.HasPrefix(path, k+"/") && len(k) > len(parent) {
			parent = k
		}
	}
	if parent != "" {
		return []source{{filepath.Join(data, agent.VolumeDir(parent)), strings.TrimPrefix(path, parent)}}
	}
	var srcs []source
	for _, r := range roots {
		srcs = append(srcs, source{r, path})
	}
	return srcs
}

// fillVolume makes the directory on the data disk for path, copying from
// the first source that has it (or empty if none does). Existing dirs
// are left alone. Copies go to .fill-<dir> first for crash recovery.
func fillVolume(ctx context.Context, srcs []source, data, path string) error {
	dst := filepath.Join(data, agent.VolumeDir(path))
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	var src string
	for _, s := range srcs {
		p, err := realDir(s.dir, s.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		src = p
		break
	}
	if src == "" {
		log.Printf("volume %s: new and empty", path)
		return os.Mkdir(dst, 0o755)
	}
	log.Printf("volume %s: filling it from the root disk", path)
	// VolumeDir never starts a name with ".", so this can't be a volume.
	tmp := filepath.Join(data, ".fill-"+agent.VolumeDir(path))
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := sh.RunContext(ctx, "cp", "-a", "--", src, tmp); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("fill volume %s: %w", path, err)
	}
	return os.Rename(tmp, dst)
}

// realDir returns path inside root if every component is a real directory.
func realDir(root, path string) (string, error) {
	if fi, err := os.Lstat(root); err != nil {
		return "", err
	} else if !fi.IsDir() {
		return "", fmt.Errorf("volume %s: source %s is not a directory", path, root)
	}
	p := root
	for part := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("volume %s: %s in the root disk is not a directory", path, strings.TrimPrefix(p, root))
		}
	}
	return p, nil
}
