package box

// This file moves a workload from the old layout, where its disks were
// zvols beside every other workload's and its files lay in <dir>/disks,
// into a dataset of its own (see Store). It runs once per workload, on
// its first start after the change, and can go once every host has
// started each of its workloads. Store.Workload goes with it.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/makethisright/cy/internal/sh"
)

// migrate moves name's old zvols and files into its dataset, if it has
// any. Each step skips what is already moved, so a migration that died
// runs again on the next start.
func (s Store) migrate(name string) error {
	out, err := exec.Command("zfs", "list", "-H", "-o", "name,type", "-d", "1", s.Dataset).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "dataset does not exist") {
			return nil
		}
		return fmt.Errorf("zfs list %s: %v: %s", s.Dataset, err, strings.TrimSpace(string(out)))
	}
	old := map[string]string{} // suffix to name's dataset → type
	files, err := s.oldFiles(name)
	if err != nil {
		return err
	}
	legacy := len(files) > 0
	for line := range strings.Lines(string(out)) {
		vol, typ, _ := strings.Cut(strings.TrimSpace(line), "\t")
		suffix, ok := strings.CutPrefix(vol, s.dataset(name))
		switch {
		case !ok:
		case suffix == "":
			old[suffix] = typ
			legacy = legacy || typ == "volume"
		case typ == "volume" && slices.Contains(suffixes, suffix):
			old[suffix] = typ
			legacy = true
		}
	}
	if !legacy {
		return nil
	}
	// <name>.data can also be workload name of tenant data, with its
	// <name>.data.json: only the conf tells them apart.
	for _, suffix := range suffixes {
		if s.Workload != nil && s.Workload(name+suffix) {
			return fmt.Errorf("%s%s may be %s's or workload %s%s's; move it by hand", s.dataset(name), suffix, name, name, suffix)
		}
		if base, ok := strings.CutSuffix(name, suffix); ok && s.Workload != nil && s.Workload(base) {
			return fmt.Errorf("%s may be %s's or workload %s's; move it by hand", s.dataset(name), name, base)
		}
	}

	// The root disk has the dataset's name: it steps aside first.
	if old[""] == "volume" {
		if _, ok := old[".root"]; ok {
			return fmt.Errorf("both %s and %s.root exist", s.dataset(name), s.dataset(name))
		}
		if err := sh.Run("zfs", "rename", s.dataset(name), s.dataset(name)+".root"); err != nil {
			return err
		}
		old[".root"] = "volume"
		delete(old, "")
	}
	if _, ok := old[""]; !ok {
		if err := sh.Run("zfs", "create", "-o", "mountpoint="+s.Files(name), s.dataset(name)); err != nil {
			return err
		}
	}
	for suffix, disk := range map[string]string{".root": Root, ".data": Data, ".prev": Prev} {
		if old[suffix] != "volume" {
			continue
		}
		if err := rename(s.dataset(name)+suffix, s.volume(name, disk)); err != nil {
			return err
		}
	}
	if err := sh.Run("zfs", "mount", s.dataset(name)); err != nil && !strings.Contains(err.Error(), "already mounted") {
		return err
	}
	for from, to := range files {
		if err := s.moveOldFile(name, from, to); err != nil {
			return err
		}
	}
	return nil
}

// suffixes name the old layout's disks of a workload, after its name.
// A <name>.new or <name>.data.new, left half made, stays where it is.
var suffixes = []string{".root", ".data", ".prev"}

// oldFiles are name's files in the old layout that are still there, by
// where each goes in Files(name).
func (s Store) oldFiles(name string) (map[string]string, error) {
	files := map[string]string{}
	for old, now := range map[string]string{".json": "image.json", ".prev.json": "prev.json", ".reseed": "reseed"} {
		path := filepath.Join(s.Dir, "disks", name+old)
		if _, err := os.Lstat(path); err == nil {
			files[path] = filepath.Join(s.Files(name), now)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return files, nil
}

// moveOldFile moves from to to, which is on another filesystem: it
// writes to anew, then removes from, so if both are there, from is the
// stale one. An image record's FillFrom named the old disk <name>.prev,
// which is now Prev.
func (s Store) moveOldFile(name, from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return os.Remove(from)
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if strings.HasSuffix(to, ".json") {
		var b Box
		if err := json.Unmarshal(data, &b); err != nil {
			return fmt.Errorf("%s: %w", from, err)
		}
		if b.FillFrom == name+".prev" {
			b.FillFrom = Prev
		}
		if data, err = json.MarshalIndent(b, "", "  "); err != nil {
			return err
		}
	}
	if err := os.WriteFile(to+".tmp", data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(to+".tmp", to); err != nil {
		return err
	}
	return os.Remove(from)
}
