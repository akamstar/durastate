package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/akamstar/durastate/pkg/api"
	"github.com/spf13/cobra"
)

// serviceParams reads the <service|all> argument.
func serviceParams(arg string) api.ServiceParams {
	if arg == "all" {
		return api.ServiceParams{All: true}
	}
	return api.ServiceParams{Name: arg}
}

func targetName(p api.ServiceParams) string {
	if p.All {
		return "all services"
	}
	return p.Name
}

func newStartCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "start <service|all>",
		Short: "Start a service",
		Long: `Start every instance of a service, or of every service with "all". The
command returns once the start is requested: follow it with "dstate status"
or "dstate events -f".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := serviceParams(args[0])
			if err := a.call(cmd.Context(), callTimeout, api.MethodServiceStart, p, nil); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: start requested\n", targetName(p))
			return err
		},
	}
}

func newStopCmd(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "stop <service|all>",
		Short: "Stop a service",
		Long: `Stop every instance of a service gracefully, or of every service with
"all". The service stays stopped until "dstate start" or a daemon restart.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := serviceParams(args[0])
			timeout, err := a.actionTimeout(cmd.Context(), p, false)
			if err != nil {
				return err
			}
			var r api.StopResult
			if err := a.call(cmd.Context(), timeout, api.MethodServiceStop, p, &r); err != nil {
				return err
			}
			printStopReports(cmd.OutOrStdout(), r.Reports)
			return nil
		},
	}
}

func newRestartCmd(a *app) *cobra.Command {
	var rolling bool
	cmd := &cobra.Command{
		Use:   "restart <service|all>",
		Short: "Restart a service",
		Long: `Restart every instance of a service, or of every service with "all".
With --rolling, instances restart one at a time: the service keeps running.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p := serviceParams(args[0])
			p.Rolling = rolling
			timeout, err := a.actionTimeout(cmd.Context(), p, true)
			if err != nil {
				return err
			}
			if err := a.call(cmd.Context(), timeout, api.MethodServiceRestart, p, nil); err != nil {
				return err
			}
			how := ""
			if rolling {
				how = " (rolling)"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: restarted%s\n", targetName(p), how)
			return err
		},
	}
	cmd.Flags().BoolVar(&rolling, "rolling", false, "restart the instances one at a time")
	return cmd
}

// actionTimeout asks the daemon for the stop_timeout of the targets and
// returns how long a stop (or restart) may take. It also reports an
// unknown service before anything is done.
func (a *app) actionTimeout(ctx context.Context, p api.ServiceParams, restart bool) (time.Duration, error) {
	var r api.StatusResult
	if err := a.call(ctx, callTimeout, api.MethodStatus, api.StatusParams{Service: p.Name}, &r); err != nil {
		return 0, err
	}
	return waitFor(r.Instances, restart, p.Rolling), nil
}

// waitFor sizes the wait: services stop their instances in parallel, so a
// stop takes the longest stop_timeout. A restart handles one service at a
// time, and a rolling one one instance at a time.
func waitFor(insts []api.InstanceStatus, restart, rolling bool) time.Duration {
	perService := map[string]time.Duration{}
	var order []string
	var longest time.Duration
	for _, st := range insts {
		d := time.Duration(st.StopTimeoutMS)*time.Millisecond + stopMargin
		if _, ok := perService[st.Service]; !ok {
			order = append(order, st.Service)
		}
		if rolling {
			perService[st.Service] += d
		} else {
			perService[st.Service] = max(perService[st.Service], d)
		}
		longest = max(longest, d)
	}
	if !restart {
		return max(longest, stopMargin)
	}
	var total time.Duration
	for _, s := range order {
		total += perService[s]
	}
	return max(total, stopMargin)
}

func printStopReports(w io.Writer, reports []api.StopReport) {
	for _, r := range reports {
		var what string
		switch {
		case r.Forced:
			what = "killed after " + stopDuration(r.DurationMS)
		case r.Graceful:
			what = "stopped gracefully in " + stopDuration(r.DurationMS)
		default:
			what = "already stopped"
		}
		if c := r.StopCommand; c != nil {
			switch {
			case c.Error != "":
				what += ", stop_command failed: " + c.Error
			case c.TimedOut:
				what += ", stop_command timed out"
			case c.Exit.Code != 0 || c.Exit.Signal != "":
				what += ", stop_command exit " + exitText(c.Exit)
			}
		}
		if r.Error != "" {
			what += " (" + r.Error + ")"
		}
		_, _ = fmt.Fprintf(w, "%s: %s\n", r.Instance, what)
	}
}
