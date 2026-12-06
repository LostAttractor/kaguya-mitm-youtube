// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2025-2026, ChaosAttractor <root@lostattractor.net>

package youtube

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/LostAttractor/kaguya/api"
	"github.com/LostAttractor/kaguya/client/plugincli"
	"github.com/LostAttractor/kaguya/pkg/clitable"
	"github.com/LostAttractor/kaguya/pkg/terminaltext"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

// Commands provides the youtube status subcommand for `kaguya plugins youtube`.
func Commands(services plugincli.Services) []*cobra.Command {
	return []*cobra.Command{newStatusCommand(services.Status)}
}

func newStatusCommand(fetch plugincli.StatusSource) *cobra.Command {
	command := plugincli.NewReportCommand(fetch, func(cmd *cobra.Command, snapshot api.PluginStatus, theme clitable.Theme) error {
		rendered, err := renderYouTubeStatus(snapshot.Plugins, theme)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), rendered)
		return err
	})
	command.Short = "Show YouTube MITM processing outcomes."
	command.Example = `  kaguya plugins youtube status
  kaguya plugins youtube status --json
  kaguya plugins --instance youtube youtube status`
	return command
}

func renderYouTubeStatus(instances []api.PluginInstanceStatus, theme clitable.Theme) (string, error) {
	colorOutcome := func(name string) string {
		switch name {
		case "rewritten", "key_observed":
			return theme.OK(name)
		case "not_modified", "streaming", "observing":
			return theme.Dim(name)
		case "key_missing", "request_unavailable", "client_unidentified",
			"unsupported_response", "unsupported_encoding", "unsupported_profile",
			"range_bypass", "status_bypass":
			return theme.Warn(name)
		default:
			return theme.Error(name)
		}
	}

	cols := []clitable.Column{
		{Header: "OPERATION", Align: text.AlignLeft, MinWidth: 10, HardMinWidth: 8},
		{Header: "UNIT", Align: text.AlignLeft, DropGroup: 1},
		{Header: "OUTCOME", Align: text.AlignLeft, MinWidth: 12, HardMinWidth: 10},
		{Header: "COUNT", Align: text.AlignLeft},
	}
	var blocks []string
	for _, inst := range instances {
		if inst.Type != "youtube" && inst.Type != "" {
			continue
		}
		id := terminaltext.Line(inst.ID)
		title := "YouTube"
		if id != "" {
			title = fmt.Sprintf("YouTube (%s)", id)
		}
		if !inst.Enabled && len(inst.Operations) == 0 {
			blocks = append(blocks, theme.Section(title)+"\n"+theme.Dim("disabled"))
			continue
		}
		rows := operationRows(inst.Operations, colorOutcome)
		if len(rows) == 0 {
			blocks = append(blocks, theme.Section(title)+"\n"+theme.Dim("No recorded operations yet."))
			continue
		}
		blocks = append(blocks, theme.Section(title)+"\n"+theme.AdaptiveTable(cols, rows))
	}
	if len(blocks) == 0 {
		return "YouTube: no configured instances", nil
	}
	return strings.Join(blocks, "\n\n"), nil
}

type groupedOp struct {
	key      string
	name     string
	unit     string
	order    int
	outcomes []api.PluginOperationCount
}

func operationRows(counts []api.PluginOperationCount, colorOutcome func(string) string) []table.Row {
	if len(counts) == 0 {
		return nil
	}
	index := make(map[string]int)
	var groups []groupedOp
	for _, entry := range counts {
		if entry.Count == 0 {
			continue
		}
		pos, ok := index[entry.Operation]
		if !ok {
			name, unit, order := operationDisplay(entry.Operation)
			pos = len(groups)
			index[entry.Operation] = pos
			groups = append(groups, groupedOp{key: entry.Operation, name: name, unit: unit, order: order})
		}
		groups[pos].outcomes = append(groups[pos].outcomes, entry)
	}
	slices.SortFunc(groups, func(a, b groupedOp) int {
		return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.key, b.key))
	})
	var rows []table.Row
	for _, g := range groups {
		opName := terminaltext.Line(g.name)
		unit := terminaltext.Line(g.unit)
		for i, out := range g.outcomes {
			opCell, unitCell := "", ""
			if i == 0 {
				opCell, unitCell = opName, unit
			}
			rows = append(rows, table.Row{
				opCell,
				unitCell,
				colorOutcome(terminaltext.Line(out.Outcome)),
				fmt.Sprint(out.Count),
			})
		}
	}
	return rows
}
