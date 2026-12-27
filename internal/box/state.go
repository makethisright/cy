// Package box seeds a workload's disk from an OCI image (Seed) and knows
// where a workload's files live (Store). Which workloads exist is the
// conf's business, and running them is package run's.
package box

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
)

// Record is what seeding learned from the image, saved next to the disk
// so later starts don't need the registry.
type Record struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	// ImageID is the ID of the image Image resolved to when the disk was
	// seeded: the digest of its config, which is per platform.
	ImageID string `json:"image_id,omitempty"`
	// Pinned, if set, is what seeding pulls instead of Image: Image
	// pinned to the digest it was just resolved to (see ResolveID), so
	// the disk gets that image even if the tag moves again meanwhile.
	Pinned string `json:"-"`
	// MachineID is the box's /etc/machine-id, written into it on every
	// start (see agent.WriteNetConfig). It is made when the disk is first
	// seeded and kept through reseeds.
	MachineID string `json:"machine_id,omitempty"`
	Defaults
	// Kept are the volumes the box's data disk holds, each filled once,
	// when it first appeared (see FillVolumes). A volume stays mounted
	// even if the image and the file stop naming it.
	Kept []string `json:"kept_volumes,omitempty"`
	// FillFrom names the disk a reseed just replaced (Prev). A
	// volume new since then is filled from it first, so data a box kept
	// on its root moves to the data disk instead of being lost; the next
	// FillVolumes clears it.
	FillFrom string `json:"fill_from,omitempty"`
}

func (r *Record) UnmarshalJSON(data []byte) error {
	type record Record // without this method
	return errors.Join(json.Unmarshal(data, (*record)(r)), r.readOldLabels(data))
}

// readOldLabels sets Labels from a Record or an Image that was saved before it
// existed, with the expose and credential labels in fields of their own.
func (d *Defaults) readOldLabels(data []byte) error {
	var old struct {
		Expose          map[string]int    `json:"expose"`
		Credentials     []string          `json:"credentials"`
		CredentialAbout map[string]string `json:"credential_about"`
	}
	if err := json.Unmarshal(data, &old); err != nil {
		return err
	}
	labels := map[string]string{}
	for name, port := range old.Expose {
		labels["expose."+name] = strconv.Itoa(port)
	}
	for _, name := range old.Credentials {
		labels["credential."+name] = old.CredentialAbout[name]
	}
	if len(labels) > 0 {
		d.Labels = labels
	}
	return nil
}

// Defaults are what an image says to run and how, the same for every
// workload seeded from it.
type Defaults struct {
	// Init is the image's ENTRYPOINT+CMD, e.g. /usr/local/bin/init for
	// exeuntu, or /sbin/init if the image has neither. Mode says what runs
	// it (see agent.Config.Mode): "" makes it PID 1, "command" runs it
	// under cradle-init, and "pause" runs nothing.
	Init []string `json:"init"`
	Mode string   `json:"mode,omitempty"`
	// The image's environment, working directory and USER, for commands.
	Env   []string `json:"env,omitempty"`
	Cwd   string   `json:"cwd,omitempty"`
	RunAs string   `json:"run_as,omitempty"`
	// User is who `cradle exec` runs as, from the image's login-user label;
	// empty means root.
	User string `json:"user,omitempty"`
	// KeepRoot is the image's cyac.nullvoid.space/root=keep label: a disk
	// seeded from it is never reseeded when the workload's image changes,
	// unless the workload says Root=replace.
	KeepRoot bool `json:"keep_root,omitempty"`
	// Volumes are the image's VOLUMEs, sorted.
	Volumes []string `json:"volumes,omitempty"`
	// Labels holds the image's cradle labels (cyac.nullvoid.space/<key>) with
	// the namespace prefix stripped, excluding core boot/disk keys (login-user,
	// root). Extensions read their keys from here instead of hardcoding OCI
	// prefixes.
	Labels map[string]string `json:"labels,omitempty"`
}

// Label returns the value of cradle image label key (without the namespace
// prefix).
func (d Defaults) Label(key string) (string, bool) {
	v, ok := d.Labels[key]
	return v, ok
}

// LabelGroup returns all cradle image labels under <group>.<name>, keyed by
// <name>. Returns nil if none match.
func (d Defaults) LabelGroup(group string) map[string]string {
	prefix := group + "."
	var out map[string]string
	for k, v := range d.Labels {
		if name, ok := strings.CutPrefix(k, prefix); ok && name != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[name] = v
		}
	}
	return out
}

// Store is where a kind of workload keeps its files, and its disks as
// ZFS zvols. Each workload has a dataset of its own, which holds its
// disks and the files that go with them, so they move, snapshot and
// send as one:
//
//	<dataset>/<name>               mounted at <dir>/disks/<name> (Files)
//	<dataset>/<name>/root          root disk, at /dev/zvol/<dataset>/<name>/root,
//	                               usually a clone of an image (see Images)
//	<dataset>/<name>/new           the disk a reseed is making (see Reseed)
//	<dataset>/<name>/prev          the root disk before the last reseed
//	<dataset>/<name>/data          a box's data disk: its volumes, which
//	                               outlive reseeds (see FillVolumes)
//	<dir>/disks/<name>/image.json  what seeding learned from the image (Record)
//	<dir>/disks/<name>/prev.json   the same for the prev disk
//	<dir>/disks/<name>/next.json   the same for the new disk, while it is swapped in
//	<dir>/disks/<name>/reseed      a reseed `cradle reseed` asked for
//	<dir>/run/<name>/              runtime files while running (initrd, sockets)
//	<dir>/logs/<name>.console.log  console, across runs
//	<dir>/tmp/                     scratch: unpacked images, disks mounted on the host
type Store struct {
	Dir     string
	Dataset string
	Images  Images
	// Op, if set, hears of each long step as it begins (api.OpSeeding,
	// OpReseeding, OpResizing, OpVolumes), for the workload's state.
	Op func(op string)
}

func (s Store) op(op string) {
	if s.Op != nil {
		s.Op(op)
	}
}

// A workload's disks, by their names in its dataset.
const (
	Root     = "root"
	Data     = "data"
	Prev     = "prev"
	next     = "new"
	nextData = "data.new"
)

func (s Store) Files(name string) string    { return filepath.Join(s.Dir, "disks", name) }
func (s Store) tmp() string                 { return filepath.Join(s.Dir, "tmp") }
func (s Store) DiskPath(name string) string { return device(s.volume(name, Root)) }
func (s Store) DataPath(name string) string { return device(s.volume(name, Data)) }
func (s Store) RunDir(name string) string   { return filepath.Join(s.Dir, "run", name) }
func (s Store) NextRecord(name string) string {
	return filepath.Join(s.Files(name), "next.json")
}
func (s Store) ConsoleLog(name string) string {
	return filepath.Join(s.Dir, "logs", name+".console.log")
}
func (s Store) ConsoleIn(name string) string { return filepath.Join(s.RunDir(name), "console.in") }
