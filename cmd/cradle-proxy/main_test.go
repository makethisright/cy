package main

import (
	"errors"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/proxy/link"
)

func TestCAHandler(t *testing.T) {
	h := caHandler([]string{"boxes.internal", "boxes.example.com"}, []byte("pem"), 8443)
	for _, tt := range []struct {
		url, body, location string
	}{
		{"http://boxes.example.com:8080/ca.crt", "pem", ""},
		{"http://boxes.internal/ca.crt", "pem", ""},
		{"http://web.a.boxes.example.com/ca.crt", "", "https://web.a.boxes.example.com:8443/ca.crt"},
		{"http://web.a.boxes.example.com:8080/x?y=1", "", "https://web.a.boxes.example.com:8443/x?y=1"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tt.url, nil))
		if loc := w.Header().Get("Location"); loc != tt.location || tt.body != "" && w.Body.String() != tt.body {
			t.Errorf("%s: %q to %q", tt.url, w.Body, loc)
		}
	}
}

func TestParseSites(t *testing.T) {
	parse := func(args ...string) error {
		_, err := parseSites(args, 443, func(peer string) (link.Source, error) {
			if peer != "home" {
				return nil, errors.New("no such peer")
			}
			return nil, nil
		})
		return err
	}
	if err := parse("boxes.internal=unix:/run/a.sock", "home.example.com=peer:home"); err != nil {
		t.Error(err)
	}
	for _, args := range [][]string{
		{"boxes.internal"},
		{"boxes.internal=unix:"},
		{"boxes.internal=/run/a.sock"},
		{"internal=unix:/run/a.sock"},
		{"boxes.internal=peer:other"},
		{"boxes.internal=unix:/run/a.sock", "Boxes.internal=peer:home"},
		{"boxes.internal=unix:/run/a.sock", "a.boxes.internal=peer:home"},
	} {
		if parse(args...) == nil {
			t.Errorf("%q is accepted", args)
		}
	}
}

func TestParsePeers(t *testing.T) {
	const a, b = "sha256/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "sha256/BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA="
	if peers, err := parsePeers([]string{"a=" + a, "b=" + b}); err != nil || len(peers) != 2 {
		t.Error(peers, err)
	}
	for _, args := range [][]string{{a}, {"=" + a}, {"a="}, {"a=" + a, "a=" + b}, {"a=" + a, "b=" + a}} {
		if _, err := parsePeers(args); err == nil {
			t.Errorf("%q is accepted", args)
		}
	}
}

// The proxy only has the code that it needs, and nothing of the daemon's.
func TestImports(t *testing.T) {
	const internal = "github.com/makethisright/cradle/internal/"
	allowed := map[string]bool{"applog": true, "localca": true, "pages": true, "proxy": true, "proxy/auth": true, "proxy/auth/token": true, "proxy/link": true, "proxy/tunnel": true}
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for dep := range strings.FieldsSeq(string(out)) {
		if pkg, ok := strings.CutPrefix(dep, internal); ok && !allowed[pkg] {
			t.Errorf("imports %s", pkg)
		}
	}
}
