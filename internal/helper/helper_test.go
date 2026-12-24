package helper

import (
	"bufio"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// An answer that comes too late must not pass for the next request's.
func TestLateAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ours, theirs := net.Pipe()
		done := make(chan bool)
		go func() {
			defer close(done)
			in := bufio.NewScanner(theirs)
			for in.Scan() {
				time.Sleep(timeout + time.Second)
				theirs.Write([]byte("\n"))
			}
		}()
		c := NewClient(ours)
		for range 2 {
			if err := c.Call("x"); !errors.Is(err, ErrLost) {
				t.Errorf("got %v, want ErrLost", err)
			}
		}
		<-done
	})
}
