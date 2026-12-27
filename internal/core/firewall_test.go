package core

import (
	"maps"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/box"
)

func TestImagePorts(t *testing.T) {
	if ports, err := ImagePorts(nil); len(ports) != 0 || err != nil {
		t.Errorf("no image: %v, %v", ports, err)
	}
	ports, err := ImagePorts(&box.Record{Defaults: box.Defaults{Labels: map[string]string{
		"expose.web": "80", "expose.api": "http", "expose.big": "65536", "credential.key": "",
	}}})
	if want := map[string]int{"web": 80}; !maps.Equal(ports, want) {
		t.Errorf("ports %v, want %v", ports, want)
	}
	if err == nil || !strings.Contains(err.Error(), `expose.api="http"`) || !strings.Contains(err.Error(), `expose.big="65536"`) {
		t.Errorf("error %v", err)
	}
}
