package auth

import "testing"

func TestScope(t *testing.T) {
	tenant, box, port := Scope{Tenant: "default"}, Scope{Tenant: "default", Box: "b"}, Scope{Tenant: "default", Box: "b", Port: "pi"}
	for _, c := range []struct {
		s             Scope
		box, port     string
		tenantX, want bool
	}{
		{tenant, "a", "web", false, true},
		{tenant, "a", "web", true, false},
		{box, "b", "web", false, true},
		{box, "a", "web", false, false},
		{port, "b", "pi", false, true},
		{port, "b", "web", false, false},
		{port, "a", "pi", false, false},
		{Scope{Tenant: "default", Approve: true}, "a", "web", false, false},
	} {
		tn := "default"
		if c.tenantX {
			tn = "other"
		}
		if got := c.s.Covers(tn, c.box, c.port); got != c.want {
			t.Errorf("%v covers %s/%s/%s: %v", c.s, tn, c.box, c.port, got)
		}
	}
}
