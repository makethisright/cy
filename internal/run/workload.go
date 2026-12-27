package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/box"
	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/driver"
	"github.com/makethisright/cradle/internal/render"
)

// Defaults for what a file leaves out.
const (
	defaultCPUs     = 1
	defaultMemoryMB = conf.DefaultMemoryMB
	defaultDiskMB   = 50 << 10
)

// box runs b: its disk (seeded on first start), its port on the network,
// then the VM, in the foreground.
func (r *Runner) box(ctx context.Context, c *conf.Config, b *conf.Box, sup *supervisor) error {
	if err := r.Runtime.Available(); err != nil {
		return fmt.Errorf("can't run VMs here: %w", err)
	}
	st := r.store()
	st.Op = sup.op
	img, err := image(ctx, st, b.Name, b.Workload, cmp.Or(b.Workload.DiskMB, defaultDiskMB))
	if err != nil || ctx.Err() != nil {
		return stopped(ctx, err)
	}
	// The data disk follows DiskSize= unless DataSize= sets its own.
	changed, err := st.FillVolumes(ctx, img, box.Volumes(img, b.Volumes), int64(cmp.Or(b.DataMB, b.Workload.DiskMB, defaultDiskMB))<<20)
	if changed {
		err = errors.Join(err, saveImage(imagePath(st, b.Name), img))
	}
	if err != nil || ctx.Err() != nil {
		return stopped(ctx, err)
	}
	n := c.Networks[b.Network]
	m := machine(r.bare(b.Name), b.Workload, img)
	if vols := img.Kept; len(vols) > 0 {
		m.Data, m.Init.Volumes = st.DataPath(b.Name), vols
	}
	m.Addr = driver.Addr{IP: b.Address, Prefix: n.Prefix().Bits()}
	if !n.Sealed() {
		// The router's resolver listens on the router's address.
		m.Addr.Gateway, m.Init.DNS = n.Router(), n.Router().String()
	}
	if ca, err := os.ReadFile(filepath.Join(r.State, "internal-ca", "ca.crt")); err == nil {
		m.Init.CACert = string(ca)
	}
	m.Init.Network = render.Networkd(c, b)
	m.Tap = render.Port(b)
	m.MAC = render.MAC(b.Address) // the bridge only passes this one
	return r.run(ctx, m, render.Box(c, b), sup)
}

// stopped is what box returns if its disks aren't ready: err, unless a stop
// interrupted it.
func stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	if err != nil {
		log.Printf("stopped while the disks were prepared: %v", err)
	}
	return nil
}

// run brings up plan, starts m, and waits until it exits or ctx ends.
func (r *Runner) run(ctx context.Context, m *driver.Machine, plan render.Plan, sup *supervisor) error {
	sup.op(api.OpBooting)
	if err := r.up(conf.KindBox, m.Name, plan); err != nil {
		return err
	}
	if err := os.MkdirAll(m.RunDir, 0o700); err != nil {
		return err
	}
	if err := syscall.Mkfifo(m.ConsoleIn, 0o600); err != nil {
		return err
	}
	var from int64 // where this run's console output starts
	if fi, err := os.Stat(m.ConsoleLog); err == nil {
		from = fi.Size()
	}
	if ctx.Err() != nil {
		return nil // stopped meanwhile
	}
	log.Printf("starting %s", m.Name)
	if err := r.Runtime.Start(m); err != nil {
		return fmt.Errorf("start %s: %w\n%s", m.Name, err, consoleSince(m.ConsoleLog, from))
	}
	sup.set(api.Running, "")
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("stopping %s", m.Name)
			sup.set(api.Stopping, api.OpShutdown)
			return r.Runtime.Stop(m)
		case <-tick.C:
			if !r.Runtime.Running(m) {
				log.Printf("%s exited", m.Name)
				return nil
			}
		}
	}
}

// cleanup removes box name's run dir. A run leaves only files there, so
// it never descends: versions that ran boxes in containers mounted their
// disks in it, and RemoveAll would empty a disk that is still mounted.
func (r *Runner) cleanup(name string) error {
	dir := r.store().RunDir(name)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(dir)
}

// store is where the boxes' disks, run dirs and logs live.
func (r *Runner) store() box.Store {
	return box.Store{Dir: r.State, Dataset: r.Dataset + "/boxes",
		Images: box.Images{Dir: filepath.Join(r.State, "images"), Dataset: r.Dataset + "/images"}}
}

// DestroyDisks destroys the disks and files of box name, which must not run,
// if it has any.
func (r *Runner) DestroyDisks(name string) error {
	st := r.store()
	if ok, err := st.HasDataset(name); err != nil || !ok {
		return err
	}
	return st.DestroyAll(name)
}

// PruneImages destroys the images no box needs (see box.Images.Prune).
func (r *Runner) PruneImages(before time.Time) ([]string, error) {
	return r.store().Images.Prune(before)
}

// bare is box name's machine with only its paths filled in.
func (r *Runner) bare(name string) *driver.Machine {
	st := r.store()
	return &driver.Machine{
		Name: name, Disk: st.DiskPath(name), RunDir: st.RunDir(name),
		ConsoleLog: st.ConsoleLog(name), ConsoleIn: st.ConsoleIn(name),
	}
}

