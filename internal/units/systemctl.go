package units

import "github.com/makethisright/cradle/internal/sh"

// Systemctl runs systemctl with args.
type Systemctl func(args ...string) error

// Real is the host's Systemctl.
func Real(args ...string) error { return sh.Run("systemctl", args...) }
