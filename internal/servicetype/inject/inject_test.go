package inject_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/conf"
	"github.com/makethisright/cradle/internal/servicetype/inject"
)

func build(settings ...string) (*conf.Service, []conf.Problem) {
	o := conf.Object{Kind: conf.KindService, Name: "api", Settings: []conf.Setting{{Key: "Type", Value: "inject"}}}
	for _, s := range settings {
		k, v, _ := strings.Cut(s, "=")
		o.Settings = append(o.Settings, conf.Setting{Key: k, Value: v})
	}
	c, probs := conf.Build([]conf.Object{o}, inject.Type)
	return c.Services["api"], probs
}

func TestProcess(t *testing.T) {
	files := map[string]string{"-value-file": "/etc/key"}
	for _, c := range []struct {
		name     string
		settings []string
		args     []string
	}{
		{"defaults", nil, []string{"-listen", ":80", "-upstream", "https://a.com/v1", "-header", "Authorization"}},
		{"all", []string{"Header=X-Api-Key", "Scheme=Bearer"}, []string{"-listen", ":80", "-upstream", "https://a.com/v1", "-header", "X-Api-Key", "-prefix", "Bearer "}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, probs := build(append(c.settings, "Upstream=https://a.com/v1", "ValueFile=/etc/key")...)
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			if want := (&conf.Process{Program: "cradle-inject", Args: c.args, Files: files, Hosts: []string{"a.com"}}); !reflect.DeepEqual(s.Process, want) {
				t.Errorf("got %+v, want %+v", s.Process, want)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	const upstream, file = "Upstream=https://a.com", "ValueFile=/etc/key"
	for _, c := range []struct {
		name     string
		settings []string
		want     string
	}{
		{"no upstream", []string{file}, "needs Upstream="},
		{"no file", []string{upstream}, "needs ValueFile="},
		{"upstream without scheme", []string{"Upstream=a.com", file}, "want an http or https URL"},
		{"upstream without a host", []string{"Upstream=http://:80", file}, "want an http or https URL"},
		{"header", []string{upstream, file, "Header=a: b"}, "want a header's name"},
		{"scheme", []string{upstream, file, "Scheme=a b"}, "want one word"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, probs := build(c.settings...); len(probs) != 1 || !strings.Contains(probs[0].Error(), c.want) {
				t.Errorf("got %v, want %q", probs, c.want)
			}
		})
	}
}
