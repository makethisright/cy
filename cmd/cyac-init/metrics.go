package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/makethisright/cy/internal/agent"
	"github.com/makethisright/cy/internal/api"
)

// metrics answers one request for what measure finds (see
// agent.MetricsPort), and hangs up.
func metrics(conn io.ReadWriteCloser) {
	defer conn.Close()
	m, err := measure("/proc", configPath)
	if err != nil {
		fmt.Fprintf(conn, "ERR %v\n", err)
		return
	}
	json.NewEncoder(conn).Encode(m)
}

// measure reads the load and memory from the procfs at proc, and how
// full the root disk and the data disk are. The data disk is mounted
// only under the volumes in the box's config at cfgPath, so any of them
// tells; a box that mounts something over it misreports only itself.
func measure(proc, cfgPath string) (api.Metrics, error) {
	var m api.Metrics
	load, err := os.ReadFile(proc + "/loadavg")
	if err != nil {
		return m, err
	}
	f := strings.Fields(string(load))
	if len(f) < 3 {
		return m, fmt.Errorf("loadavg: %q", load)
	}
	for i := range m.Load {
		if m.Load[i], err = strconv.ParseFloat(f[i], 64); err != nil {
			return m, fmt.Errorf("loadavg: %w", err)
		}
	}
	if m.MemTotal, m.MemAvailable, err = memInfo(proc + "/meminfo"); err != nil {
		return m, err
	}
	m.Disks = map[string]api.Disk{}
	if m.Disks["root"], err = disk("/"); err != nil {
		return m, err
	}
	var cfg agent.Config
	if data, err := os.ReadFile(cfgPath); err == nil {
		json.Unmarshal(data, &cfg)
	}
	if len(cfg.Volumes) > 0 {
		if m.Disks["data"], err = disk(cfg.Volumes[0]); err != nil {
			return m, err
		}
	}
	return m, nil
}

// memInfo returns MemTotal and MemAvailable from a meminfo file, in bytes.
func memInfo(path string) (total, avail uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	found := 0
	s := bufio.NewScanner(f)
	for s.Scan() {
		// "MemTotal:       16303428 kB"
		key, rest, _ := strings.Cut(s.Text(), ":")
		var dst *uint64
		switch key {
		case "MemTotal":
			dst = &total
		case "MemAvailable":
			dst = &avail
		default:
			continue
		}
		kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("meminfo %s: %w", key, err)
		}
		*dst = kb << 10
		found++
	}
	if found != 2 {
		return 0, 0, fmt.Errorf("%s: no MemTotal or MemAvailable", path)
	}
	return total, avail, s.Err()
}

func disk(path string) (api.Disk, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return api.Disk{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return api.Disk{Size: st.Blocks * uint64(st.Bsize), Free: st.Bavail * uint64(st.Bsize)}, nil
}
