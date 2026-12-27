package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// InternalCAPath is where the daemon writes the internal CA certificate inside
// each running box. Writing or removing this path via the guest agent also
// updates the box's system CA trust store.
const InternalCAPath = "/run/cyac/ca.crt"

const (
	caBeginMarker = "# BEGIN CRADLE INTERNAL CA"
	caEndMarker   = "# END CRADLE INTERNAL CA"
)

// anchorPaths are distro CA anchor directories where placing a .crt file
// preserves trust across update-ca-certificates / update-ca-trust runs.
var anchorPaths = []string{
	"usr/local/share/ca-certificates/cradle-internal.crt",
	"etc/pki/ca-trust/source/anchors/cradle-internal.crt",
	"etc/ca-certificates/trust-source/anchors/cradle-internal.crt",
}

// bundlePaths are standard system CA bundle files checked by OpenSSL, curl,
// Go, Python, and other TLS clients across Linux distributions.
var bundlePaths = []string{
	"etc/ssl/certs/ca-certificates.crt",
	"etc/pki/tls/certs/ca-bundle.crt",
	"etc/ssl/ca-bundle.pem",
	"etc/ssl/cert.pem",
}

// InstallCA installs (or removes, when pemData is empty) the cradle internal CA
// certificate into the system trust store under rootDir. Read-only files and
// missing directories are skipped so boot and file sync never fail on minimal
// or immutable images (such as NixOS).
func InstallCA(rootDir string, pemData []byte) error {
	trimmed := bytes.TrimSpace(pemData)
	var block []byte
	if len(trimmed) > 0 {
		block = make([]byte, 0, len(caBeginMarker)+len(trimmed)+len(caEndMarker)+4)
		block = append(block, caBeginMarker...)
		block = append(block, '\n')
		block = append(block, trimmed...)
		block = append(block, '\n')
		block = append(block, caEndMarker...)
		block = append(block, '\n')
	}

	var errs []error
	for _, rel := range anchorPaths {
		dst := filepath.Join(rootDir, rel)
		parent := filepath.Dir(dst)
		if st, err := os.Stat(parent); err != nil || !st.IsDir() {
			continue
		}
		if len(trimmed) == 0 {
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) && !isReadOnly(err) {
				errs = append(errs, err)
			}
			continue
		}
		cert := append(append([]byte(nil), trimmed...), '\n')
		if existing, err := os.ReadFile(dst); err == nil && bytes.Equal(existing, cert) {
			continue
		}
		if err := writeFileOrSkipRO(dst, cert, 0o644); err != nil {
			errs = append(errs, err)
		}
	}

	var seen []os.FileInfo
	for _, rel := range bundlePaths {
		target, ok := resolveInside(rootDir, rel)
		if !ok {
			continue
		}
		fi, err := os.Stat(target)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		dup := false
		for _, prev := range seen {
			if os.SameFile(prev, fi) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen = append(seen, fi)
		if err := updateBundle(target, block, fi.Mode().Perm()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resolveInside resolves rel under rootDir (following symlinks inside rootDir)
// and rejects paths that escape rootDir.
func resolveInside(rootDir, rel string) (string, bool) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", false
	}
	p := filepath.Join(absRoot, rel)
	for range 16 {
		fi, err := os.Lstat(p)
		if err != nil {
			return "", false
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return p, withinRoot(absRoot, p)
		}
		link, err := os.Readlink(p)
		if err != nil {
			return "", false
		}
		if filepath.IsAbs(link) {
			p = filepath.Join(absRoot, link)
		} else {
			p = filepath.Join(filepath.Dir(p), link)
		}
		p = filepath.Clean(p)
		if !withinRoot(absRoot, p) {
			return "", false
		}
	}
	return "", false
}

func withinRoot(absRoot, p string) bool {
	if absRoot == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == absRoot || strings.HasPrefix(p, absRoot+string(filepath.Separator))
}

func updateBundle(path string, block []byte, mode os.FileMode) error {
	orig, err := os.ReadFile(path)
	if err != nil {
		if isReadOnly(err) || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	updated := spliceCABlock(orig, block)
	if bytes.Equal(orig, updated) {
		return nil
	}
	if mode == 0 {
		mode = 0o644
	}
	return writeFileOrSkipRO(path, updated, mode)
}

// spliceCABlock strips any existing cradle internal CA block from orig and
// appends block if non-empty.
func spliceCABlock(orig, block []byte) []byte {
	s := string(orig)
	for {
		start := strings.Index(s, caBeginMarker)
		if start < 0 {
			break
		}
		end := strings.Index(s[start:], caEndMarker)
		if end < 0 {
			break
		}
		after := start + end + len(caEndMarker)
		if after < len(s) && s[after] == '\n' {
			after++
		}
		s = s[:start] + s[after:]
	}
	out := []byte(s)
	if len(block) == 0 {
		return out
	}
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, block...)
}

func writeFileOrSkipRO(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cradle-ca-*")
	if err != nil {
		if isReadOnly(err) {
			return nil
		}
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		if isReadOnly(err) {
			return nil
		}
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		if isReadOnly(err) {
			return nil
		}
		return err
	}
	renamed = true
	return nil
}

func isReadOnly(err error) bool {
	return errors.Is(err, syscall.EROFS) || errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES)
}
