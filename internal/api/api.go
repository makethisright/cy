// Package api is the wire format between the cradle CLI and the daemon:
// JSON over HTTP on a unix socket.
//
// There is no authentication beyond the socket's file permissions (root
// only by default, or root and the daemon's --group). Expect that to
// change before the socket is ever exposed beyond the host.
//
// Boxes, networks and services are objects: lists of settings that package
// conf checks. {kind} is box, network or service, and {name} is a full
// name (<name>.<tenant>, or <name> in the default tenant). A change is
// applied to the host before the daemon answers.
//
//	GET    /v1/tenants                     → []string
//	POST   /v1/tenants/{name}
//	DELETE /v1/tenants/{name}
//	GET    /v1/objects/{kind}[?tenant=<t>] → []Object
//	GET    /v1/objects/{kind}/{name}       → Object
//	POST   /v1/objects/{kind}/{name}       []Setting → Changed; the object must be new
//	PATCH  /v1/objects/{kind}/{name}       Patch → Changed
//	DELETE /v1/objects/{kind}/{name}[?purge=yes]  → Changed; a box's disks, credentials and tokens stay unless purged
//	PUT    /v1/objects/{kind}/{name}/routes  Attach → Changed
//	DELETE /v1/objects/{kind}/{name}/routes?service=<s>[&name=<n>...]  → Changed; all routes to s if no n is given
//	GET    /v1/units/{kind}/{name}         → conf.Config, for `cradle run` to start the unit with
//
//	GET    /v1/boxes                 → []Box
//	POST   /v1/boxes/{name}/start    systemctl start cradle-box@<name>
//	POST   /v1/boxes/{name}/stop     systemctl stop cradle-box@<name>
//	POST   /v1/boxes/{name}/restart  systemctl restart cradle-box@<name>
//	PUT    /v1/boxes/{name}/route    Expose → Exposed
//	DELETE /v1/boxes/{name}/route
//	POST   /v1/boxes/{name}/exec     Exec, then 101 and raw terminal bytes both ways
//	POST   /v1/boxes/{name}/console  101, then the console log's tail and new output; input goes to the console
//	POST   /v1/boxes/{name}/reseed   Reseed; restarts the box if it runs
//	GET    /v1/boxes/{name}/export[?credentials=yes]  → the box as an export file (package archive)
//	POST   /v1/boxes/import[?name=<n>][&machine_id=new][&host_keys=new]  an export file → Imported
//	PUT    /v1/state/{kind}/{name}   State, from a workload's supervisor (root only)
//	POST   /v1/images/prune          Prune → Pruned
//	GET    /v1/tokens[?box=<b>[&port=<p>]]  → []Token, those that open b (or its port p)
//	POST   /v1/tokens                NewToken → Token
//	POST   /v1/tokens/{id}/expire    Expire
//	DELETE /v1/tokens/{id}
//
//	GET    /v1/requests[?tenant=<t>]    → []Request, newest first
//	POST   /v1/requests/{id}/approve    → Request
//	POST   /v1/requests/{id}/deny       → Request
//	GET    /v1/policies/{tenant}        → Policy
//	PUT    /v1/policies/{tenant}        Policy
//	DELETE /v1/policies/{tenant}
//
// Errors come back as a non-2xx status with an Error body, except inside
// the exec and console streams.
package api

import "time"

const DefaultSocket = "/run/cradle/cradle.sock"

// Setting is one key of an object. Some keys can repeat, such as Env.
type Setting struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Object is a box, network or service as it was declared. Error is why it
// can't be used, if it can't.
type Object struct {
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	Settings []Setting `json:"settings"`
	Error    string    `json:"error,omitempty"`
}

// Patch replaces the values of each key in it. An empty list removes the
// key.
type Patch map[string][]string

// Attach adds a route to Service, which is in the same tenant, for each of
// Names: DNS names, or "default" for everything else. Without Names, the
// route to an exit is for "default", and to any other service for
// <service>.cyac.internal. A route for "default" to another service is only
// changed if Replace is set.
type Attach struct {
	Service string   `json:"service"`
	Names   []string `json:"names,omitempty"`
	Replace bool     `json:"replace,omitempty"`
}

// Changed answers a change of an object. Restart lists the running boxes
// that only follow it once they restart.
type Changed struct {
	Restart []string `json:"restart,omitempty"`
}

type Box struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	Network string `json:"network"`
	IP      string `json:"ip"`
	State   State  `json:"state"`
	Route   *Route `json:"route,omitempty"`
	// Metrics is what the box's agent last answered: the daemon asks every
	// running VM every 10 seconds. Nil until the first answer of a run.
	Metrics *Metrics `json:"metrics,omitempty"`
	// Unresponsive is set on a running VM whose agent hasn't answered for
	// 30 seconds: its guest hangs, or is too busy to answer. Nothing acts
	// on it yet.
	Unresponsive bool `json:"unresponsive,omitempty"`
}

