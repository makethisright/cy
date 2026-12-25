// Command cradle-wg creates or removes a WireGuard interface from a
// wg-quick file, in the netns it runs in. It is meant for a unit of a
// service with Exit=, and needs CAP_NET_ADMIN, ip and wg. It adds no
// routes: cradle does that once the unit is active.
package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/makethisright/cradle/internal/render"
)

const usage = "usage: cradle-wg up <interface> <wg-quick file> | cradle-wg down <interface>"

func main() {
	log.SetFlags(0)
	var err error
	switch args := os.Args[1:]; {
	case len(args) == 3 && args[0] == "up":
		var data []byte
		if data, err = os.ReadFile(args[2]); err == nil {
			err = up(run, args[1], string(data))
		}
	case len(args) == 2 && args[0] == "down":
		if _, gone := net.InterfaceByName(args[1]); gone == nil {
			err = run(render.Step{Args: []string{"ip", "link", "del", args[1]}})
		}
	default:
		log.Fatal(usage)
	}
	if err != nil {
		log.Fatal(err)
	}
}

// up replaces ifname, which a failed stop may have left, with the tunnel
// in data. If that fails, it leaves no interface.
func up(run func(render.Step) error, ifname, data string) error {
	t, err := render.ParseWGQuick(data)
	if err != nil {
		return err
	}
	if len(t.DNS) > 0 {
		log.Printf("ignoring DNS = %s: set the service's DNS= to use it", strings.Join(t.DNS, ", "))
	}
	p := t.Interface(ifname)
	remove := func() {
		for _, s := range p.Down {
			run(s) // fails if there is no interface
		}
	}
	remove()
	for _, s := range p.Up {
		if err := run(s); err != nil {
			remove()
			return err
		}
	}
	return nil
}

func run(s render.Step) error {
	cmd := exec.Command(s.Args[0], s.Args[1:]...)
	cmd.Stdin = strings.NewReader(s.Stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", strings.Join(s.Args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
