package box

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"

	"github.com/makethisright/cradle/internal/agent"
	"github.com/makethisright/cradle/internal/api"
)

// loginUserLabels name the user `cradle exec` logs in as, in order of
// precedence. exe.dev's label makes exeuntu land as exedev, as it does there.
var (
	loginUserLabels = []string{"cyac.nullvoid.space/login-user", "exe.dev/login-user"}
	validUser       = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

const (
	labelPrefix     = "cyac.nullvoid.space/"
	exposeLabel     = labelPrefix + "expose."
	credentialLabel = labelPrefix + "credential."
	rootLabel       = labelPrefix + "root"
)

var validCredential = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)

// ValidCredential reports whether an image can ask for a credential called
// name: a file name, no dot first.
func ValidCredential(name string) bool { return validCredential.MatchString(name) }

func parseDefaults(cfg *v1.ConfigFile) (Defaults, error) {
	c := cfg.Config
	d := Defaults{
		Init:    append(c.Entrypoint, c.Cmd...),
		Env:     c.Env,
		Cwd:     c.WorkingDir,
		RunAs:   c.User,
		Volumes: slices.Sorted(maps.Keys(c.Volumes)),
	}
	for _, label := range loginUserLabels {
		if u := c.Labels[label]; u != "" {
			if !validUser.MatchString(u) {
				return d, fmt.Errorf("label %s=%q is not a valid user name", label, u)
			}
			d.User = u
			break
		}
	}
	switch v := c.Labels[rootLabel]; v {
	case "keep":
		d.KeepRoot = true
	case "", "replace":
	default:
		return d, fmt.Errorf("label %s=%q: want keep or replace", rootLabel, v)
	}
	for label, v := range c.Labels {
		if key, ok := strings.CutPrefix(label, labelPrefix); ok && key != "" && key != "login-user" && key != "root" {
			if d.Labels == nil {
				d.Labels = map[string]string{}
			}
			d.Labels[key] = v
		}
		switch {
		case strings.HasPrefix(label, exposeLabel):
			name := strings.TrimPrefix(label, exposeLabel)
			port, err := strconv.Atoi(v)
			if err != nil {
				return d, fmt.Errorf("label %s=%q is not a port", label, v)
			}
			if d.Expose == nil {
				d.Expose = map[string]int{}
			}
			d.Expose[name] = port
		case strings.HasPrefix(label, credentialLabel):
			name := strings.TrimPrefix(label, credentialLabel)
			if !ValidCredential(name) {
				return d, fmt.Errorf("label %s: %q is not a credential name", label, name)
			}
			d.Credentials = append(d.Credentials, name)
			if v != "" {
				if d.CredentialAbout == nil {
					d.CredentialAbout = map[string]string{}
				}
				d.CredentialAbout[name] = v
			}
		}
	}
	slices.Sort(d.Credentials)
	return d, nil
}

// Seed gives a box its disk from an OCI image. The image is resolved to
// its ID and unpacked once per ID (see Images); the box's disk is a clone
// of that, grown to sizeBytes, and the box takes the image's defaults.
// A clone can't shrink, so sizeBytes under the image's disk is an error.
func (s Store) Seed(ctx context.Context, b *Record, sizeBytes int64) error {
	s.op(api.OpSeeding)
	return s.seed(ctx, b, s.volume(b.Name, Root), sizeBytes)
}

