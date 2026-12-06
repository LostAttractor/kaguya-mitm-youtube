// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube_test

import (
	"encoding/json/v2"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	youtube "github.com/LostAttractor/kaguya-mitm-youtube"
	mitmca "github.com/LostAttractor/kaguya/component/ca"
	"github.com/LostAttractor/kaguya/component/mitm"
	"github.com/LostAttractor/kaguya/component/plugin"
	"github.com/LostAttractor/kaguya/component/pluginhost"
	"github.com/LostAttractor/kaguya/pkg/config_parser"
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
	status := host.Status()
	if len(status.Plugins) != 1 || status.Plugins[0].Type != "youtube" {
		t.Fatal(status)
	}
	instStatus := status.Plugins[0]
	if instStatus.Health != string(plugin.HealthHealthy) || len(instStatus.Operations) != 0 {
		t.Fatalf("unexpected plugin status: %+v", instStatus)
	}
	var details struct {
		CachedKeys int `json:"cached_keys"`
	}
	if err := json.Unmarshal(instStatus.Details, &details); err != nil || details.CachedKeys != 0 {
		t.Fatal("public host did not expose status details", err, details)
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
