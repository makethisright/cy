// Package auth has who sent a request to the proxy, and what they may do. A
// Method finds out the first, and Grants say the second. Methods know nothing
// about boxes, and grants nothing about HTTP.
package auth

import (
	"net/http"
	"slices"
	"time"
)

// Method is one way for a request to say who sent it.
type Method interface {
	// Authenticate returns nil if r has no credential of this method.
	// Otherwise the result is final, and no other method is asked.
	Authenticate(r *http.Request) *Result
	// Strip removes every credential of this method from a request to a box.
	Strip(h http.Header)
}

// LoginMethod is a Method that browsers can sign in with.
type LoginMethod interface {
	Method
	Name() string  // in URLs
	Label() string // on the login page
	// Field is the form field that the login page asks for, and posts to
	// ServeLogin. If it is empty, the page has a link to ServeLogin instead.
	Field() string
	// ServeLogin answers below /__cradle/login/<name>/ on the root domain, as
	// often as it needs to. It calls done once it knows who it is, and until
	// when (zero: no end). If it returns an error, it has answered nothing,
	// and the visitor sees the login page with the error.
	ServeLogin(w http.ResponseWriter, r *http.Request, done func(Identity, time.Time)) error
}

// Result is what a Method finds in a request.
type Result struct {
	Identities []Identity
	Err        error // the credential is this method's, but is not valid
	// Ambient is set if browsers add the credential by themselves. The proxy
	// then refuses requests that another origin started.
	Ambient bool
}

// Identity is who sent a request.
type Identity struct {
	ID string `json:"id"` // <method>:<who>
	// Groups are only those that grants can be to: everyone that a browser is
	// signed in as has to fit in a cookie.
	Groups []string `json:"groups,omitempty"`
}

// The actions of a Grant.
const (
	Open    = "open"    // open exposed ports
	Approve = "approve" // approve the access requests of the tenant's boxes
	Admin   = "admin"   // use the tenant's admin panel
)

// Grant lets an identity do something at an endpoint: for every box of the
// tenant, or for one box (Box), or for one named port of it (Box and Port).
type Grant struct {
	To       string    `json:"to"` // an identity's ID, or one of its groups
	Action   string    `json:"action"`
	Endpoint string    `json:"endpoint"`
	Tenant   string    `json:"tenant"`
	Box      string    `json:"box,omitempty"` // its full name
	Port     string    `json:"port,omitempty"`
	Expires  time.Time `json:"expires,omitzero"` // zero: never
}

// Live reports whether something that expires then still works. Zero is never.
func Live(expires time.Time) bool { return expires.IsZero() || time.Now().Before(expires) }

// Opens reports whether g is for opening port of box, which is in tenant.
func (g Grant) Opens(tenant, box, port string) bool {
	return g.Action == Open && g.Tenant == tenant && (g.Box == "" || g.Box == box && (g.Port == "" || g.Port == port))
}

// Holder returns the first of who that g is for.
func (g Grant) Holder(who []Identity) (id Identity, ok bool) {
	i := slices.IndexFunc(who, func(id Identity) bool { return id.ID == g.To || slices.Contains(id.Groups, g.To) })
	if i < 0 {
		return id, false
	}
	return who[i], true
}
