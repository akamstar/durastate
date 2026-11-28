package supervisor

import (
	"context"
	"fmt"
	"sync"

	"github.com/akamstar/durastate/internal/config"
)

// Service runs the replicas of a configured service. Its operations are
// serialized; Status stays available while one of them is in progress.
type Service struct {
	deps Deps
	ops  sync.Mutex // serializes operations

	mu        sync.RWMutex // guards the fields below
	cfg       *config.Service
	instances []*Instance // instance n at index n-1
	wanted    bool        // started and not stopped since: new replicas start too
}

func newService(deps Deps, cfg *config.Service) (*Service, error) {
	s := &Service{deps: deps, cfg: cfg}
	for n := 1; n <= cfg.Replicas; n++ {
		inst, err := newInstance(deps, cfg, n)
		if err != nil {
			s.Close(context.Background())
			return nil, fmt.Errorf("service %s: %w", cfg.Name, err)
		}
		s.instances = append(s.instances, inst)
	}
	return s, nil
}

// Name returns the service name.
func (s *Service) Name() string { return s.Config().Name }

// Config returns the service definition in use.
func (s *Service) Config() *config.Service {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Instances returns the instances, in index order.
func (s *Service) Instances() []*Instance {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]*Instance(nil), s.instances...)
}

// Status returns the status of every instance, in index order.
func (s *Service) Status() []Status {
	insts := s.Instances()
	out := make([]Status, len(insts))
	for i, inst := range insts {
		out[i] = inst.Status()
	}
	return out
}

// Start starts every instance.
func (s *Service) Start() {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.setWanted(true)
	for _, inst := range s.Instances() {
		inst.Start()
	}
}

// Stop stops every instance in parallel. A stop_command shared by several
// instances runs once.
func (s *Service) Stop(ctx context.Context) []StopReport {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.setWanted(false)
	return stopAll(ctx, s.Instances(), (*Instance).stopWith)
}

// Restart restarts every instance. Rolling restarts them one at a time;
// otherwise all are stopped, then all started.
func (s *Service) Restart(ctx context.Context, rolling bool) {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.setWanted(true)
	insts := s.Instances()
	if rolling {
		for _, inst := range insts {
			inst.Restart(ctx)
		}
		return
	}
	stopAll(ctx, insts, (*Instance).stopWith)
	for _, inst := range insts {
		inst.Start()
	}
}

// Scale changes the number of instances. Removed instances are the ones
// with the highest index; new ones start if the service is started.
func (s *Service) Scale(ctx context.Context, replicas int) error {
	s.ops.Lock()
	defer s.ops.Unlock()
	insts := s.Instances()
	cfg := s.Config()
	switch {
	case replicas < len(insts):
		removed := insts[replicas:]
		s.mu.Lock()
		s.instances = insts[:replicas]
		s.mu.Unlock()
		stopAll(ctx, removed, (*Instance).closeWith)
	case replicas > len(insts):
		s.mu.RLock()
		wanted := s.wanted
		s.mu.RUnlock()
		for n := len(insts) + 1; n <= replicas; n++ {
			inst, err := newInstance(s.deps, cfg, n)
			if err != nil {
				return fmt.Errorf("service %s: %w", cfg.Name, err)
			}
			s.mu.Lock()
			s.instances = append(s.instances, inst)
			s.mu.Unlock()
			if wanted {
				inst.Start()
			}
		}
	}
	return nil
}

// Update applies the settings that need no restart to every instance.
// The definition is also used for instances added later by Scale.
func (s *Service) Update(cfg *config.Service) {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	for _, inst := range s.Instances() {
		inst.Update(cfg)
	}
}

// Close stops every instance in parallel and releases them.
func (s *Service) Close(ctx context.Context) []StopReport {
	s.ops.Lock()
	defer s.ops.Unlock()
	s.setWanted(false)
	return stopAll(ctx, s.Instances(), (*Instance).closeWith)
}

func (s *Service) setWanted(v bool) {
	s.mu.Lock()
	s.wanted = v
	s.mu.Unlock()
}

// stopAll runs stop on every instance in parallel, sharing stop_command
// runs between them.
func stopAll(ctx context.Context, insts []*Instance, stop func(*Instance, context.Context, *stopGroup) StopReport) []StopReport {
	g := newStopGroup(len(insts))
	reports := make([]StopReport, len(insts))
	var wg sync.WaitGroup
	for i, inst := range insts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reports[i] = stop(inst, ctx, g)
			reports[i].Instance = inst.Name()
		}()
	}
	wg.Wait()
	return reports
}
