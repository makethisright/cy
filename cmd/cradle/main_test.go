package main

import (
	"net/http/httptest"
	"runtime"
	"testing"
)

func TestLockHeldAcrossGC(t *testing.T) {
	dir := t.TempDir()
	f, err := lock(dir)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	defer f.Close()

	runtime.GC()
	if f2, err := lock(dir); err == nil {
		f2.Close()
		t.Fatal("second lock succeeded while first lock file was still open")
	}
}

func TestCAHandlerPort(t *testing.T) {
	h := caHandler("boxes.example.com", []byte("pem"), 8443)
	for _, tt := range []struct {
		url, body, location string
	}{
		{"http://boxes.example.com:8080/ca.crt", "pem", ""},
		{"http://web.a.boxes.example.com:8080/x?y=1", "", "https://web.a.boxes.example.com:8443/x?y=1"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tt.url, nil))
		if loc := w.Header().Get("Location"); loc != tt.location || tt.body != "" && w.Body.String() != tt.body {
			t.Errorf("%s: %q to %q", tt.url, w.Body, loc)
		}
	}
}
