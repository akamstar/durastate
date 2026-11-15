package supervisor

import (
	"context"
	"errors"
	"sync"

	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
)

// Supervisor runs every service of a config.
type Supervisor struct {
	deps     Deps
	services []*Service // in file order
}

// New creates the services of cfg, all stopped. deps.Manager is required;
// a bus is created when deps.Bus is nil.
func New(deps Deps, cfg *config.Config) (*Supervisor, error) {
	if deps.Manager == nil {
		return nil, errors.New("supervisor: no process manager")
	}
	if deps.Bus == nil {
		deps.Bus = events.NewBus()
	}
	deps = deps.withDefaults()
	s := &Supervisor{deps: deps}
	for _, sc := range cfg.Services {
		svc, err := newService(deps, sc)
		if err != nil {
			s.Shutdown(context.Background())
			return nil, err
		}
		s.services = append(s.services, svc)
	}
	return s, nil
}

// Bus returns the event bus of the supervisor.
func (s *Supervisor) Bus() *events.Bus { return s.deps.Bus }

// Services returns the services, in file order.
func (s *Supervisor) Services() []*Service { return append([]*Service(nil), s.services...) }

// Service returns the named service, or nil.
func (s *Supervisor) Service(name string) *Service {
	for _, svc := range s.services {
		if svc.Name() == name {
			return svc
		}
	}
	return nil
}

// StartAll starts the services with autostart.
func (s *Supervisor) StartAll() {
	for _, svc := range s.services {
		if svc.Config().Autostart {
			svc.Start()
		}
	}
}

// Shutdown stops every service in parallel, each within its stop_timeout,
// and releases them. Cancelling ctx kills what is still running.
func (s *Supervisor) Shutdown(ctx context.Context) {
	var wg sync.WaitGroup
	for _, svc := range s.services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.Close(ctx)
		}()
	}
	wg.Wait()
}

// Status returns the status of every instance, services in file order.
func (s *Supervisor) Status() []Status {
	var out []Status
	for _, svc := range s.services {
		out = append(out, svc.Status()...)
	}
	return out
}
