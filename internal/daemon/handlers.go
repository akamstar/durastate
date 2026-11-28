package daemon

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/events"
	"github.com/akamstar/durastate/internal/ipc"
	"github.com/akamstar/durastate/internal/logs"
	"github.com/akamstar/durastate/internal/supervisor"
	"github.com/akamstar/durastate/pkg/api"
)

const (
	// defaultTailBytes bounds a logs.tail result, well below the 16 MiB a
	// client accepts per line (ipc.MaxResponseSize).
	defaultTailBytes = 8 << 20
	// lineOverhead approximates the JSON around a log line.
	lineOverhead = 128
	// followBuffer is the subscription buffer of a stream.
	followBuffer = 1024
)

// handlers serves the IPC methods from the daemon components.
type handlers struct {
	sup     *supervisor.Supervisor
	logs    *logs.Manager
	bus     *events.Bus
	history *events.History
	info    api.DaemonInfo
	log     *slog.Logger

	// killCtx is used by stop and restart instead of the request context:
	// cancelling a stop context kills the processes, and a client leaving
	// must not turn a graceful stop into a kill. It ends on a forced
	// shutdown only.
	killCtx   context.Context
	stopping  func() bool // the daemon shuts down: no more changes
	shutdown  func()      // asks the daemon to stop, returns at once
	tailBytes int
}

func (h *handlers) methods() ipc.Methods {
	op := api.RoleOperator
	return ipc.Methods{
		api.MethodStatus:         {Role: op, Call: h.status},
		api.MethodServiceStart:   {Role: op, Call: h.start},
		api.MethodServiceStop:    {Role: op, Call: h.stop},
		api.MethodServiceRestart: {Role: op, Call: h.restart},
		api.MethodLogsTail:       {Role: op, Call: h.logsTail},
		api.MethodLogsFollow:     {Role: op, Stream: h.logsFollow},
		api.MethodEventsList:     {Role: op, Call: h.eventsList},
		api.MethodEventsFollow:   {Role: op, Stream: h.eventsFollow},
		api.MethodDaemonInfo:     {Role: op, Call: h.daemonInfo},
		api.MethodDaemonShutdown: {Role: api.RoleAdmin, Call: h.daemonShutdown},
	}
}

func (h *handlers) status(c *ipc.Call) (any, error) {
	var p api.StatusParams
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	var sts []supervisor.Status
	if p.Service == "" {
		sts = h.sup.Status()
	} else {
		svc := h.sup.Service(p.Service)
		if svc == nil {
			return nil, unknownService(p.Service)
		}
		sts = svc.Status()
	}
	out := api.StatusResult{Instances: make([]api.InstanceStatus, 0, len(sts))}
	for _, st := range sts {
		out.Instances = append(out.Instances, instanceStatus(st))
	}
	return out, nil
}

// services resolves the target of a service.* call, in file order.
func (h *handlers) services(c *ipc.Call) ([]*supervisor.Service, api.ServiceParams, error) {
	var p api.ServiceParams
	if err := c.Decode(&p); err != nil {
		return nil, p, err
	}
	switch {
	case h.stopping():
		return nil, p, api.Errorf(api.CodeUnavailable, "the daemon is shutting down")
	case p.All && p.Name != "":
		return nil, p, api.Errorf(api.CodeBadRequest, "give a service name or all, not both")
	case p.All:
		return h.sup.Services(), p, nil
	case p.Name == "":
		return nil, p, api.Errorf(api.CodeBadRequest, "a service name or all is required")
	}
	svc := h.sup.Service(p.Name)
	if svc == nil {
		return nil, p, unknownService(p.Name)
	}
	return []*supervisor.Service{svc}, p, nil
}

// start returns once the start is requested; the state shows in status.
func (h *handlers) start(c *ipc.Call) (any, error) {
	svcs, _, err := h.services(c)
	if err != nil {
		return nil, err
	}
	for _, svc := range svcs {
		svc.Start()
	}
	return nil, nil
}

// stop returns once every instance is stopped. Services stop in parallel.
func (h *handlers) stop(c *ipc.Call) (any, error) {
	svcs, _, err := h.services(c)
	if err != nil {
		return nil, err
	}
	reports := make([][]supervisor.StopReport, len(svcs))
	var wg sync.WaitGroup
	for i, svc := range svcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = svc.Stop(h.killCtx)
		}()
	}
	wg.Wait()
	out := api.StopResult{Reports: []api.StopReport{}}
	for _, rs := range reports {
		for _, r := range rs {
			out.Reports = append(out.Reports, stopReport(r))
		}
	}
	return out, nil
}

// restart returns once every instance is restarted, one service at a time.
func (h *handlers) restart(c *ipc.Call) (any, error) {
	svcs, p, err := h.services(c)
	if err != nil {
		return nil, err
	}
	for _, svc := range svcs {
		svc.Restart(h.killCtx, p.Rolling)
	}
	return nil, nil
}

