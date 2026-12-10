package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMeasure(t *testing.T) {
	proc, vol := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(proc, "loadavg"), []byte("0.52 0.31 0.10 2/345 6789\n"), 0o644)
	os.WriteFile(filepath.Join(proc, "meminfo"), []byte("MemTotal:        4000 kB\nMemFree:  100 kB\nMemAvailable:    1000 kB\n"), 0o644)
	cfg := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(cfg, []byte(`{"volumes":["`+vol+`"]}`), 0o644)

	m, err := measure(proc, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if m.Load != [3]float64{0.52, 0.31, 0.10} || m.MemTotal != 4000<<10 || m.MemAvailable != 1000<<10 {
		t.Errorf("got %+v", m)
	}
	for _, d := range []string{"root", "data"} {
		if m.Disks[d].Size == 0 || m.Disks[d].Free > m.Disks[d].Size {
			t.Errorf("%s disk: %+v", d, m.Disks[d])
		}
	}

	// No volumes, no data disk; meminfo without MemAvailable is an error.
	os.WriteFile(cfg, []byte(`{}`), 0o644)
	if m, err := measure(proc, cfg); err != nil || len(m.Disks) != 1 {
		t.Errorf("without volumes: %+v, %v", m.Disks, err)
	}
	os.WriteFile(filepath.Join(proc, "meminfo"), []byte("MemTotal: 4000 kB\n"), 0o644)
	if _, err := measure(proc, cfg); err == nil {
		t.Error("meminfo without MemAvailable: no error")
	}
}
