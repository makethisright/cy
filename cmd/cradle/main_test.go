package main

import (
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
