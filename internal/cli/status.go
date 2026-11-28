package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/akamstar/durastate/pkg/api"
	"github.com/spf13/cobra"
)

func newStatusCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "status [service]",
		Aliases: []string{"ps", "ls"},
		Short:   "Show the state of the instances",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var p api.StatusParams
			if len(args) == 1 {
				p.Service = args[0]
			}
			var r api.StatusResult
			if err := a.call(cmd.Context(), callTimeout, api.MethodStatus, p, &r); err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if asJSON {
				return printJSON(w, r)
			}
			renderStatus(w, r.Instances, time.Now(), a.useColor(w))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	return cmd
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// renderStatus prints one row per instance. Colors are applied after the
// padding, so that escape sequences do not break the alignment.
func renderStatus(w io.Writer, insts []api.InstanceStatus, now time.Time, color bool) {
	rows := [][]string{{"INSTANCE", "STATE", "PID", "UPTIME", "RESTARTS", "INFO"}}
	for _, st := range insts {
		pid, uptime := "-", "-"
		if st.PID != 0 {
			pid = fmt.Sprint(st.PID)
		}
		if st.StartedAt != nil && st.PID != 0 {
			uptime = shortDuration(now.Sub(*st.StartedAt))
		}
		rows = append(rows, []string{st.Name, st.State, pid, uptime, fmt.Sprint(st.Restarts), statusInfo(st, now)})
	}
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], len(cell))
		}
	}
	for r, row := range rows {
		var b strings.Builder
		for i, cell := range row {
			if i == len(row)-1 {
				b.WriteString(cell)
				break
			}
			text := cell
			if c := stateColor(cell); color && r > 0 && i == 1 && c != "" {
				text = c + cell + colorReset
			}
			b.WriteString(text + strings.Repeat(" ", widths[i]-len(cell)+2))
		}
		_, _ = fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

func stateColor(state string) string {
	switch state {
	case "running":
		return colorGreen
	case "crashed", "crash_loop":
		return colorRed
	case "starting", "waiting", "stopping", "backoff":
		return colorYellow
	case "stopped", "exited":
		return colorDim
	}
	return ""
}

// statusInfo explains what the state alone does not.
func statusInfo(st api.InstanceStatus, now time.Time) string {
	var parts []string
	if st.CrashLoop {
		parts = append(parts, "crash loop")
	}
	if st.NextAttempt != nil {
		parts = append(parts, "next try in "+shortDuration(st.NextAttempt.Sub(now)))
	}
	switch st.State {
	case "crashed", "exited", "backoff", "crash_loop":
		if st.LastExit != nil {
			parts = append(parts, "last exit: "+exitText(*st.LastExit))
		}
	case "stopped":
		if s := st.LastStop; s != nil && s.Forced {
			parts = append(parts, "killed after "+stopDuration(s.DurationMS))
		}
	}
	return strings.Join(parts, ", ")
}

func exitText(e api.ExitStatus) string {
	if e.Signal != "" {
		return "signal " + e.Signal
	}
	return fmt.Sprintf("code %d", e.Code)
}

// shortDuration prints 42s, 3m12s, 2h05m or 3d04h.
func shortDuration(d time.Duration) string {
	d = max(d, 0).Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

// stopDuration prints 120ms or 1.2s.
func stopDuration(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Second {
		return d.String()
	}
	return d.Round(100 * time.Millisecond).String()
}
