// SPDX-License-Identifier: AGPL-3.0-only

package youtube

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/daeuniverse/dae/api"
	"github.com/daeuniverse/dae/client/cli"
	"github.com/daeuniverse/dae/component/plugin"
	"github.com/daeuniverse/dae/pkg/clitable"
	"github.com/daeuniverse/dae/pkg/terminaltext"
	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"
)

// Commands provides the youtube status subcommand for `dae plugins youtube`.
func Commands(services plugin.CommandServices) []*cobra.Command {
	if services.Status == nil {
		return nil
	}
	return []*cobra.Command{newStatusCommand(services.Status)}
}

func newStatusCommand(fetch cli.MITMSource) *cobra.Command {
	command := cli.NewReportCommand(fetch, func(cmd *cobra.Command, snapshot api.PluginStatus, theme clitable.Theme) error {
		rendered, err := renderYouTubeStatus(snapshot.Plugins, theme)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), rendered)
		return err
	})
	command.Short = "Show YouTube MITM processing outcomes."
	command.Example = `  dae plugins youtube status
  dae plugins youtube status --json
  dae plugins --instance youtube youtube status`
	return command
}

func renderYouTubeStatus(instances []api.PluginInstanceStatus, theme clitable.Theme) (string, error) {
	var ytInstances []api.PluginInstanceStatus
	for _, inst := range instances {
		if inst.Type == "youtube" || inst.Type == "" {
			ytInstances = append(ytInstances, inst)
		}
	}
	if len(ytInstances) == 0 {
		return "YouTube: no configured instances", nil
	}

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

	blocks := make([]string, 0, len(ytInstances))
	for _, inst := range ytInstances {
		id := terminaltext.Line(inst.ID)
		title := "YouTube"
		if id != "" {
			title = fmt.Sprintf("YouTube (%s)", id)
		}
		hasDetails := cli.HasDetails(inst.Details)
		if !inst.Enabled && !hasDetails {
			blocks = append(blocks, theme.Section(title)+"\n"+theme.Dim("disabled"))
			continue
		}
		if !hasDetails {
			return "", fmt.Errorf("plugins.%s: YouTube status unavailable; plugin details require administrator access", inst.ID)
		}
		var rep diagnosticReport
		if err := json.Unmarshal(inst.Details, &rep); err != nil {
			return "", fmt.Errorf("plugins.%s: invalid YouTube status: %w", inst.ID, err)
		}
		if len(rep.Operations) == 0 {
			blocks = append(blocks, theme.Section(title)+"\n"+theme.Dim("No recorded operations yet."))
			continue
		}
		cols := []clitable.Column{
			{Header: "OPERATION", Align: text.AlignLeft, MinWidth: 10, HardMinWidth: 8},
			{Header: "UNIT", Align: text.AlignLeft, DropGroup: 1},
			{Header: "OUTCOME", Align: text.AlignLeft, MinWidth: 12, HardMinWidth: 10},
			{Header: "COUNT", Align: text.AlignLeft},
		}
		var rows []table.Row
		for _, op := range rep.Operations {
			opName := terminaltext.Line(op.Operation)
			unit := terminaltext.Line(op.Unit)
			for i, out := range op.Outcomes {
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
		if len(rows) == 0 {
			blocks = append(blocks, theme.Section(title)+"\n"+theme.Dim("No recorded operations yet."))
			continue
		}
		blocks = append(blocks, theme.Section(title)+"\n"+theme.AdaptiveTable(cols, rows))
	}
	return strings.Join(blocks, "\n\n"), nil
}
