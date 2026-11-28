// Package cli defines the dstate command line interface.
package cli

import (
	"io"
	"os"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/paths"
	"github.com/akamstar/durastate/internal/proc"
	"github.com/spf13/cobra"
)

// BuildInfo describes the running binary. Values are set at build time.
type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

// app holds what commands depend on, so tests can replace it.
type app struct {
	info       BuildInfo
	paths      paths.Resolver
	loadOpts   config.Options
	configFlag string
	ipcFlag    string

	// For tests; nil means the real ones.
	newManager func() (proc.Manager, error)
	signals    func() (<-chan os.Signal, func())
	newDialer  func(addr string) ipc.DialFunc
	isTerminal func(w io.Writer) bool
}

// NewRootCmd returns the top-level dstate command.
func NewRootCmd(info BuildInfo) *cobra.Command {
	return newRootCmd(&app{info: info, paths: paths.Host()})
}

func newRootCmd(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:           "dstate",
		Short:         "Keep your processes running, the declarative way",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVarP(&a.configFlag, "config", "c", "",
		"config file (default: $"+paths.EnvConfig+", $"+paths.EnvHome+"/dstate.yaml or the OS location)")
	root.PersistentFlags().StringVar(&a.ipcFlag, "ipc", "",
		"daemon address, a pipe name or a socket path (default: $"+paths.EnvIPC+" or the OS location)")
	root.AddCommand(
		newVersionCmd(a),
		newValidateCmd(a),
		newConfigCmd(a),
		newInitCmd(),
		newRunCmd(a),
		newLogsCmd(a),
		newStatusCmd(a),
		newStartCmd(a),
		newStopCmd(a),
		newRestartCmd(a),
		newEventsCmd(a),
	)
	return root
}

// configPath returns the config file to use: an explicit argument, then
// --config, then the environment and OS defaults.
func (a *app) configPath(arg string) string {
	switch {
	case arg != "":
		return arg
	case a.configFlag != "":
		return a.configFlag
	default:
		return a.paths.ConfigFile()
	}
}
