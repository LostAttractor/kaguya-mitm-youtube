// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

func TestYouTubeStatusCommand(t *testing.T) {
	report := diagnosticReport{
		Operations: []operationReport{
			{
				Operation: "player",
				Unit:      "request",
				Outcomes: []outcomeReport{
					{Outcome: "rewritten", Count: 42},
					{Outcome: "not_modified", Count: 15},
				},
			},
			{
				Operation: "ump",
				Unit:      "control_candidate",
				Outcomes: []outcomeReport{
					{Outcome: "rewritten", Count: 8},
					{Outcome: "authentication_failed", Count: 1},
				},
			},
		},
	}
	rawDetails, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := api.PluginStatus{
		Plugins: []api.PluginInstanceStatus{
			{ID: "youtube", Type: "youtube", Enabled: true, State: "active", HTTPActive: true, Details: rawDetails},
		},
	}
	fetch := func(context.Context) (api.PluginStatus, error) { return snapshot, nil }

	cmds := Commands(plugincli.Services{Status: fetch})
	if len(cmds) != 1 || cmds[0].Name() != "status" {
		t.Fatalf("unexpected commands: %v", cmds)
	}
	if cmds[0].Flags().Lookup("verbose") != nil || cmds[0].Flags().ShorthandLookup("v") != nil {
		t.Fatal("youtube status should not register -v/--verbose")
	}

	// Plain rendering with --color never.
	var out bytes.Buffer
	cmds[0].SetOut(&out)
	cmds[0].SetErr(&out)
	cmds[0].SetArgs([]string{"--color", "never"})
	if err := cmds[0].ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"── YouTube (youtube)",
		"OPERATION", "UNIT", "OUTCOME", "COUNT",
		"player", "request", "rewritten", "42",
		"not_modified", "15",
		"ump", "control_candidate", "authentication_failed", "1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("youtube status missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("unexpected ANSI escapes with --color never:\n%q", got)
	}

	// Semantic coloring with --color always.
	out.Reset()
	colorCmd := Commands(plugincli.Services{Status: fetch})[0]
	colorCmd.SetOut(&out)
	colorCmd.SetErr(&out)
	colorCmd.SetArgs([]string{"--color", "always"})
	if err := colorCmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\x1b[32mrewritten\x1b[0m") || !strings.Contains(out.String(), "\x1b[31mauthentication_failed\x1b[0m") {
		t.Fatalf("missing semantic outcome colors:\n%q", out.String())
	}

	// --json emits newline-terminated PluginStatus preserving full details.
	out.Reset()
	jsonCmd := Commands(plugincli.Services{Status: fetch})[0]
	jsonCmd.SetOut(&out)
	jsonCmd.SetErr(&out)
	jsonCmd.SetArgs([]string{"--json"})
	if err := jsonCmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), "\n") || !strings.Contains(out.String(), `"operations"`) {
		t.Fatalf("unexpected JSON output: %q", out.String())
	}

	// Invalid --color rejected before fetching.
	called := false
	cmd := newStatusCommand(func(context.Context) (api.PluginStatus, error) {
		called = true
		return snapshot, nil
	})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--color", "bogus"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || called {
		t.Fatalf("expected invalid --color error without fetching: err=%v called=%v", err, called)
	}
}

func TestYouTubeStatusEdgeCasesAndInstanceInheritance(t *testing.T) {
	// Empty operations, disabled (including null details), missing/null details, and narrow width + ANSI sanitization.
	empty, err := renderYouTubeStatus([]plugincli.DecodedInstance[diagnosticReport]{
		{
			Status:     api.PluginInstanceStatus{ID: "yt\x1b[31m\n1", Type: "youtube", Enabled: true},
			HasDetails: true,
			Report: diagnosticReport{Operations: []operationReport{{
				Operation: "play\u001b[31mer\u001b[0m",
				Unit:      "req\nuest",
				Outcomes:  []outcomeReport{{Outcome: "rew\u001b[31mritten\u001b[0m", Count: 1}},
			}}},
		},
		{
			Status:     api.PluginInstanceStatus{ID: "yt-empty", Enabled: true},
			HasDetails: true,
			Report:     diagnosticReport{Operations: []operationReport{{Operation: "player"}}},
		},
		{Status: api.PluginInstanceStatus{ID: "unrelated", Type: "surge", Enabled: true}},
		{Status: api.PluginInstanceStatus{ID: "yt-off", Type: "youtube", Enabled: false, State: "disabled"}, HasDetails: false},
	}, clitable.PlainTheme(60))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(empty, "\x1b") {
		t.Fatalf("unexpected escape sequence in render:\n%s", empty)
	}
	for _, want := range []string{"player", "rewritten", "YouTube (yt-empty)", "No recorded operations yet.", "disabled"} {
		if !strings.Contains(empty, want) {
			t.Fatalf("missing %q in render:\n%s", want, empty)
		}
	}
	for line := range strings.SplitSeq(empty, "\n") {
		if w := text.StringWidthWithoutEscSequences(line); w > 60 {
			t.Fatalf("line exceeded 60 cols (%d): %q", w, line)
		}
	}

	for _, raw := range [][]byte{nil, []byte("   "), []byte("null")} {
		cmd := newStatusCommand(func(context.Context) (api.PluginStatus, error) {
			return api.PluginStatus{Plugins: []api.PluginInstanceStatus{{ID: "private\nid\x1b[31m", Type: "youtube", Enabled: true, Details: raw}}}, nil
		})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--color", "never"})
		if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "plugins.private id:") || !strings.Contains(err.Error(), "administrator access") {
			t.Fatalf("details=%q expected administrator access hint with sanitized instance ID, got %v", string(raw), err)
		}
	}

	// Mounted under `plugins --instance` via NewPluginGroup (no flag shadowing).
	root := &cobra.Command{Use: "plugins"}
	var instance string
	root.PersistentFlags().StringVar(&instance, "instance", "", "Query only this plugin instance")
	fetch := func(context.Context) (api.PluginStatus, error) {
		return api.PluginStatus{Plugins: []api.PluginInstanceStatus{
			{ID: "yt-a", Type: "youtube", Enabled: true, Details: []byte(`{"operations":[]}`)},
			{ID: "yt-b", Type: "youtube", Enabled: true, Details: []byte(`{"operations":[]}`)},
		}}, nil
	}
	group, custom := plugincli.NewPluginGroup("youtube", plugincli.Services{Status: fetch}, &instance, Commands, nil)
	if !custom {
		t.Fatal("expected youtube to register custom status command")
	}
	root.AddCommand(group)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"--instance", "yt-b", "youtube", "status"})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "── YouTube (yt-b)") || strings.Contains(out.String(), "yt-a") {
		t.Fatalf("--instance scoping failed:\n%s", out.String())
	}

	// Offline construction with nil Status returns a clean error without panicking.
	offlineCmds := Commands(plugincli.Services{})
	if len(offlineCmds) != 1 {
		t.Fatalf("expected offline status command, got %v", offlineCmds)
	}
	offlineCmds[0].SetOut(&bytes.Buffer{})
	offlineCmds[0].SetErr(&bytes.Buffer{})
	if err := offlineCmds[0].ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("offline youtube status err = %v, want unavailable error", err)
	}
}