// State is what a box is doing, as its supervisor (the
// `cradle run` its unit runs) last said. Phase is one of the phases below;
// while it is Starting or Stopping, Op says what with, if anything takes
// long enough to say. A workload no supervisor has spoken for is Stopped,
// or Running if its runtime says so.
//
// A workload that failed to start, or whose cleanup failed, keeps the
// Error while it stops, until it next starts or the daemon restarts.
type State struct {
	Phase string    `json:"phase"`
	Op    string    `json:"op,omitempty"`
	Error string    `json:"error,omitempty"`
	Since time.Time `json:"since,omitzero"` // when Phase or Op last changed
}

const (
	Stopped  = "stopped"
	Starting = "starting"
	Running  = "running"
	Stopping = "stopping"
)

// Ops, by the phase they come in.
const (
	OpSeeding   = "seeding"         // Starting: a first disk from the image
	OpReseeding = "reseeding"       // Starting: a new disk from the image
	OpResizing  = "resizing"        // Starting: a disk grows to its DiskSize=/DataSize=
	OpVolumes   = "filling volumes" // Starting: a data disk made, or new volumes filled
	OpBooting   = "booting"         // Starting: its network, then the runtime
	OpShutdown  = "shutting down"   // Stopping: the runtime stops it
	OpCleanup   = "cleaning up"     // Stopping: its runtime's and network's leftovers
)

type Route struct {
	Hosts     map[string]int    `json:"hosts"`                // host → port in the box
	URLs      map[string]string `json:"urls"`                 // host → URL
	Public    []string          `json:"public,omitempty"`     // hosts that take no token
	Endpoints map[string]string `json:"endpoints,omitempty"`  // host → endpoint name
	Ports     map[string]int    `json:"ports,omitempty"`      // logical port name → port in the box
	PortNames map[string]string `json:"port_names,omitempty"` // host → logical port name
}

// Metrics is what a running VM's agent last measured in it. The
// guest reports these numbers itself, so they are its word, not the
// host's: the daemon checks only that they are consistent.
type Metrics struct {
	At   time.Time  `json:"at"`   // when the daemon asked
	Load [3]float64 `json:"load"` // 1, 5 and 15 minute load averages
	// Memory in bytes, from the guest's /proc/meminfo: MemTotal and
	// MemAvailable, what the guest can still hand out without swapping.
	// A balloon, if the VM ever gets one, would shrink both.
	MemTotal     uint64 `json:"mem_total"`
	MemAvailable uint64 `json:"mem_available"`
	// Disks are the root disk, and the data disk if the box has volumes,
	// by "root" and "data".
	Disks map[string]Disk `json:"disks"`
}

// Disk is a filesystem's size and what is free on it, in bytes. Free is
// what unprivileged users can still write: df's Avail.
type Disk struct {
	Size uint64 `json:"size"`
	Free uint64 `json:"free"`
}

// BoxInfo is what a running box learns about itself, in
// /run/cyac/box.json: its names, and where the proxy serves its named
// ports. It holds no tokens.
type BoxInfo struct {
	Name     string             `json:"name"` // within its tenant
	Tenant   string             `json:"tenant"`
	Domain   string             `json:"domain"`   // the root domain
	Internal string             `json:"internal"` // its name in cradle's DNS
	Ports    map[string]BoxPort `json:"ports"`    // by name; none until exposed
}

// BoxPort is one exposed named port: the port in the box, and where the
// proxy serves it. When served by multiple active endpoints, Hosts and
// URLs list all of them while Host and URL hold the primary one.
type BoxPort struct {
	Port  int      `json:"port"`
	Host  string   `json:"host"`
	URL   string   `json:"url"`
	Hosts []string `json:"hosts,omitempty"`
	URLs  []string `json:"urls,omitempty"`
}

// Expose adds ports to the box's route, or changes them; the route's
// other ports stay as they are (DELETE the route, with ?port=<name>, to
// remove ports). Each named port answers at <name>.<box>.<root domain>.
// The image's default exposes (see box.Record.Expose) join the route if it
// doesn't have them yet.
//
// Public makes every port in Ports take no token at all: anyone may use
// them. Without it, they take a token again.
// Edges sets the exact endpoints for the exposed ports (empty: ["local"]).
type Expose struct {
	Ports  map[string]int `json:"ports"`
	Public bool           `json:"public,omitempty"`
	Edges  []string       `json:"edges,omitempty"`
}

// Exposed answers Expose.
type Exposed struct {
	Hosts map[string]Host `json:"hosts"`
}

