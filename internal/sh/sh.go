// Package sh runs host commands, folding their output into errors, and
// quotes arguments for a POSIX shell.
package sh

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Run executes a command and folds its output into the error.
func Run(name string, args ...string) error {
	return RunContext(context.Background(), name, args...)
}

// RunContext is Run, but kills the command when ctx ends.
func RunContext(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Output runs a command and returns its trimmed stdout.
func Output(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Quote joins args into one string a POSIX shell splits back into args.
func Quote(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(q, " ")
}
