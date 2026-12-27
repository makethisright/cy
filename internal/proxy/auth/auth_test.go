package auth

import "testing"

func TestGrant(t *testing.T) {
	tenant, box, port := Grant{Action: Open, Tenant: "default"}, Grant{Action: Open, Tenant: "default", Box: "b"}, Grant{Action: Open, Tenant: "default", Box: "b", Port: "pi"}
	for _, c := range []struct {
		g                 Grant
		tenant, box, port string
		want              bool
	}{
		{tenant, "default", "a", "web", true},
		{tenant, "other", "a", "web", false},
		{box, "default", "b", "web", true},
		{box, "default", "a", "web", false},
		{port, "default", "b", "pi", true},
		{port, "default", "b", "web", false},
		{port, "default", "a", "pi", false},
		{Grant{Action: "approve", Tenant: "default"}, "default", "a", "web", false},
	} {
		if got := c.g.Opens(c.tenant, c.box, c.port); got != c.want {
			t.Errorf("%+v opens %s/%s/%s: %v", c.g, c.tenant, c.box, c.port, got)
		}
	}
}

func TestHolder(t *testing.T) {
	who := []Identity{{ID: "token:1"}, {ID: "oidc:alice", Groups: []string{"oidc-group:dev"}}}
	for to, want := range map[string]string{"token:1": "token:1", "oidc:alice": "oidc:alice", "oidc-group:dev": "oidc:alice", "oidc:bob": "", "": ""} {
		if id, ok := (Grant{To: to}).Holder(who); id.ID != want || ok != (want != "") {
			t.Errorf("%q: %v, %v", to, id, ok)
		}
	}
}
