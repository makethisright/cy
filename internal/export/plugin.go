// Package export is the plugin that writes a box to a file, and makes a box
// from one.
package export

import (
	"context"
	"net/http"
	"sync"

	"github.com/makethisright/cradle/internal/core"
	"github.com/makethisright/cradle/internal/httpapi"
)

// Part is what another plugin has for a box. An export file has it as files in a
// folder.
type Part interface {
	// ExportName is the folder's name. An export has the part only if the
	// request has this name as a parameter, with the value yes.
	ExportName() string
	// ExportFiles returns the files of a box, by name.
	ExportFiles(box string) (map[string][]byte, error)
	// ImportFiles saves such files for a box that was just imported.
	ImportFiles(box string, files map[string][]byte) error
}

// Plugin is a core.Plugin.
type Plugin struct {
	objects         core.Objects
	boxes           core.Boxes
	parts           []Part
	defaultEndpoint string

	importMu sync.Mutex // serializes imports
}

// New returns the plugin. defaultEndpoint is for the exports of older versions,
// which don't say where a port is exposed. It is empty if there is none.
func New(objects core.Objects, boxes core.Boxes, parts []Part, defaultEndpoint string) *Plugin {
	return &Plugin{objects: objects, boxes: boxes, parts: parts, defaultEndpoint: defaultEndpoint}
}

func (p *Plugin) Routes(api, _ *http.ServeMux) {
	api.HandleFunc("GET /v1/boxes/{name}/export", p.export)
	api.HandleFunc("POST /v1/boxes/import", httpapi.JSON(p.importBox))
}

func (p *Plugin) Run(context.Context) error { return nil }

var _ core.Plugin = (*Plugin)(nil)
