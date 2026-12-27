package main

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/api"
	"github.com/makethisright/cradle/internal/conf"
)

// Shell completion (`cradle completion <shell>`) asks the daemon for
// names. A user who can't reach its socket gets no suggestions rather
// than an error, and a stuck daemon doesn't hang the shell for long.

func ask(path string, out any) {
	_ = apiClient().WithTimeout(2*time.Second).Do("GET", path, nil, out)
}

func askBoxes() []api.Box {
	var bs []api.Box
	ask("/v1/boxes", &bs)
	return bs
}

// completeBox completes the first argument with box names, as the
// context names them (see shortName), each with its state.
func completeBox(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var out []string
	for _, b := range askBoxes() {
		out = append(out, cobra.CompletionWithDesc(shortName(b.Name), describe(b.State)))
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// completeBoxPorts completes <box> [<pname>...]: the box, then the
// names of its exposed ports not given yet.
func completeBoxPorts(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return completeBox(cmd, args, toComplete)
	}
	var out []string
	for _, b := range askBoxes() {
		if b.Name != boxName(args[0]) {
			continue
		}
		var rt api.Route
		if ok, err := b.Extension("route", &rt); err != nil || !ok {
			continue
		}
		for _, pname := range slices.Sorted(maps.Keys(rt.Ports)) {
			if !slices.Contains(args[1:], pname) {
				out = append(out, cobra.CompletionWithDesc(pname, fmt.Sprintf(":%d", rt.Ports[pname])))
			}
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

func askObjects(kind string) []api.Object {
	var objs []api.Object
	ask("/v1/objects/"+kind, &objs)
	return objs
}

// objectNames lists the objects of kind, as the context names them.
func objectNames(kind string) []string {
	var out []string
	for _, o := range askObjects(kind) {
		out = append(out, shortName(o.Name))
	}
	return out
}

// completeObject completes the first argument with the objects of kind.
func completeObject(kind string) cobra.CompletionFunc {
	return func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		if len(args) > 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		return objectNames(kind), cobra.ShellCompDirectiveNoFileComp
	}
}

// completeRoute completes <client> <service> [<dns name>...]. With
// existing, it offers only what the client has routes for.
func completeRoute(existing bool) cobra.CompletionFunc {
	return func(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
		var out []string
		if len(args) == 0 {
			out = objectNames(conf.KindNetwork)
			for _, s := range objectNames(conf.KindService) {
				out = append(out, "service:"+s)
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		}
		kind, name := routeClient(args[0])
		if existing {
			for _, o := range askObjects(kind) {
				if o.Name != boxName(name) {
					continue
				}
				for _, r := range values(o, "Route") {
					dnsName, service, _ := strings.Cut(r, " service:")
					switch {
					case len(args) == 1 && !slices.Contains(out, service):
						out = append(out, service)
					case len(args) > 1 && service == args[1] && !slices.Contains(args[2:], dnsName):
						out = append(out, dnsName)
					}
				}
			}
			return out, cobra.ShellCompDirectiveNoFileComp
		}
		if len(args) > 1 {
			return []string{"default"}, cobra.ShellCompDirectiveNoFileComp
		}
		out = append(out, conf.DirectService)
		for _, o := range askObjects(conf.KindService) {
			if s := conf.NameOf(o.Name); s != conf.DirectService && conf.TenantOf(o.Name) == conf.TenantOf(boxName(name)) {
				out = append(out, s)
			}
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

// completeTenant completes --tenant, or the first argument, with the
// tenants.
func completeTenant(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	var out []string
	ask("/v1/tenants", &out)
	return out, cobra.ShellCompDirectiveNoFileComp
}

// completeToken completes the first argument with token ids, each with
// what it allows.
func completeToken(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return tokenIDs(""), cobra.ShellCompDirectiveNoFileComp
}

func tokenIDs(prefix string) []string {
	var toks []api.Token
	ask("/v1/tokens", &toks)
	var out []string
	for _, t := range toks {
		var scopes []string
		for _, g := range t.Grants {
			if s := grantScope(g); !slices.Contains(scopes, s) {
				scopes = append(scopes, s)
			}
		}
		out = append(out, cobra.CompletionWithDesc(prefix+strconv.FormatInt(t.ID, 10), strings.Join(scopes, ", ")))
	}
	return out
}

// completeGrant completes the first argument with grant ids.
func completeGrant(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var grants []api.Grant
	ask("/v1/grants", &grants)
	var out []string
	for _, g := range grants {
		out = append(out, cobra.CompletionWithDesc(strconv.FormatInt(g.ID, 10), printable(g.To)+": "+grantScope(g)))
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// completeGrantee completes <identity> [<box> [<pname>]], where the identity is
// a token.
func completeGrantee(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return tokenIDs("token:"), cobra.ShellCompDirectiveNoFileComp
	}
	return completeBoxPorts(cmd, args[1:], toComplete)
}

// credentialNames are the credentials box's image asks for, or with
// set false, only those the box has of its own.
func credentialNames(box string, set bool) []string {
	var slots []api.CredentialSlot
	ask("/v1/boxes/"+url.PathEscape(box)+"/credentials", &slots)
	var out []string
	for _, s := range slots {
		if set || s.From == "box" {
			out = append(out, cobra.CompletionWithDesc(s.Name, strings.Join(strings.Fields(printable(s.About)), " ")))
		}
	}
	return out
}

// tenantCredentials are the credentials stored for every box of tenant.
func tenantCredentials(tenant string) []string {
	var creds []api.Credential
	ask("/v1/credentials?"+url.Values{"tenant": {tenant}}.Encode(), &creds)
	var out []string
	for _, cr := range creds {
		if cr.Box == "" {
			out = append(out, cr.Name)
		}
	}
	return out
}

// completeRequest completes the first argument with the pending requests.
func completeRequest(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	var reqs []api.Request
	ask("/v1/requests", &reqs)
	var out []string
	for _, r := range reqs {
		if r.Status == api.Pending {
			out = append(out, cobra.CompletionWithDesc(strconv.FormatInt(r.ID, 10), r.Box+": "+strings.Join(r.Names, " ")))
		}
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}
