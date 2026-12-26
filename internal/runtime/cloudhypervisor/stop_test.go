package cloudhypervisor

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/makethisright/cradle/internal/driver"
)

// While a guest boots, its agent doesn't answer, and then its PID 1 ignores
// the request. Stop asks until the guest powers off.
func TestStopWhileBooting(t *testing.T) {
	m := &driver.Machine{RunDir: t.TempDir()}
	vmm := exec.Command("sleep", "60")
	vmm.Args[0] = "path=" + socket(m)
	if err := vmm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vmm.Process.Kill() })
	if err := os.WriteFile(pidFile(m), []byte(strconv.Itoa(vmm.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	for !(Runtime{}).Running(m) { // its arguments show in /proc a moment later
		time.Sleep(time.Millisecond)
	}
	ln, err := net.Listen("unix", vsock(m))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	asked := make(chan []string, 1)
	go func() {
		var reqs []string
		for i := range 3 {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if i > 0 { // Cloud Hypervisor hangs up if nothing listens in the guest
				r := bufio.NewReader(conn)
				r.ReadString('\n') // CONNECT <port>
				fmt.Fprint(conn, "OK 1\n")
				if req, err := http.ReadRequest(r); err == nil {
					reqs = append(reqs, req.Method+" "+req.URL.Path)
				}
				fmt.Fprint(conn, "HTTP/1.1 204 No Content\r\n\r\n")
			}
			conn.Close()
		}
		asked <- reqs
		vmm.Process.Kill() // the guest powers off
		vmm.Wait()
	}()

	if err := (Runtime{}).Stop(m); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-asked:
		if want := []string{"POST /poweroff", "POST /poweroff"}; !slices.Equal(got, want) {
			t.Errorf("asked the agent for %q, want %q", got, want)
		}
	default:
		t.Error("the VM was killed before it was asked again")
	}
}