// image returns what box name's image says to run, seeding its disk
// on first start, reseeding it if needed (see reseedWhy), and growing it
// to diskMB.
func image(ctx context.Context, st box.Store, name string, w conf.Workload, diskMB int) (*box.Record, error) {
	for _, d := range []string{"tmp", "run", "logs"} {
		if err := os.MkdirAll(filepath.Join(st.Dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	if err := st.Mount(name); err != nil {
		return nil, err
	}
	meta := imagePath(st, name)
	raw, err := os.ReadFile(meta)
	if err == nil {
		if err := st.Recover(name); err != nil {
			return nil, err
		}
		if pending, err := reseedPending(st, name); err != nil {
			return nil, err
		} else if pending {
			if err := finishReseed(st, name, raw); err != nil {
				return nil, err
			}
			if raw, err = os.ReadFile(meta); err != nil {
				return nil, err
			}
		}
		var b box.Record
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		b.Name = name // the file may be another box's, copied by hand
		why, pinned, err := reseedWhy(ctx, st, name, w, &b)
		if err != nil || why == "" {
			return &b, errors.Join(err, st.Grow(name, int64(diskMB)<<20))
		}
		log.Printf("reseeding %s: %s", name, why)
		next := &box.Record{Name: name, Image: w.Image, Pinned: pinned, MachineID: b.MachineID, Kept: b.Kept, FillFrom: box.Prev}
		if err := st.Reseed(ctx, next, int64(diskMB)<<20, func() error { return saveImage(st.NextRecord(name), next) }); err != nil {
			if pinned == "" || ctx.Err() != nil {
				return nil, err
			}
			if rerr := st.Recover(name); rerr != nil {
				return nil, errors.Join(err, rerr)
			}
			if pending, perr := reseedPending(st, name); pending || perr != nil {
				return nil, errors.Join(err, perr) // the disk was replaced: the next start finishes the reseed
			}
			log.Printf("reseeding %s failed, starting it on %s as it is: %v", name, b.ImageID, err)
			return &b, st.Grow(name, int64(diskMB)<<20)
		}
		if err := finishReseed(st, name, raw); err != nil {
			return nil, err
		}
		return next, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if st.Exists(name, box.Root) {
		return nil, fmt.Errorf("%s exists but %s doesn't; destroy the zvol to reseed it, or restore the file", st.DiskPath(name), meta)
	}
	if w.Image == "" {
		return nil, fmt.Errorf("no disk yet and no Image= to seed one from")
	}
	b := &box.Record{Name: name, Image: w.Image, MachineID: box.NewMachineID()}
	if err := st.Seed(ctx, b, int64(diskMB)<<20); err != nil {
		return nil, err
	}
	return b, saveImage(meta, b)
}

// reseedPending says whether NextRecord is there: a reseed of name hasn't
// finished.
func reseedPending(st box.Store, name string) (bool, error) {
	_, err := os.Stat(st.NextRecord(name))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// finishReseed records that the disk NextRecord describes replaced the
// one old, a Record as JSON, does. The rename is last, so a start after a
// kill can run it again.
func finishReseed(st box.Store, name string, old []byte) error {
	if err := writeAtomic(prevPath(st, name), old); err != nil {
		return err
	}
	if err := os.Remove(reseedPath(st, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(st.NextRecord(name), imagePath(st, name))
}

// reseedWhy says why name's disk, seeded as b says, should be seeded
// again from w.Image, or "" if it shouldn't:
//
//   - w.Image names another image than the disk came from, unless Root=
//     says keep, or the disk's image does (Defaults.KeepRoot) and Root=
//     doesn't say replace.
//   - w.Image is the same name, but now resolves to another image (see
//     moved), unless the disk is kept as above. pinned is then w.Image
//     pinned to that image, for the reseed to pull.
//   - `cradle reseed` asked for it (see MarkReseed): if the name now
//     resolves to another image, or always with --force. Unlike a start,
//     it waits for the registry, fails if it can't reach it, and
//     overrides keep.
//
// While b.FillFrom is set, only `cradle reseed --force --destructive` does:
// another reseed would destroy the disk the volumes still fill from.
func reseedWhy(ctx context.Context, st box.Store, name string, w conf.Workload, b *box.Record) (why, pinned string, err error) {
	if w.Image == "" {
		return "", "", nil // nothing to seed from: the disk stays
	}
	asked, err := os.ReadFile(reseedPath(st, name))
	mark := strings.TrimSpace(string(asked))
	switch {
	case mark == "destructive" || mark == "force" && b.FillFrom == "":
		return "cradle reseed --force", "", nil
	case b.FillFrom != "":
		log.Printf("not checking whether to reseed %s: its previous disk still holds data not yet copied to its volumes", name)
		return "", "", nil
	case err == nil:
		id, _, err := resolveID(ctx, w.Image)
		if err != nil {
			return "", "", err
		}
		if id == b.ImageID {
			log.Printf("%s still resolves to %s; not reseeding %s", w.Image, id, name)
			return "", "", os.Remove(reseedPath(st, name))
		}
		return fmt.Sprintf("cradle reseed: %s now resolves to %s", w.Image, id), "", nil
	case !errors.Is(err, os.ErrNotExist):
		return "", "", err
	}
	if b.Image == "" {
		return "", "", nil
	}
	keep := w.Root == "keep" || w.Root == "" && b.KeepRoot
	switch {
	case w.Image != b.Image && keep:
		reason := "its image says cyac.nullvoid.space/root=keep"
		if w.Root == "keep" {
			reason = "Root=keep"
		}
		log.Printf("Image= changed from %s to %s, but %s keeps its disk (%s); `cradle reseed --force %s` replaces it",
			b.Image, w.Image, name, reason, name)
		return "", "", nil
	case w.Image != b.Image:
		return fmt.Sprintf("Image= changed from %s to %s", b.Image, w.Image), "", nil
	case keep:
		return "", "", nil
	}
	why, pinned = moved(ctx, w.Image, b.ImageID)
	return why, pinned, nil
}

// resolveTimeout bounds how long a start waits for the registry to say
// what a tag points to now.
const resolveTimeout = 5 * time.Second

// resolveID is box.ResolveID, swapped out in tests.
var resolveID = box.ResolveID

// moved says why a disk seeded from image id should be seeded again
// because ref now resolves to another image, and ref pinned to that
// image; or "", "" if it doesn't, or
// can't be told within resolveTimeout: then the start goes on with the
// disk it has, as it would offline. The resolve runs on its own, because
// a credential helper it runs doesn't see ctx; one that hangs is left
// behind.
func moved(ctx context.Context, ref, id string) (why, pinned string) {
	if id == "" {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	type result struct {
		id, pinned string
		err        error
	}
	done := make(chan result, 1)
	go func() {
		id, pinned, err := resolveID(ctx, ref)
		done <- result{id, pinned, err}
	}()
	var now string
	var err error
	select {
	case r := <-done:
		now, pinned, err = r.id, r.pinned, r.err
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err != nil {
		log.Printf("can't tell what %s points to now, starting on %s: %v", ref, id, err)
		return "", ""
	}
	if now == id {
		return "", ""
	}
	return fmt.Sprintf("%s now resolves to %s", ref, now), pinned
}

// MarkReseed asks for the box's disk to be seeded again on its next
// start (see reseedWhy).
func (r *Runner) MarkReseed(name string, req api.Reseed) error {
	st := r.store()
	b, err := loadImage(imagePath(st, name))
	if err != nil {
		return fmt.Errorf("%s has no disk yet: %w", name, err)
	}
	// Finishing that reseed removes the marker, and this request with it.
	if pending, err := reseedPending(st, name); err != nil {
		return err
	} else if pending {
		return fmt.Errorf("a reseed of %s hasn't finished; start it first", name)
	}
	mark := ""
	switch {
	case req.Destructive && !req.Force:
		return errors.New("--destructive requires --force")
	case req.Destructive:
		mark = "destructive"
	case b.FillFrom != "":
		return fmt.Errorf("the old disk of %s still holds data not yet copied to its volumes; `cradle reseed --force --destructive %s` discards it", name, name)
	case req.Force:
		mark = "force"
	}
	return os.WriteFile(reseedPath(st, name), []byte(mark), 0o600)
}

func saveImage(path string, b *box.Record) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// writeAtomic replaces path with data. The temporary file is made anew,
// so a symlink left in its place, as an imported dataset might hold, is
// never followed.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func prevPath(st box.Store, name string) string   { return filepath.Join(st.Files(name), "prev.json") }
func reseedPath(st box.Store, name string) string { return filepath.Join(st.Files(name), "reseed") }
func imagePath(st box.Store, name string) string  { return filepath.Join(st.Files(name), "image.json") }

func loadImage(path string) (*box.Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b box.Record
	return &b, json.Unmarshal(data, &b)
}

// machine fills in m, a bare machine, for the runtime: the image's
// defaults with the file's settings on top.
func machine(m *driver.Machine, w conf.Workload, img *box.Record) *driver.Machine {
	init := agent.Config{
		Hostname: conf.NameOf(m.Name), MachineID: img.MachineID, Mode: img.Mode,
		Args: img.Init, Env: append(img.Env, w.Env...),
		Cwd: cmp.Or(w.WorkDir, img.Cwd), User: cmp.Or(w.User, img.RunAs),
	}
	if len(w.Exec) > 0 {
		init.Args, init.Mode = w.Exec, box.ModeFor(w.Exec)
	}
	m.Init, m.CPUs, m.MemMiB = init, cmp.Or(w.CPUs, defaultCPUs), cmp.Or(w.MemoryMB, defaultMemoryMB)
	return m
}

// consoleSince is the last 2 KiB the console logged after offset from:
// usually why a runtime failed to start.
func consoleSince(path string, from int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	from = min(max(from, fi.Size()-2048), fi.Size())
	buf := make([]byte, fi.Size()-from)
	n, _ := f.ReadAt(buf, from)
	return buf[:n]
}
