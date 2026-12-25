package api

import "time"

// Request is a box asking for routes from its network to a service (see
// docs/specs/access-requests.md). Box, Network and Service are full names.
type Request struct {
	ID      int64     `json:"id"`
	Box     string    `json:"box"`
	Network string    `json:"network"`
	Service string    `json:"service"`
	Names   []string  `json:"names"`  // DNS names
	Reason  string    `json:"reason"` // the box's words
	Created time.Time `json:"created"`
	Status  string    `json:"status"`
	// By is who approved or denied it, and Note is why. A pending request can
	// have a Note too: why the decision model left it to a person.
	By      string    `json:"by,omitempty"`
	Note    string    `json:"note,omitempty"`
	Decided time.Time `json:"decided,omitzero"`
	URL     string    `json:"url,omitempty"` // the page to approve it on
}

// What a Request's Status can be.
const (
	Pending  = "pending"
	Approved = "approved"
	Denied   = "denied"
)

// Access is a route of a network. Name is a DNS name, or "default" for
// everything else.
type Access struct {
	Network string `json:"network"`
	Service string `json:"service"`
	Name    string `json:"name"`
	// The request it comes from: which box asked, and who approved it when.
	// Empty if it was set with `cradle attach`.
	Box      string    `json:"box,omitempty"`
	By       string    `json:"by,omitempty"`
	Approved time.Time `json:"approved,omitzero"`
}

// AccessPage is what the page for approving requests shows.
type AccessPage struct {
	// Request is the one that the page is about, if any, and Boxes are all
	// boxes of its network, which would get the routes.
	Request *Request `json:"request,omitempty"`
	Boxes   []string `json:"boxes,omitempty"`
	// Pending are the other requests to decide.
	Pending []Request `json:"pending"`
	// Access is what the tenants' networks have now, approved requests for a
	// name in Request first.
	Access []Access `json:"access"`
}

// Policy is a tenant's decision model, and the prompt with its rules.
type Policy struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
}
