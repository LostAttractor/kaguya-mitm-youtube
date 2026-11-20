// SPDX-License-Identifier: AGPL-3.0-only

package youtube_test

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	youtube "example.com/dae-mitm-youtube"
	mitmca "github.com/daeuniverse/dae/component/ca"
	"github.com/daeuniverse/dae/component/mitm"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/component/pluginhost"
	"github.com/daeuniverse/dae/pkg/config_parser"
)

type noPreparationNetwork struct{ t *testing.T }

func (p noPreparationNetwork) RoundTrip(*http.Request) (*http.Response, error) {
	p.t.Error("network request during preparation")
	return nil, errors.New("unexpected network")
}

func TestPublicHostComposition(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	if err := mitmca.Generate(cert, key, "YouTube fixture", time.Hour); err != nil {
		t.Fatal(err)
	}
	authority, err := mitmca.Load(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := config_parser.Parse("youtube {}")
	if err != nil {
		t.Fatal(err)
	}
	configured, err := pluginhost.Configure(map[string]plugin.Definition{"youtube": youtube.Plugin}, []plugin.Spec{{ID: "youtube", Type: "youtube", Config: sections[0]}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := configured.LoadResources(t.Context(), plugin.ResourceServices{}); err != nil {
		t.Fatalf("static plan preparation required live services: %v", err)
	}
	host, err := mitm.Load(t.Context(), configured, mitm.Options{Authority: authority}, plugin.ResourceServices{BaseDir: dir, HTTPClient: &http.Client{Transport: noPreparationNetwork{t}}}, plugin.RuntimeServices{BaseDir: dir}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if len(host.Status().Plugins) != 1 || host.Status().Plugins[0].Type != "youtube" {
		t.Fatal(host.Status())
	}
	var details struct {
		Operations []any `json:"operations"`
	}
	if err := json.Unmarshal(host.Status().Plugins[0].Details, &details); err != nil || details.Operations == nil || len(details.Operations) != 0 {
		t.Fatal("public host did not expose an empty diagnostics report", err, details)
	}
	for _, name := range []string{"youtubei.googleapis.com", "youtubei-att.googleapis.com", "rr1.googlevideo.com"} {
		if host.Match(name, 443) != mitm.HTTPInspect {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"youtubei.googleapis.com.evil.test", "googlevideo.com.evil.test", "unrelated.test"} {
		if host.Match(name, 443) != mitm.HTTPBypass {
			t.Fatal(name)
		}
	}
	if host.Match("youtubei.googleapis.com", 80) != mitm.HTTPBypass || host.Match("rr1.googlevideo.com", 8443) != mitm.HTTPBypass {
		t.Fatal("port scope was broadened")
	}
}
