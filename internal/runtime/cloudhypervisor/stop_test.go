package cloudhypervisor

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/makethisright/cradle/internal/driver"
)

// Stop asks again while the agent of a guest that is still booting doesn't
// answer, instead of killing the VM after stopTimeout.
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
	ln, err := net.Listen("unix", vsock(m))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	asked := make(chan string, 1)
	go func() {
		// Cloud Hypervisor hangs up if nothing listens in the guest.
		if conn, err := ln.Accept(); err == nil {
			conn.Close()
		}
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := bufio.NewReader(conn)
		r.ReadString('\n') // CONNECT <port>
		fmt.Fprint(conn, "OK 1\n")
		req, err := http.ReadRequest(r)
		if err != nil {
			return
		}
		asked <- req.Method + " " + req.URL.Path
		fmt.Fprint(conn, "HTTP/1.1 204 No Content\r\n\r\n")
		vmm.Process.Kill() // the guest powers off
		vmm.Wait()
	}()

	if err := (Runtime{}).Stop(m); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-asked:
		if got != "POST /poweroff" {
			t.Errorf("asked the agent for %s", got)
		}
	default:
		t.Error("the VM was killed without asking its agent again")
	}
}