// Host is one exposed host: its URL, the port in the box, how many live
// tokens open it, whether it takes none, and which endpoint serves it.
type Host struct {
	URL      string `json:"url"`
	Port     int    `json:"port"`
	Tokens   int    `json:"tokens"`
	Public   bool   `json:"public,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

// Token opens exposed hosts: every one of a tenant's boxes, or one box
// (Box, by full name), or one named port of it (Box and Port).
type Token struct {
	ID      int64     `json:"id"`
	Tenant  string    `json:"tenant"`
	Box     string    `json:"box,omitempty"`
	Port    string    `json:"port,omitempty"`
	Edges   []string  `json:"edges,omitempty"`
	Approve bool      `json:"approve,omitempty"` // approves access requests, and opens nothing
	Secret  string    `json:"secret"`
	Note    string    `json:"note,omitempty"`
	Created time.Time `json:"created"`
	Expires time.Time `json:"expires,omitzero"` // zero: never
	// Login is a link that logs a browser in with it.
	Login string `json:"login"`
	// Hosts are the exposed hosts it opens now, as URLs.
	Hosts []string `json:"hosts"`
}

// NewToken makes a token: for every box of Tenant, or for Box (a full
// name, which says the tenant), or for one named port of it. With Approve,
// it approves the access requests of Tenant instead.
type NewToken struct {
	Tenant  string    `json:"tenant,omitempty"`
	Box     string    `json:"box,omitempty"`
	Port    string    `json:"port,omitempty"`
	Edges   []string  `json:"edges,omitempty"`
	Approve bool      `json:"approve,omitempty"`
	Note    string    `json:"note,omitempty"`
	Expires time.Time `json:"expires,omitzero"` // zero: never
}

// Expire makes a token stop working at At (now, if zero); it stays listed
// until deleted.
type Expire struct {
	At time.Time `json:"at,omitzero"`
}

// Reseed seeds the box's disk again from its Image= on its next start,
// if that now names another image (a tag that moved), or always with
// Force. It overrides Root=keep. While the last reseed's old disk holds
// data not yet copied to the volumes, it is refused unless Destructive is
// set along with Force, which discards that data.
type Reseed struct {
	Force       bool `json:"force,omitempty"`
	Destructive bool `json:"destructive,omitempty"`
}

// Prune destroys the unpacked images no workload was seeded from since
// Before and no disk is cloned from. A workload that names one again
// unpacks it again.
type Prune struct {
	Before time.Time `json:"before"`
}

// Pruned lists the IDs of the images a Prune destroyed.
type Pruned struct {
	Images []string `json:"images"`
}

// Imported names the box an import made.
type Imported struct {
	Name string `json:"name"`
}

// Exec starts a command on a pty in the box. Rows and Cols set the initial
// terminal size. It runs as the image's login user, if it named one,
// unless Root is set.
type Exec struct {
	Args []string `json:"args"`
	Root bool     `json:"root,omitempty"`
	Rows uint16   `json:"rows,omitempty"`
	Cols uint16   `json:"cols,omitempty"`
	Term string   `json:"term,omitempty"` // the client's $TERM
}

// ExecUpgrade is the Upgrade token for the exec stream.
const ExecUpgrade = "cradle-exec"

// ConsoleUpgrade is the Upgrade token for the console stream.
const ConsoleUpgrade = "cradle-console"

type Error struct {
	Error string `json:"error"`
}

// Credential is a stored credential, without its contents: a file a box
// whose image asks for Name gets at /run/cyac/credentials/<Name>. With a
// Box, only that box gets it, over the tenant's of the same name.
type Credential struct {
	Tenant   string    `json:"tenant"`
	Box      string    `json:"box,omitempty"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// CredentialSlot is a credential a box's image asks for (GET
// /v1/boxes/{name}/credentials): About is what the image's label says
// about it, and From whose credential of that name the box gets, "box"
// or "tenant", or "" if none.
type CredentialSlot struct {
	Name  string `json:"name"`
	About string `json:"about,omitempty"`
	From  string `json:"from,omitempty"`
}

// SetCredential stores credential {name} (PUT /v1/credentials/{name}): for
// Box, or for every box of Tenant. A Box needs no Tenant. DELETE with
// ?box= or ?tenant= removes it.
type SetCredential struct {
	Tenant string `json:"tenant,omitempty"`
	Box    string `json:"box,omitempty"`
	Data   []byte `json:"data"`
}

// EndpointStatus describes a registered proxy endpoint (local or remote edge).
type EndpointStatus struct {
	Name     string        `json:"name"`
	Domain   string        `json:"domain,omitempty"`
	Active   bool          `json:"active"`
	Sessions int           `json:"sessions,omitempty"`
	RTT      time.Duration `json:"rtt,omitempty"`
}

// EdgeAttach attaches or updates a remote edge endpoint on the daemon.
type EdgeAttach struct {
	Domain   string        `json:"domain"`
	Sessions int           `json:"sessions,omitempty"`
	RTT      time.Duration `json:"rtt,omitempty"`
}
