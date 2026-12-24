package render

import (
	"fmt"
	"time"

	"github.com/makethisright/cy/internal/conf"
)

// The sets in a box's table (see docs/specs/egress-audit.md), and how long
// their entries last. The resolver's helper adds to Resolved and reads
// Unresolved, whose entries are address, protocol and port.
const (
	Resolved      = "resolved"
	ResolvedFor   = 24 * time.Hour // since the last lookup or packet
	Unresolved    = "unresolved"
	UnresolvedFor = time.Hour // since the first packet
)

// egress is the sets, and the rules for what a box on n sends. A
// connection to an address that the box didn't look up is recorded, and
// dropped if n enforces it. Ports 53 and 853 then still reach the router,
// which rejects them, so that a client with a resolver of its own fails at
// once. The port is 0 for protocols that have none.
//
// Only a packet's first fragment is recorded, as the others have no ports.
// The router reassembles packets, so it forwards nothing without the first.
func egress(n *conf.Network) string {
	laterFragment, verdict := "accept", ""
	if n.Egress == conf.Enforce {
		laterFragment = "drop"
		verdict = "\t\tmeta l4proto { tcp, udp } th dport { 53, 853 } accept\n\t\tdrop\n"
	}
	return fmt.Sprintf(`	set %[1]s {
		type ipv4_addr
		flags dynamic,timeout
		timeout %[2]ds
		size 65536
	}
	set %[3]s {
		type ipv4_addr . inet_proto . inet_service
		flags dynamic,timeout
		timeout %[4]ds
		size 1024
	}
	chain egress {
		ip daddr { %[5]s, %[6]s, 224.0.0.0/4, 255.255.255.255 } accept
		ip daddr @%[1]s update @%[1]s { ip daddr } accept
		ip frag-off & 0x1fff != 0 %[8]s
		meta l4proto { tcp, udp } add @%[3]s { ip daddr . meta l4proto . th dport }
		meta l4proto != { tcp, udp } add @%[3]s { ip daddr . meta l4proto . 0 }
%[7]s	}
`, Resolved, int(ResolvedFor.Seconds()), Unresolved, int(UnresolvedFor.Seconds()), n.Prefix(), conf.VIPRange, verdict, laterFragment)
}
