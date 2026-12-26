package conf

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestServiceType(t *testing.T) {
	echo := ServiceType{
		Name:     "echo",
		Settings: []TypeSetting{{Key: "Text", Required: true}, {Key: "Key", File: true}},
		Process: func(s map[string]string) (Process, error) {
			if s["Text"] == "bad" {
				return Process{}, errors.New("bad text")
			}
			return Process{Program: "echo", Args: []string{s["Text"]}, Files: map[string]string{"-key": s["Key"]}}, nil
		},
	}
	for _, c := range []struct {
		name, settings string // the settings are separated by commas
		want           string // the problem
	}{
		{"works", "Type=echo,Text=hi,Key=/etc/key", ""},
		{"no required setting", "Type=echo", "needs Text= for Type=echo"},
		{"setting of no type", "Type=echo,Text=hi,Other=1", "unknown key Other="},
		{"setting without its type", "Unit=x.service,Text=hi", "Text= needs Type=echo"},
		{"setting twice", "Type=echo,Text=hi,Text=ho", "given more than once"},
		{"relative path", "Type=echo,Text=hi,Key=etc/key", "clean absolute path"},
		{"path with a space", "Type=echo,Text=hi,Key=/etc/a key", "without spaces"},
		{"secret in a path", "Type=echo,Text=hi,Key=secret:../key", "want secret:<name>"},
		{"secret of another tenant", "Type=echo,Text=hi,Key=secret:key.acme", "want secret:<name>"},
		{"refused by the type", "Type=echo,Text=bad", "bad text"},
		{"unknown type", "Type=nope,Text=hi", "want one of: echo"},
		{"with a unit", "Type=echo,Text=hi,Unit=x.service", "has no Unit= or Exit="},
		{"with an exit", "Type=echo,Text=hi,Exit=wg0", "has no Unit= or Exit="},
		{"direct", "Type=echo,Text=hi,Kind=direct", "a direct service has no"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := Object{Kind: KindService, Name: "x"}
			for _, s := range strings.Split(c.settings, ",") {
				k, v, _ := strings.Cut(s, "=")
				o.Settings = append(o.Settings, Setting{k, v})
			}
			conf, probs := Build([]Object{o}, echo)
			if c.want != "" {
				if len(probs) != 1 || !strings.Contains(probs[0].Error(), c.want) {
					t.Errorf("got %v, want %q", probs, c.want)
				}
				return
			}
			if len(probs) > 0 {
				t.Fatal(probs)
			}
			want := &Process{Program: "echo", Args: []string{"hi"}, Files: map[string]string{"-key": "/etc/key"}}
			if got := conf.Services["x"].Process; !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestSecret(t *testing.T) {
	files := ServiceType{
		Name:     "files",
		Settings: []TypeSetting{{Key: "Key", File: true}},
		Process: func(s map[string]string) (Process, error) {
			return Process{Files: map[string]string{"-key": s["Key"]}}, nil
		},
	}
	for name, want := range map[string]string{"api": SecretsDir + "/default/key", "api.acme": SecretsDir + "/acme/key"} {
		c, probs := Build([]Object{{Kind: KindService, Name: name, Settings: []Setting{{"Type", "files"}, {"Key", "secret:key"}}}}, files)
		if len(probs) > 0 {
			t.Fatal(probs)
		}
		if got := c.Services[name].Process.Files["-key"]; got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

func TestSecrets(t *testing.T) {
	o := Object{Kind: KindService, Name: "api.acme", Settings: []Setting{{"Unit", "secret:x.service"}, {"Key", "secret:key"}, {"File", "/etc/key"}}}
	if got := o.Secrets(); !slices.Equal(got, []string{"key.acme"}) {
		t.Errorf("got %v", got)
	}
}

func TestUnreachable(t *testing.T) {
	for _, c := range []struct {
		host   string
		routes []Route
		want   []string
	}{
		{"api.a.com", nil, []string{"api.a.com"}},
		{"api.a.com", []Route{{"a.com", "vpn"}}, []string{"api.a.com"}},
		{"API.a.com.", []Route{{"api.a.com", "vpn"}}, nil},
		{"api.a.com", []Route{{"", "direct"}}, nil},
		{"1.1.1.1", []Route{{"", "direct"}}, nil},
		{"1.1.1.1", []Route{{"a.com", "vpn"}}, []string{"1.1.1.1"}},
		{"B.cyac.internal.", []Route{{"", "direct"}}, []string{"b.cyac.internal"}}, // an exit never resolves it
		{"cyac.internal", []Route{{"", "direct"}}, []string{"cyac.internal"}},
		{"b.cyac.internal", []Route{{"b.cyac.internal", "b"}}, nil},
	} {
		s := &Service{Process: &Process{Hosts: []string{c.host}}, Routes: c.routes}
		if got := s.Unreachable(); !slices.Equal(got, c.want) {
			t.Errorf("%s with %v: got %v, want %v", c.host, c.routes, got, c.want)
		}
	}
}