// seed makes vol, a new disk for b, as Seed describes.
func (s Store) seed(ctx context.Context, b *Record, vol string, sizeBytes int64) (err error) {
	ref := cmp.Or(b.Pinned, b.Image)
	defer func() { err = withoutBody(ref, err) }()
	log.Printf("resolving %s", ref)
	img, err := pull(ref, crane.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	id, err := img.ConfigName()
	if err != nil {
		return err
	}
	b.ImageID = id.String()
	unlock, err := s.Images.lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	rec, imageSize, err := s.Images.get(ctx, img, id)
	if err != nil {
		return err
	}
	b.Defaults = rec.Defaults
	if sizeBytes < imageSize {
		return fmt.Errorf("DiskSize= is smaller than the image needs (%s)", mib(imageSize))
	}
	snap := s.Images.snapshot(id)
	log.Printf("cloning %s to %s", snap, vol)
	if err := makeVolume(vol, "clone", "-o", "volmode=dev", snap, vol); err != nil {
		return err
	}
	if _, err := grow(vol, sizeBytes, func(string) {}); err != nil {
		return err
	}
	return s.Images.used(id, rec)
}

// unpack writes img's filesystem to vol, a new zvol of the size the tree
// needs, and returns the image's defaults and disk size.
func unpack(ctx context.Context, img v1.Image, tmp, vol string) (Defaults, int64, error) {
	cfg, err := img.ConfigFile()
	if err != nil {
		return Defaults{}, 0, err
	}
	d, err := parseDefaults(cfg)
	if err != nil {
		return d, 0, err
	}
	if layers, err := img.Layers(); err == nil {
		var compressed int64
		for _, l := range layers {
			n, _ := l.Size()
			compressed += n
		}
		log.Printf("downloading and unpacking %d layers (%s compressed)", len(layers), mib(compressed))
	}

	scratch, err := os.MkdirTemp(tmp, filepath.Base(vol)+".seed-")
	if err != nil {
		return d, 0, err
	}
	defer os.RemoveAll(scratch)

	// mutate.Extract yields the flattened filesystem with whiteouts applied.
	// GNU tar defers symlink creation, so entries can't write outside scratch.
	checked := &checkedImage{Image: img, want: cfg.RootFS.DiffIDs}
	layers := mutate.Extract(checked)
	defer layers.Close()
	pr := &progressReader{r: layers, last: time.Now()}
	untar := exec.CommandContext(ctx, "tar", "-x", "-p", "--numeric-owner", "--xattrs", "--xattrs-include=*", "-C", scratch)
	untar.Stdin = pr
	if out, err := untar.CombinedOutput(); err != nil {
		return d, 0, fmt.Errorf("unpack image: %w: %s", err, out)
	}
	if err := checked.done(); err != nil {
		return d, 0, fmt.Errorf("unpack image: %w", err)
	}
	log.Printf("unpacked %s", mib(pr.n))

	if err := prepare(scratch, &d); err != nil {
		return d, 0, err
	}
	size, err := treeSize(scratch)
	if err != nil {
		return d, 0, err
	}
	log.Printf("writing a %s ext4 disk to %s", mib(size), vol)
	return d, size, formatExt4(ctx, vol, size, "-q", "-F", "-L", "cradle-root", "-d", scratch)
}

// pull fetches ref from its registry, or, if ref is an absolute path,
// reads it from that file: an uncompressed `docker save` tarball, such as
// the flake's dockerTools images with compressor = "none".
func pull(ref string, opts ...crane.Option) (v1.Image, error) {
	if filepath.IsAbs(ref) {
		return crane.Load(ref)
	}
	opts = append(opts, crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: runtime.GOARCH}))
	return crane.Pull(ref, opts...)
}

// prepare picks the image's mode and readies the tree for any workload:
// an empty machine-id and no hostname/hosts (agent.WriteNetConfig writes
// them on start). All writes go through os.Root to block symlink escapes.
func prepare(scratch string, d *Defaults) error {
	root, err := os.OpenRoot(scratch)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := pickMode(root, d); err != nil {
		return err
	}
	if err := root.Mkdir("etc", 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	for _, name := range []string{"etc/hostname", "etc/hosts"} {
		if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return agent.ReplaceFile(root, "etc/machine-id", "")
}

// pickMode settles what runs b.Init: an init (named init or systemd)
// becomes PID 1, any other command runs under cradle-init, and an image
// with neither a command nor /sbin/init gets pause mode.
func pickMode(root *os.Root, b *Defaults) error {
	if len(b.Init) == 0 {
		if _, err := root.Lstat("sbin/init"); err != nil {
			b.Mode = "pause"
			return nil
		}
		b.Init = []string{"/sbin/init"}
	}
	if b.Mode = ModeFor(b.Init); b.Mode == "command" {
		return nil
	}
	if _, err := root.Lstat(strings.TrimPrefix(b.Init[0], "/")); err != nil {
		return fmt.Errorf("init %s not found in image: %w", b.Init[0], err)
	}
	return nil
}

// ModeFor is the mode a command gets when nothing asks for one: an init
// (named init or systemd) becomes PID 1, anything else runs under
// cradle-init like a container.
func ModeFor(init []string) string {
	if base := filepath.Base(init[0]); base == "init" || base == "systemd" {
		return ""
	}
	return "command"
}

type progressReader struct {
	r    io.Reader
	n    int64
	last time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.n += int64(n)
	if time.Since(p.last) >= 5*time.Second {
		log.Printf("unpacked %s", mib(p.n))
		p.last = time.Now()
	}
	return n, err
}

func mib(n int64) string { return fmt.Sprintf("%d MiB", n>>20) }
