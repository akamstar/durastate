package logs

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/akamstar/durastate/internal/clock"
)

// Limits are the rotation settings of a log file.
type Limits struct {
	MaxSize  int64         // rotate before a write would go past it
	MaxFiles int           // archives kept
	MaxAge   time.Duration // archives older than this are deleted; 0 keeps them
	Compress bool          // gzip archives
}

const (
	archiveLayout = "20060102T150405.000"
	renameRetry   = 10 * time.Second // after a failed rotation
	reopenRetry   = time.Second      // after a failed open
)

var errNotOpen = errors.New("log file not open")

// rotator writes to a file and rotates it by size. Archives are named
// "<stem>-<local time>.log[.gz]"; compression and retention run in a
// background worker. Write is called by a single goroutine.
type rotator struct {
	path  string // dir/1.out.log
	clock clock.Clock
	warn  func(msg string, err error)

	mu     sync.Mutex // guards limits and closed
	limits Limits
	closed bool

	f        *os.File
	size     int64
	retryAt  time.Time // next rotation attempt after a failure
	reopenAt time.Time // next open attempt after a failure
	failing  bool      // a rotation failure was reported

	mill chan chan struct{}
	stop chan struct{} // closed by Close to cut a compression short
	done chan struct{}
}

// openRotator opens path for appending, creating its directory. warn
// reports background problems; a nil error means a problem is over.
func openRotator(path string, limits Limits, clk clock.Clock, warn func(string, error)) (*rotator, error) {
	if warn == nil {
		warn = func(string, error) {}
	}
	r := &rotator{path: path, clock: clk, warn: warn, limits: limits,
		mill: make(chan chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := r.open(); err != nil {
		return nil, err
	}
	r.removeTemp()
	go r.runMill()
	r.kick()
	return r, nil
}

func (r *rotator) open() error {
	f, err := openAppend(r.path)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	r.f, r.size = f, st.Size()
	return nil
}

// SetLimits changes the limits; they apply from the next write.
func (r *rotator) SetLimits(l Limits) {
	r.mu.Lock()
	r.limits = l
	r.mu.Unlock()
	r.kick()
}

func (r *rotator) getLimits() Limits {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limits
}

// Write writes p in one piece, rotating first when p would not fit. Callers
// pass whole lines, so a line is never split between two files.
func (r *rotator) Write(p []byte) (int, error) {
	now := r.clock.Now()
	if r.f == nil {
		if now.Before(r.reopenAt) {
			return 0, errNotOpen
		}
		if err := r.open(); err != nil {
			r.reopenAt = now.Add(reopenRetry)
			return 0, err
		}
	}
	if limit := r.getLimits().MaxSize; limit > 0 && r.size > 0 && r.size+int64(len(p)) > limit && !now.Before(r.retryAt) {
		r.rotate(now)
	}
	if r.f == nil {
		return 0, errNotOpen
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate renames the current file and opens a new one. When the rename
// fails (a reader without delete sharing holds the file on Windows), writing
// goes on in the current file and the rotation is retried later.
func (r *rotator) rotate(now time.Time) {
	if err := r.f.Close(); err != nil {
		r.warn("cannot close log file "+r.path, err)
	}
	r.f = nil
	renamed := os.Rename(r.path, r.archiveName(now))
	if renamed != nil {
		r.retryAt = now.Add(renameRetry)
		if !r.failing {
			r.failing = true
			r.warn(fmt.Sprintf("cannot rotate %s, retrying every %s", r.path, renameRetry), renamed)
		}
	} else if r.failing {
		r.failing = false
		r.warn("rotation of "+r.path+" works again", nil)
	}
	if err := r.open(); err != nil {
		r.reopenAt = now.Add(reopenRetry)
		r.warn("cannot open log file "+r.path, err)
	}
	if renamed == nil {
		r.kick()
	}
}

// stem is the file name without ".log": "1.out".
func (r *rotator) stem() string { return strings.TrimSuffix(filepath.Base(r.path), ".log") }

func (r *rotator) archiveName(t time.Time) string {
	base := filepath.Join(filepath.Dir(r.path), r.stem()+"-"+t.In(time.Local).Format(archiveLayout))
	name := base + ".log"
	for i := 2; exists(name) || exists(name+".gz"); i++ {
		name = fmt.Sprintf("%s-%d.log", base, i)
	}
	return name
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// archive is a rotated log file.
type archive struct {
	path string
	time time.Time
	gz   bool
}

// archives lists the rotated files of this rotator, newest first.
func (r *rotator) archives() []archive {
	return listArchives(filepath.Dir(r.path), r.stem())
}

// listArchives lists the rotated files of stem in dir, newest first.
func listArchives(dir, stem string) []archive {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	re := regexp.MustCompile(`^` + regexp.QuoteMeta(stem) + `-(\d{8}T\d{6}\.\d{3})(?:-(\d+))?\.log(\.gz)?$`)
	type entry struct {
		archive
		seq int
	}
	var list []entry
	for _, e := range entries {
		m := re.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		t, err := time.ParseInLocation(archiveLayout, m[1], time.Local)
		if err != nil {
			continue
		}
		seq := 1
		if m[2] != "" {
			_, _ = fmt.Sscan(m[2], &seq)
		}
		list = append(list, entry{archive{filepath.Join(dir, e.Name()), t, m[3] != ""}, seq})
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].time.Equal(list[j].time) {
			return list[i].time.After(list[j].time)
		}
		return list[i].seq > list[j].seq
	})
	out := make([]archive, len(list))
	for i, e := range list {
		out[i] = e.archive
	}
	return out
}

// removeTemp deletes compressions interrupted by a crash.
func (r *rotator) removeTemp() {
	matches, _ := filepath.Glob(filepath.Join(filepath.Dir(r.path), r.stem()+"-*.log.gz.tmp"))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// kick asks the background worker for a pass.
func (r *rotator) kick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	select {
	case r.mill <- nil:
	default:
	}
}

// sync waits for a full pass of the background worker.
func (r *rotator) sync() {
	done := make(chan struct{})
	r.mill <- done
	<-done
}

func (r *rotator) runMill() {
	defer close(r.done)
	for req := range r.mill {
		r.millOnce()
		if req != nil {
			close(req)
		}
	}
}

// millOnce applies retention, then compresses the archives left.
func (r *rotator) millOnce() {
	l := r.getLimits()
	now := r.clock.Now()
	var keep []archive
	for i, a := range r.archives() {
		if (l.MaxFiles > 0 && i >= l.MaxFiles) || (l.MaxAge > 0 && now.Sub(a.time) > l.MaxAge) {
			if err := os.Remove(a.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				r.warn("cannot delete old log file", err)
			}
			continue
		}
		keep = append(keep, a)
	}
	if !l.Compress {
		return
	}
	for _, a := range keep {
		if !a.gz {
			if err := compress(a.path, r.stop); errors.Is(err, errStopped) {
				return // left for the next start
			} else if err != nil {
				r.warn("cannot compress log file", err)
			}
		}
	}
}

var errStopped = errors.New("compression stopped")

// stopReader fails with errStopped once stop is closed.
type stopReader struct {
	io.Reader
	stop <-chan struct{}
}

func (s stopReader) Read(p []byte) (int, error) {
	select {
	case <-s.stop:
		return 0, errStopped
	default:
		return s.Reader.Read(p)
	}
}

// compress gzips path into path.gz through a temporary file, so that a
// crash never leaves a truncated archive, then deletes path. Closing stop
// aborts it and keeps path.
func compress(path string, stop <-chan struct{}) error {
	in, err := openRead(path)
	if err != nil {
		return err
	}
	tmp := path + ".gz.tmp"
	err = gzipTo(tmp, stopReader{in, stop})
	_ = in.Close()
	if err == nil {
		err = os.Rename(tmp, path+".gz")
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Remove(path)
}

func gzipTo(path string, r io.Reader) error {
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, r)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// Close closes the file and waits for the background worker, cutting a
// running compression short: it resumes at the next start.
func (r *rotator) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.stop)
		close(r.mill)
	}
	r.mu.Unlock()
	<-r.done
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
