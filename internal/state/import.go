package state

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/makethisright/cy/internal/conf"
	"github.com/makethisright/cy/internal/lease"
	"github.com/makethisright/cy/internal/proxy"
)

// Old is the directories that contained the state before cyac had a
// database. They may be missing.
type Old struct {
	Conf   string // see conf.ReadDir
	Leases string // see lease.ReadDir
	Routes string // the exposed ports: <box>.json each, a proxy.Route
}

// load copies what the directories contain to the database. Any file it
// can't read is an error: without it, a restriction could be lost.
func (old Old) load(tx *sql.Tx) error {
	tenants, objs, err := conf.ReadDir(old.Conf)
	if err != nil {
		return fmt.Errorf("importing the configuration: %w", err)
	}
	for _, t := range append(tenants, conf.DefaultTenant) {
		if err := addTenant(tx, t); err != nil {
			return err
		}
	}
	for _, o := range objs {
		if err := saveObject(tx, o); err != nil {
			return fmt.Errorf("importing %s: %w", conf.Label(o.Kind, o.Name), err)
		}
	}
	held, err := lease.ReadDir(old.Leases)
	if err == nil {
		err = saveLeases(tx, nil, held)
	}
	if err != nil {
		return fmt.Errorf("importing the leases: %w", err)
	}
	if err := old.loadRoutes(tx); err != nil {
		return fmt.Errorf("importing the exposed ports: %w", err)
	}
	return nil
}

func (old Old) loadRoutes(tx *sql.Tx) error {
	files, err := filepath.Glob(filepath.Join(old.Routes, "*.json"))
	if err != nil {
		return err
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var r proxy.Route
		if err := json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := saveExposed(tx, strings.TrimSuffix(filepath.Base(f), ".json"), &r); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	return nil
}
