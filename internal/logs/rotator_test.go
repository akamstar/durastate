package logs

import (
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akamstar/durastate/internal/clock/fakeclock"
)

// warnings records the messages of a rotator or sink.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) add(msg string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		msg += ": " + err.Error()
	}
	w.msgs = append(w.msgs, msg)
}

func (w *warnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.msgs...)
}

func newTestRotator(t *testing.T, l Limits) (*rotator, *fakeclock.Clock, *warnings) {
	t.Helper()
	clk := fakeclock.New(time.Date(2026, 11, 22, 18, 30, 1, 0, time.Local))
	w := &warnings{}
	r, err := openRotator(filepath.Join(t.TempDir(), "api", "1.out.log"), l, clk, w.add)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r, clk, w
}

func write(t *testing.T, r *rotator, s string) {
	t.Helper()
	if n, err := r.Write([]byte(s)); err != nil || n != len(s) {
		t.Fatalf("Write = %d, %v", n, err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readGzip(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestRotatorAppendsAndCreatesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "1.out.log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := openRotator(path, Limits{MaxSize: 1 << 20}, fakeclock.New(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	write(t, r, "new\n")
	if r.size != 8 {
		t.Errorf("size = %d, want 8 (existing content counted)", r.size)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, path); got != "old\nnew\n" {
		t.Fatalf("content %q", got)
	}
	if err := r.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
}

func TestRotatorRotatesBySize(t *testing.T) {
	r, clk, _ := newTestRotator(t, Limits{MaxSize: 10})
	write(t, r, "aaaa\n")
	write(t, r, "bbbb\n") // exactly 10: no rotation
	clk.Advance(1500 * time.Millisecond)
	write(t, r, "cccc\n") // would exceed: rotate first
	r.sync()
	dir := filepath.Dir(r.path)
	archived := filepath.Join(dir, "1.out-20261122T183002.500.log")
	if got := read(t, archived); got != "aaaa\nbbbb\n" {
		t.Fatalf("archive %q (files %v)", got, names(t, dir))
	}
	if got := read(t, r.path); got != "cccc\n" {
		t.Fatalf("current %q", got)
	}
}

func TestRotatorWriteBiggerThanMaxSize(t *testing.T) {
	r, _, _ := newTestRotator(t, Limits{MaxSize: 4})
	write(t, r, "0123456789\n") // empty file: written whole, never split
	write(t, r, "x\n")
	r.sync()
	if got := read(t, r.path); got != "x\n" {
		t.Fatalf("current %q", got)
	}
	if a := r.archives(); len(a) != 1 || read(t, a[0].path) != "0123456789\n" {
		t.Fatalf("archives %+v", a)
	}
}

func TestRotatorSameTimestamp(t *testing.T) {
	r, _, _ := newTestRotator(t, Limits{MaxSize: 2})
	for _, s := range []string{"1\n", "2\n", "3\n", "4\n"} {
		write(t, r, s) // the clock never moves: names get a counter
	}
	r.sync()
	a := r.archives()
	if len(a) != 3 {
		t.Fatalf("archives %v", names(t, filepath.Dir(r.path)))
	}
	// Newest first, even within the same millisecond.
	for i, want := range []string{"3\n", "2\n", "1\n"} {
		if got := read(t, a[i].path); got != want {
			t.Errorf("archive %d (%s) = %q, want %q", i, filepath.Base(a[i].path), got, want)
		}
	}
}

func TestRotatorMaxFiles(t *testing.T) {
	r, clk, _ := newTestRotator(t, Limits{MaxSize: 2, MaxFiles: 2})
	for _, s := range []string{"1\n", "2\n", "3\n", "4\n", "5\n"} {
		write(t, r, s)
		clk.Advance(time.Second)
	}
	r.sync()
	a := r.archives()
	if len(a) != 2 || read(t, a[0].path) != "4\n" || read(t, a[1].path) != "3\n" {
		t.Fatalf("archives %v", names(t, filepath.Dir(r.path)))
	}
}

func TestRotatorMaxAge(t *testing.T) {
	r, clk, _ := newTestRotator(t, Limits{MaxSize: 2, MaxAge: 24 * time.Hour})
	write(t, r, "1\n")
	write(t, r, "2\n") // archive "1" stamped now
	clk.Advance(20 * time.Hour)
	write(t, r, "3\n") // archive "2" stamped now+20h
	r.sync()
	if n := len(r.archives()); n != 2 {
		t.Fatalf("%d archives", n)
	}
	clk.Advance(5 * time.Hour) // "1" is 25h old, "2" only 5h
	r.SetLimits(Limits{MaxSize: 2, MaxAge: 24 * time.Hour})
	r.sync()
	if a := r.archives(); len(a) != 1 || read(t, a[0].path) != "2\n" {
		t.Fatalf("archives %v", names(t, filepath.Dir(r.path)))
	}
}

func TestRotatorCompress(t *testing.T) {
	r, clk, _ := newTestRotator(t, Limits{MaxSize: 6, Compress: true})
	dir := filepath.Dir(r.path)
	stale := filepath.Join(dir, "1.out-20260101T000000.000.log.gz.tmp")
	if err := os.WriteFile(stale, []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.removeTemp()
	write(t, r, "hello\n")
	clk.Advance(time.Second)
	write(t, r, "world\n")
	r.sync()
	a := r.archives()
	if len(a) != 1 || !a[0].gz || !strings.HasSuffix(a[0].path, ".log.gz") {
		t.Fatalf("archives %v", names(t, dir))
	}
	if got := readGzip(t, a[0].path); got != "hello\n" {
		t.Fatalf("gzip content %q", got)
	}
	for _, n := range names(t, dir) {
		if strings.HasSuffix(n, ".tmp") || n == "1.out-20261122T183001.000.log" {
			t.Errorf("left over: %s", n)
		}
	}
}

func TestRotatorCompressesLeftovers(t *testing.T) {
	dir := t.TempDir()
	left := filepath.Join(dir, "1.out-20261122T100000.000.log")
	if err := os.WriteFile(left, []byte("from a previous run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := openRotator(filepath.Join(dir, "1.out.log"), Limits{MaxSize: 100, Compress: true}, fakeclock.New(time.Now()), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	r.sync()
	if got := readGzip(t, left+".gz"); got != "from a previous run\n" {
		t.Fatalf("got %q", got)
	}
}

// TestCompressStopped checks that an aborted compression keeps the
// archive intact for the next start and leaves no temporary file.
func TestCompressStopped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "1.out-20261122T100000.000.log")
	if err := os.WriteFile(path, []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	close(stop)
	if err := compress(path, stop); !errors.Is(err, errStopped) {
		t.Fatalf("compress = %v", err)
	}
	if got := read(t, path); got != "kept\n" {
		t.Fatalf("archive %q", got)
	}
	if n := names(t, dir); len(n) != 1 {
		t.Fatalf("files %v", n)
	}
}

// TestMillStopped checks that a closing rotator leaves its archives
// uncompressed, without warning, instead of delaying Close.
func TestMillStopped(t *testing.T) {
	dir := t.TempDir()
	left := filepath.Join(dir, "1.out-20261122T100000.000.log")
	if err := os.WriteFile(left, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &warnings{}
	stop := make(chan struct{})
	close(stop)
	r := &rotator{path: filepath.Join(dir, "1.out.log"), clock: fakeclock.New(time.Now()), warn: w.add,
		limits: Limits{Compress: true}, stop: stop}
	r.millOnce()
	if got := read(t, left); got != "x\n" {
		t.Fatalf("archive %q", got)
	}
	if msgs := w.all(); len(msgs) != 0 {
		t.Errorf("warnings %q", msgs)
	}
}

func TestRotatorLimitsHot(t *testing.T) {
	r, _, _ := newTestRotator(t, Limits{MaxSize: 100})
	write(t, r, "12345\n")
	r.SetLimits(Limits{MaxSize: 8})
	write(t, r, "6789\n")
	r.sync()
	if len(r.archives()) != 1 || read(t, r.path) != "6789\n" {
		t.Fatalf("new max_size not applied: %v", names(t, filepath.Dir(r.path)))
	}
}

func TestListArchivesIgnoresOthers(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{
		"1.out-20261122T100000.000.log",
		"1.out-20261122T110000.000.log.gz",
		"1.out-20261122T110000.000-3.log",
		"1.out.log",
		"1.err-20261122T120000.000.log",
		"11.out-20261122T120000.000.log",
		"1.out-2026.log",
		"1.out-20261122T100000.000.log.gz.tmp",
	} {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "1.out-20261122T130000.000.log"), 0o755); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range listArchives(dir, "1.out") {
		got = append(got, filepath.Base(a.path))
	}
	want := "1.out-20261122T110000.000-3.log 1.out-20261122T110000.000.log.gz 1.out-20261122T100000.000.log"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v", got)
	}
	if listArchives(filepath.Join(dir, "none"), "1.out") != nil {
		t.Fatal("missing dir")
	}
}

func TestOpenRotatorError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openRotator(filepath.Join(file, "x", "1.out.log"), Limits{}, fakeclock.New(time.Now()), nil); err == nil {
		t.Fatal("no error under a regular file")
	}
}

// TestRotatorLockedFile holds the current file open without delete sharing,
// as some editors do on Windows: rotation fails, writing goes on, and the
// rotation is retried later.
func TestRotatorLockedFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("renaming an open file always works on Unix")
	}
	r, clk, w := newTestRotator(t, Limits{MaxSize: 4})
	write(t, r, "abc\n")
	lock, err := os.Open(r.path) // no FILE_SHARE_DELETE
	if err != nil {
		t.Fatal(err)
	}
	write(t, r, "def\n")
	write(t, r, "ghi\n") // still inside the retry delay: no new attempt
	if got := read(t, r.path); got != "abc\ndef\nghi\n" {
		t.Fatalf("current %q", got)
	}
	if msgs := w.all(); len(msgs) != 1 || !strings.Contains(msgs[0], "cannot rotate") {
		t.Fatalf("warnings %q", msgs)
	}
	_ = lock.Close()
	clk.Advance(renameRetry)
	write(t, r, "jkl\n")
	r.sync()
	if got := read(t, r.path); got != "jkl\n" {
		t.Fatalf("current %q after retry", got)
	}
	if msgs := w.all(); len(msgs) != 2 || !strings.Contains(msgs[1], "works again") {
		t.Fatalf("warnings %q", msgs)
	}
}

// TestRotatorSharedReader checks that our own readers never block rotation.
func TestRotatorSharedReader(t *testing.T) {
	r, _, w := newTestRotator(t, Limits{MaxSize: 4})
	write(t, r, "abc\n")
	f, err := openRead(r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	write(t, r, "def\n")
	r.sync()
	if got := read(t, r.path); got != "def\n" || len(w.all()) != 0 {
		t.Fatalf("current %q, warnings %q", got, w.all())
	}
	b, _ := io.ReadAll(f)
	if string(b) != "abc\n" {
		t.Fatalf("reader got %q", b)
	}
}

func TestRotatorReopen(t *testing.T) {
	r, clk, _ := newTestRotator(t, Limits{MaxSize: 100})
	_ = r.f.Close()
	r.f = nil
	dir := filepath.Dir(r.path)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o644); err != nil { // the directory is now a file
		t.Fatal(err)
	}
	if _, err := r.Write([]byte("x\n")); err == nil {
		t.Fatal("write succeeded")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write([]byte("x\n")); err != errNotOpen {
		t.Fatalf("reopened before the delay: %v", err)
	}
	clk.Advance(reopenRetry)
	write(t, r, "back\n")
	if got := read(t, r.path); got != "back\n" {
		t.Fatalf("got %q", got)
	}
}
