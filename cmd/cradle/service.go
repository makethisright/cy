package main

import (
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/servicetype/inject"
)

// serviceTypes are what cradle service new --type can make.
var serviceTypes = []conf.ServiceType{inject.Type}

// typeSettings are the flags for Type= and the settings of types. Types can
// share a key if it is a file for all of them, or for none.
func typeSettings(types []conf.ServiceType) []setting {
	var names, about []string
	for _, t := range types {
		names = append(names, t.Name)
		about = append(about, t.Name+" is "+t.About)
	}
	out := []setting{{flag: "type", key: "Type", usage: "run a prefab instead of units: " + strings.Join(about, "; "), oneOf: names}}
	for _, t := range types {
		for _, s := range t.Settings {
			usage := t.Name + ": " + s.Usage
			if s.File {
				usage += ", as secret:<secret> or a file on the host"
			}
			if s.Required {
				usage += " (required)"
			}
			if i := slices.IndexFunc(out, func(o setting) bool { return o.key == s.Key }); i >= 0 {
				out[i].usage += "; " + usage
				continue
			}
			out = append(out, setting{flag: flagOf(s.Key), key: s.Key, usage: usage, file: s.File})
		}
	}
	return out
}

var wordStart = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// flagOf is the flag for a type's key: value-file for ValueFile.
func flagOf(key string) string {
	return strings.ToLower(wordStart.ReplaceAllString(key, "$1-$2"))
}

func serviceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "service", GroupID: "network", Short: "Manage services",
		Long: `Manages services: where the routes of networks lead. A service is a prefab
(--type) or systemd units of your own (--unit), in a network namespace of its
own. With --exit, it forwards traffic, such as a VPN. Without, it accepts
connections itself. The service "direct", which leaves through the host, always
exists.`,
		Example: `  cradle secret set nanogpt
  cradle service new nanogpt --type inject --upstream https://nano-gpt.com/api/v1 \
    --scheme Bearer --value-file secret:nanogpt
  cradle attach service:nanogpt direct      # what it reaches the upstream by
  cradle attach dev nanogpt                 # http://nanogpt.cyac.internal`,
	}
	cmd.AddCommand(
		lsCmd(conf.KindService, "service", "TYPE\tUNITS\tEXIT\tROUTES", "Type", "Unit", "Exit", "Route"),
		newCmd(conf.KindService, "service", nil, nil),
		setCmd(conf.KindService, "service"),
		showCmd(conf.KindService, "service"),
		rmCmd(conf.KindService, "service"),
		&cobra.Command{
			Use:               "restart <service>",
			Short:             "Restart what a service runs, such as after its secret changed",
			Args:              cobra.ExactArgs(1),
			ValidArgsFunction: completeObject(conf.KindService),
			RunE: func(_ *cobra.Command, args []string) error {
				return apiClient().Do("POST", objectPath(conf.KindService, args[0], "/restart"), nil, nil)
			},
		},
	)
	return cmd
}
