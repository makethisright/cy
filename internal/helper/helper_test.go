package helper

import (
	"errors"
	"net"
	"testing"
)

// An answer that comes too late must not pass for the next request's.
func TestLostConnection(t *testing.T) {
	ours, theirs := net.Pipe()
	theirs.Close()
	c := NewClient(ours)
	for range 2 {
		if err := c.Call("x"); !errors.Is(err, ErrLost) {
			t.Errorf("got %v, want ErrLost", err)
		}
	}
}
