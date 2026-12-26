// Package auth has who sent a request to the proxy, and what they may do.
package auth

import (
	"crypto/sha256"
	"encoding/hex"
)

// Identity is who sent a request.
type Identity struct {
	ID string `json:"id"` // token:<its hash>
}

// OfToken is the identity of whoever has the token with that hash.
func OfToken(hash string) Identity { return Identity{ID: "token:" + hash} }

// Hash is what the proxy gets of a token's secret.
func Hash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Scope is what a token opens: every exposed port of the tenant's boxes,
// or of one box (Box), or one named port of it (Box and Port).
//
// With Approve, it opens nothing, and approves the access requests of the
// tenant's boxes instead (see docs/specs/access-requests.md).
type Scope struct {
	Tenant  string `json:"tenant"`
	Box     string `json:"box,omitempty"` // its full name
	Port    string `json:"port,omitempty"`
	Approve bool   `json:"approve,omitempty"`
}

// Covers reports whether s opens port of box, which is in tenant.
func (s Scope) Covers(tenant, box, port string) bool {
	return !s.Approve && s.Tenant == tenant && (s.Box == "" || s.Box == box && (s.Port == "" || s.Port == port))
}

// String is s like its hosts: the tenant, the box, or <port>.<box>.
func (s Scope) String() string {
	switch {
	case s.Approve:
		return "approver of tenant " + s.Tenant
	case s.Box == "":
		return "tenant " + s.Tenant
	case s.Port == "":
		return "box " + s.Box
	}
	return "port " + s.Port + "." + s.Box
}
