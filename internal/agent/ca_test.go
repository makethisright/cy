package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallCA(t *testing.T) {
	root := t.TempDir()
	mustMkdir := func(rel string) {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir("etc/ssl/certs")
	mustMkdir("usr/local/share/ca-certificates")

	bundle := filepath.Join(root, "etc/ssl/certs/ca-certificates.crt")
	if err := os.WriteFile(bundle, []byte("EXISTING-ROOT-CERT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink etc/ssl/cert.pem -> /etc/ssl/certs/ca-certificates.crt (like Alpine).
	if err := os.Symlink("/etc/ssl/certs/ca-certificates.crt", filepath.Join(root, "etc/ssl/cert.pem")); err != nil {
		t.Fatal(err)
	}

	ca1 := []byte("-----BEGIN CERTIFICATE-----\nCA-ONE\n-----END CERTIFICATE-----\n")
	if err := InstallCA(root, ca1); err != nil {
		t.Fatal(err)
	}

	gotBundle, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(gotBundle), "CA-ONE") != 1 {
		t.Fatalf("expected CA-ONE once in bundle, got:\n%s", gotBundle)
	}
	if !strings.Contains(string(gotBundle), "EXISTING-ROOT-CERT") {
		t.Fatalf("lost existing roots:\n%s", gotBundle)
	}

	anchor := filepath.Join(root, "usr/local/share/ca-certificates/cradle-internal.crt")
	gotAnchor, err := os.ReadFile(anchor)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAnchor) != string(ca1) {
		t.Errorf("anchor = %q, want %q", gotAnchor, ca1)
	}

	// Idempotent re-install.
	if err := InstallCA(root, ca1); err != nil {
		t.Fatal(err)
	}
	gotBundle2, _ := os.ReadFile(bundle)
	if string(gotBundle2) != string(gotBundle) {
		t.Errorf("re-install changed bundle:\n%s", gotBundle2)
	}

	// Rotation replaces CA-ONE with CA-TWO.
	ca2 := []byte("-----BEGIN CERTIFICATE-----\nCA-TWO\n-----END CERTIFICATE-----\n")
	if err := InstallCA(root, ca2); err != nil {
		t.Fatal(err)
	}
	gotBundle3, _ := os.ReadFile(bundle)
	if strings.Contains(string(gotBundle3), "CA-ONE") || strings.Count(string(gotBundle3), "CA-TWO") != 1 {
		t.Fatalf("rotation failed:\n%s", gotBundle3)
	}

	// Removal restores original bundle and removes anchor.
	if err := InstallCA(root, nil); err != nil {
		t.Fatal(err)
	}
	gotBundle4, _ := os.ReadFile(bundle)
	if string(gotBundle4) != "EXISTING-ROOT-CERT\n" {
		t.Fatalf("after removal, bundle = %q, want original", gotBundle4)
	}
	if _, err := os.Stat(anchor); !os.IsNotExist(err) {
		t.Errorf("anchor not removed: %v", err)
	}
}
