package logs

import (
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/clock"
	"github.com/akamstar/durastate/internal/config"
	"github.com/akamstar/durastate/internal/events"
)

// Options configures a Manager.
type Options struct {
	Dir   string      // log directory; files go to <Dir>/<service>/
	Clock clock.Clock // defaults to the real clock
	// Warn reports problems with log files (disk full, failed rotation). A
	// nil error means the problem is over. Defaults to discarding.
	Warn func(instance, msg string, err error)
}

// defaultLogs applies to services the Manager was not told about.
var defaultLogs = config.Logs{MaxSize: 50 << 20, MaxFiles: 10, MaxAge: config.Duration(14 * 24 * time.Hour),
	Compress: true, Timestamps: true}

// Manager owns the logs of every instance: files, memory and live
// subscriptions. Its Output method is the supervisor output hook.
type Manager struct {
	dir   string
	clock clock.Clock
	warn  func(instance, msg string, err error)
	hub   *hub

	mu        sync.Mutex
	settings  map[string]config.Logs // by service
	instances map[string]*instanceLogs
	closed    bool
	watching  []*events.Subscription
	watchers  sync.WaitGroup
}

// NewManager returns a Manager writing under o.Dir.
func NewManager(o Options) *Manager {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Warn == nil {
		o.Warn = func(string, string, error) {}
	}
	return &Manager{dir: o.Dir, clock: o.Clock, warn: o.Warn, hub: newHub(),
		settings: map[string]config.Logs{}, instances: map[string]*instanceLogs{}}
}

// Configure sets the log settings of every service of cfg. Running
// instances apply them at once, without restart.
func (m *Manager) Configure(cfg *config.Config) {
	type change struct {
		il *instanceLogs
		l  config.Logs
	}
	var changes []change
	m.mu.Lock()
	for _, s := range cfg.Services {
		m.settings[s.Name] = s.Logs
	}
	for _, il := range m.instances {
		if l, ok := m.settings[il.service]; ok {
			changes = append(changes, change{il, l})
		}
	}
	m.mu.Unlock()
	for _, c := range changes {
		c.il.configure(c.l)
	}
}

// Output returns the writers of a new process of instance ("api:1"). Lines
// go to the instance files, its memory and the subscribers.
func (m *Manager) Output(instance string) (stdout, stderr io.Writer) {
	il := m.instance(instance)
	if il == nil {
		return io.Discard, io.Discard
	}
	now := m.clock.Now
	return newSplitter(Stdout, now, il.emit), newSplitter(Stderr, now, il.emit)
}

func (m *Manager) instance(name string) *instanceLogs {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if il := m.instances[name]; il != nil {
		return il
	}
	service, index, _ := strings.Cut(name, ":")
	l, ok := m.settings[service]
	if !ok {
		l = defaultLogs
	}
	il := &instanceLogs{m: m, name: name, service: service,
		dir: filepath.Join(m.dir, service), index: index, ring: newRing(ringLines, ringBytes)}
	il.configure(l)
	m.instances[name] = il
	return il
}

func (m *Manager) lookup(name string) *instanceLogs {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[name]
}

// Tail returns up to n of the last lines of an instance (all when n <= 0),
// filtered by keep (all streams when nil).
func (m *Manager) Tail(instance string, n int, keep func(Stream) bool) []Line {
	il := m.lookup(instance)
	if il == nil {
		return nil
	}
	return il.ring.tail(n, keep)
}

// Subscribe returns live lines matching f, buffered up to size.
func (m *Manager) Subscribe(f Filter, size int) *Subscription {
	return m.hub.subscribe(f, size)
}

// Remove closes the files of an instance that no longer exists (scale
// down) and forgets its lines. The files are kept.
func (m *Manager) Remove(instance string) {
	m.mu.Lock()
	il := m.instances[instance]
	delete(m.instances, instance)
	m.mu.Unlock()
	if il != nil {
		il.close()
	}
}

// Watch writes lifecycle markers (started, exited, crashed, stopped) in
// the files of the instances, from the events of bus.
func (m *Manager) Watch(bus *events.Bus) {
	sub := bus.Subscribe(256)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		sub.Close()
		return
	}
	m.watching = append(m.watching, sub)
	m.watchers.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.watchers.Done()
		for e := range sub.C() {
			if text := marker(e); text != "" {
				if il := m.lookup(e.Instance); il != nil {
					il.emit(Line{Time: e.Time, Stream: System, Text: []byte(text)})
				}
			}
		}
	}()
}

