// Package inject is the service type of cradle-inject, a reverse proxy that
// adds a header with a secret to every request.
package inject

import (
	"cmp"
	"fmt"
	"net/url"
	"regexp"

	"github.com/makethisright/cradle/internal/conf"
)

var Type = conf.ServiceType{
	Name:  "inject",
	About: "an HTTP proxy that adds a header with a secret to every request",
	Settings: []conf.TypeSetting{
		{Key: "Upstream", Usage: "the http or https URL that requests go to", Required: true},
		{Key: "ValueFile", Usage: "the file on the host with the header's value, read when the service starts", Required: true, File: true},
		{Key: "Header", Usage: "the header to set (default Authorization)"},
		{Key: "Scheme", Usage: "a word to put before the value, such as Bearer"},
	},
	Process: process,
}

var token = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func process(s map[string]string) (conf.Process, error) {
	bad := func(key, want string) (conf.Process, error) {
		return conf.Process{}, fmt.Errorf("%s=%s: want %s", key, s[key], want)
	}
	header := cmp.Or(s["Header"], "Authorization")
	u, err := url.Parse(s["Upstream"])
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return bad("Upstream", "an http or https URL")
	}
	if !token.MatchString(header) {
		return bad("Header", "a header's name")
	}
	args := []string{"-listen", ":80", "-upstream", s["Upstream"], "-header", header}
	if scheme := s["Scheme"]; scheme != "" {
		if !token.MatchString(scheme) {
			return bad("Scheme", "one word, such as Bearer")
		}
		args = append(args, "-prefix", scheme+" ")
	}
	return conf.Process{
		Program: "cradle-inject",
		Args:    args,
		Files:   map[string]string{"-value-file": s["ValueFile"]},
		Hosts:   []string{u.Hostname()},
	}, nil
}
