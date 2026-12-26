package units

import (
	"fmt"
	"slices"
	"strings"

	"github.com/makethisright/cradle/internal/sh"
)

// Systemctl runs systemctl with args.
type Systemctl func(args ...string) error

// Real is the host's Systemctl.
func Real(args ...string) error { return sh.Run("systemctl", args...) }

// Do has systemctl do verb to units. Without wait, it returns when systemd has
// accepted it.
func (s Systemctl) Do(verb string, wait bool, units ...string) error {
	args := []string{verb}
	if !wait {
		args = append(args, "--no-block")
	}
	return s(slices.Concat(args, units)...)
}

// States returns the ActiveState of each of units, which is inactive for one
// that doesn't exist.
func States(units ...string) ([]string, error) {
	if len(units) == 0 {
		return nil, nil
	}
	out, err := sh.Output("systemctl", append([]string{"show", "--property=ActiveState", "--value", "--"}, units...)...)
	if err != nil {
		return nil, err
	}
	states := strings.Fields(out)
	if len(states) != len(units) {
		return nil, fmt.Errorf("systemctl show: %d states for %d units", len(states), len(units))
	}
	return states, nil
}