// marker is the text written in the log of an instance for an event.
func marker(e events.Event) string {
	if e.Instance == "" {
		return ""
	}
	switch e.Kind {
	case events.Started, events.Exited, events.Crashed, events.Stopped, events.StartFailed:
	default:
		return ""
	}
	if e.Message == "" {
		return string(e.Kind)
	}
	return string(e.Kind) + ": " + e.Message
}

// Close writes what is queued, closes every file and ends subscriptions.
func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	watching := m.watching
	m.mu.Unlock()
	for _, s := range watching {
		s.Close()
	}
	m.watchers.Wait()

	m.mu.Lock()
	all := m.instances
	m.instances = map[string]*instanceLogs{}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, il := range all {
		wg.Add(1)
		go func() { defer wg.Done(); il.close() }()
	}
	wg.Wait()
	m.hub.closeAll()
}

// instanceLogs routes the lines of one instance.
type instanceLogs struct {
	m       *Manager
	name    string
	service string
	dir     string
	index   string
	ring    *ring

	mu       sync.RWMutex
	settings config.Logs
	out      *sink // stdout, markers, and stderr when merged
	err      *sink // nil when merged
	closed   bool
}

// emit is called by the splitters of each process, and for markers.
func (il *instanceLogs) emit(l Line) {
	il.ring.add(l)
	il.m.hub.publish(Entry{Instance: il.name, Line: l})
	il.mu.RLock()
	s := il.out
	if l.Stream == Stderr && il.err != nil {
		s = il.err
	}
	if s != nil {
		s.push(l)
	}
	il.mu.RUnlock()
}

// configure applies settings. The file layout changes only with
// merge_stderr; other settings apply to the open files. Old files are
// closed outside the lock, so emit never waits for them.
func (il *instanceLogs) configure(l config.Logs) {
	il.mu.Lock()
	if il.closed {
		il.mu.Unlock()
		return
	}
	old := il.settings
	il.settings = l
	if (il.out != nil || il.err != nil) && old.MergeStderr == l.MergeStderr {
		for _, s := range []*sink{il.out, il.err} {
			if s != nil {
				s.setTimestamps(l.Timestamps)
				s.out.(*rotator).SetLimits(limits(l))
			}
		}
		il.mu.Unlock()
		return
	}
	stale := il.detach()
	il.mu.Unlock()
	closeSinks(stale)

	var out, errs *sink
	if l.MergeStderr {
		out = il.open(il.index+".log", l)
	} else {
		out = il.open(il.index+".out.log", l)
		errs = il.open(il.index+".err.log", l)
	}
	il.mu.Lock()
	if il.closed {
		il.mu.Unlock()
		closeSinks([]*sink{out, errs})
		return
	}
	stale = il.detach()
	il.out, il.err = out, errs
	il.mu.Unlock()
	closeSinks(stale)
}

func limits(l config.Logs) Limits {
	return Limits{MaxSize: int64(l.MaxSize), MaxFiles: l.MaxFiles, MaxAge: time.Duration(l.MaxAge), Compress: l.Compress}
}

// open returns the sink of a file, or nil when it cannot be opened: the
// lines still reach the memory and the subscribers.
func (il *instanceLogs) open(name string, l config.Logs) *sink {
	warn := func(msg string, err error) { il.m.warn(il.name, msg, err) }
	r, err := openRotator(filepath.Join(il.dir, name), limits(l), il.m.clock, warn)
	if err != nil {
		warn("cannot open log file, output is not saved", err)
		return nil
	}
	return newSink(r, l.Timestamps, il.m.clock.Now, warn)
}

// detach removes the sinks from the instance. Call with mu held.
func (il *instanceLogs) detach() []*sink {
	s := []*sink{il.out, il.err}
	il.out, il.err = nil, nil
	return s
}

func closeSinks(sinks []*sink) {
	for _, s := range sinks {
		if s != nil {
			s.close()
		}
	}
}

func (il *instanceLogs) close() {
	il.mu.Lock()
	il.closed = true
	stale := il.detach()
	il.mu.Unlock()
	closeSinks(stale)
}