// instances returns the instance names of a target: "api:1", every
// instance of "api", or every instance when empty.
func (h *handlers) instances(target string) ([]string, error) {
	var names []string
	svc, _, isInstance := strings.Cut(target, ":")
	for _, st := range h.sup.Status() {
		switch {
		case target == "",
			isInstance && st.Name == target,
			!isInstance && st.Service == svc:
			names = append(names, st.Name)
		}
	}
	if len(names) == 0 && target != "" {
		if isInstance {
			return nil, api.Errorf(api.CodeNotFound, "unknown instance %q", target)
		}
		return nil, unknownService(target)
	}
	return names, nil
}

// streams returns the filter of the stdout and stderr flags: neither
// means both. Lifecycle markers are always kept.
func streams(stdout, stderr bool) func(logs.Stream) bool {
	if !stdout && !stderr {
		stdout, stderr = true, true
	}
	return func(s logs.Stream) bool {
		switch s {
		case logs.Stdout:
			return stdout
		case logs.Stderr:
			return stderr
		}
		return true
	}
}

// logsTail merges the lines kept in memory for the target instances,
// oldest first, within n lines and the size limit (newest kept).
func (h *handlers) logsTail(c *ipc.Call) (any, error) {
	var p api.LogsTailParams
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	if p.Target == "" {
		return nil, api.Errorf(api.CodeBadRequest, "a target (service or instance) is required")
	}
	names, err := h.instances(p.Target)
	if err != nil {
		return nil, err
	}
	keep := streams(p.Stdout, p.Stderr)
	lines := []api.LogLine{}
	for _, name := range names {
		for _, l := range h.logs.Tail(name, p.N, keep) {
			lines = append(lines, logLine(name, l))
		}
	}
	slices.SortStableFunc(lines, func(a, b api.LogLine) int { return a.Time.Compare(b.Time) })
	if p.N > 0 && len(lines) > p.N {
		lines = lines[len(lines)-p.N:]
	}
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		size += len(lines[i].Line) + len(lines[i].Instance) + lineOverhead
		if size > h.tailBytes {
			lines = lines[i+1:]
			break
		}
	}
	return api.LogsTailResult{Lines: lines}, nil
}

func (h *handlers) logsFollow(c *ipc.Call) error {
	var p api.LogsFollowParams
	if err := c.Decode(&p); err != nil {
		return err
	}
	var f logs.Filter
	if _, err := h.instances(p.Target); err != nil {
		return err
	}
	if strings.Contains(p.Target, ":") {
		f.Instance = p.Target
	} else {
		f.Service = p.Target
	}
	keep := streams(p.Stdout, p.Stderr)
	sub := h.logs.Subscribe(f, followBuffer)
	defer sub.Close()
	reported := 0
	send := func(e logs.Entry) {
		if n := sub.Dropped(); n > reported {
			c.AddDropped(uint64(n - reported))
			reported = n
		}
		if keep(e.Stream) {
			c.Send(logLine(e.Instance, e.Line))
		}
	}
	for {
		select {
		case <-c.Ctx.Done():
			return c.Ctx.Err()
		case e, ok := <-sub.C():
			if !ok {
				return nil // the logs are closed: the daemon stops
			}
			send(e)
		}
	}
}

func (h *handlers) eventsList(c *ipc.Call) (any, error) {
	var p api.EventsListParams
	if err := c.Decode(&p); err != nil {
		return nil, err
	}
	var since time.Time
	if p.Since != nil {
		since = *p.Since
	}
	out := api.EventsListResult{Events: []api.Event{}}
	for _, e := range h.history.List(p.N, since) {
		out.Events = append(out.Events, event(e))
	}
	return out, nil
}

// eventsFollow streams new events. When the server shuts down, the events
// already received are sent first: a follower sees daemon_stopped.
func (h *handlers) eventsFollow(c *ipc.Call) error {
	sub := h.bus.Subscribe(followBuffer)
	defer sub.Close()
	var reported uint64
	return forward(c.Ctx, sub.C(), func(e events.Event) {
		if n := sub.Dropped(); n > reported {
			c.AddDropped(n - reported)
			reported = n
		}
		c.Send(event(e))
	})
}

// forward sends the events of ch until ctx ends, then the events already
// waiting in ch, and returns ctx.Err().
func forward(ctx context.Context, ch <-chan events.Event, send func(events.Event)) error {
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case e := <-ch:
					send(e)
				default:
					return ctx.Err()
				}
			}
		case e := <-ch:
			send(e)
		}
	}
}

func (h *handlers) daemonInfo(*ipc.Call) (any, error) { return h.info, nil }

// daemonShutdown only asks for the shutdown: the call itself is in flight,
// and the server waits for it before closing.
func (h *handlers) daemonShutdown(c *ipc.Call) (any, error) {
	h.log.Info("shutdown requested", "user", c.Identity.User, "pid", c.Identity.PID)
	h.shutdown()
	return nil, nil
}

func unknownService(name string) *api.Error {
	return api.Errorf(api.CodeNotFound, "unknown service %q", name)
}
