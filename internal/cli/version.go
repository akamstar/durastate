package cli

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/spf13/cobra"
)

// versionDialTimeout bounds the daemon lookup of "dstate version": it must
// stay quick when no daemon answers.
const versionDialTimeout = time.Second

type versionOutput struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Go      string `json:"go"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	// Daemon fields, when a daemon answers.
	Daemon         string `json:"daemon,omitempty"`
	DaemonProtocol int    `json:"daemon_protocol,omitempty"`
}

func newVersionCmd(a *app) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Long:  "Print version information, and the version of the daemon when it answers.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := a.info
			out := versionOutput{
				Version: orDefault(info.Version, "dev"),
				Commit:  orDefault(info.Commit, "none"),
				Date:    orDefault(info.Date, "unknown"),
				Go:      runtime.Version(),
				OS:      runtime.GOOS,
				Arch:    runtime.GOARCH,
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), versionDialTimeout)
			if c, err := a.connect(ctx); err == nil {
				out.Daemon, out.DaemonProtocol = c.Hello().Daemon, c.Hello().ProtocolVersion
				_ = c.Close()
			}
			cancel()
			w := cmd.OutOrStdout()
			if asJSON {
				return printJSON(w, out)
			}
			_, err := fmt.Fprintf(w, "dstate %s (commit %s, built %s, %s, %s/%s)\n",
				out.Version, out.Commit, out.Date, out.Go, out.OS, out.Arch)
			if err == nil && out.Daemon != "" {
				_, err = fmt.Fprintf(w, "daemon: %s (protocol %d)\n", out.Daemon, out.DaemonProtocol)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	return cmd
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
