// Package firewall is core.Firewall. The rules are part of the state that
// core.Objects saves, so it only passes changes on.
package firewall

import "github.com/makethisright/cradle/internal/core"

// Firewall is core.Firewall.
type Firewall struct {
	Objects core.Objects
}

func (f *Firewall) Rules(tenant string) ([]core.Rule, int64, error) {
	st, err := f.Objects.Load()
	if err != nil {
		return nil, 0, err
	}
	var out []core.Rule
	for _, r := range st.Rules {
		if tenant == "" || r.Tenant() == tenant {
			out = append(out, r)
		}
	}
	return out, st.Version, nil
}

func (f *Firewall) Set(version int64, add, remove []core.Rule) error {
	_, err := f.Objects.Apply(core.Change{Version: version, AddRules: add, RemoveRules: remove})
	return err
}

var _ core.Firewall = (*Firewall)(nil)
