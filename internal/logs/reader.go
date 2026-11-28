package logs

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Source is one log file of an instance, with its archives.
type Source struct {
	Instance   string // "api:1"
	Stream     Stream // Stdout also holds markers, and stderr when merged
	Path       string // current file
	Timestamps bool   // lines start with a timestamp
}

// Sources returns the files of an instance for the given settings. With
// merge_stderr there is a single file, whatever the streams asked.
func Sources(dir, instance string, merged, timestamps, stdout, stderr bool) []Source {
	service, index, _ := strings.Cut(instance, ":")
	base := filepath.Join(dir, service, index)
	if merged {
		return []Source{{instance, Stdout, base + ".log", timestamps}}
	}
	var out []Source
	if stdout {
		out = append(out, Source{instance, Stdout, base + ".out.log", timestamps})
	}
	if stderr {
		out = append(out, Source{instance, Stderr, base + ".err.log", timestamps})
	}
	return out
}

// Exists reports whether the source has a current file or an archive.
func (s Source) Exists() bool {
	return exists(s.Path) || len(s.archives()) > 0
}

func (s Source) archives() []archive {
	return listArchives(filepath.Dir(s.Path), strings.TrimSuffix(filepath.Base(s.Path), ".log"))
}

// Record is a line read back from a log file.
type Record struct {
	Time     time.Time // zero without timestamps
	Instance string
	Stream   Stream
	Text     string // without the timestamp
	Raw      string // the line as written
}

// RecordOf returns a line of instance as Read returns it once written to a
// file with or without timestamps, so that live lines print like files.
func RecordOf(instance string, l Line, timestamps bool) Record {
	r := Record{Instance: instance, Stream: l.Stream,
		Text: string(appendLine(nil, l, false)), Raw: string(appendLine(nil, l, timestamps))}
	if timestamps {
		r.Time = l.Time
	}
	return r
}

// parse splits a line written by a sink.
func (s Source) parse(raw string) Record {
	r := Record{Instance: s.Instance, Stream: s.Stream, Text: raw, Raw: raw}
	if s.Timestamps {
		if ts, text, ok := strings.Cut(raw, " "); ok {
			if t, err := time.Parse(timeLayout, ts); err == nil {
				r.Time, r.Text = t, text
			}
		}
	}
	if strings.HasPrefix(r.Text, "[dstate] ") {
		r.Stream = System
	}
	return r
}

// Query selects records.
type Query struct {
	Last  int       // the last n records; 0 means all
	Since time.Time // records from this time; zero means no limit
	Match func(text string) bool
}

func (q Query) keep(r Record) bool {
	if !q.Since.IsZero() && r.Time.Before(q.Since) {
		return false
	}
	return q.Match == nil || q.Match(r.Text)
}

// Read returns the records of the sources matching q, oldest first. Files
// are read from the newest, and archives only while records are missing.
func Read(sources []Source, q Query) ([]Record, error) {
	var all []Record
	for _, s := range sources {
		recs, err := s.read(q)
		if err != nil {
			return nil, err
		}
		all = append(all, recs...)
	}
	if len(sources) > 1 {
		sort.SliceStable(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
	}
	if q.Last > 0 && len(all) > q.Last {
		all = all[len(all)-q.Last:]
	}
	return all, nil
}

func (s Source) read(q Query) ([]Record, error) {
	files := []string{s.Path}
	for _, a := range s.archives() {
		files = append(files, a.path)
	}
	var out []Record // newest file first, each file in order
	for _, path := range files {
		lines, err := readLines(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var recs []Record
		older := false // the file starts before Since
		for i, raw := range lines {
			r := s.parse(raw)
			if i == 0 && !q.Since.IsZero() && !r.Time.IsZero() && r.Time.Before(q.Since) {
				older = true
			}
			if q.keep(r) {
				recs = append(recs, r)
			}
		}
		out = append(recs, out...)
		if (q.Last > 0 && len(out) >= q.Last) || older {
			break
		}
	}
	if q.Last > 0 && len(out) > q.Last {
		out = out[len(out)-q.Last:]
	}
	return out, nil
}

// readLines reads a log file, gzipped or not.
func readLines(path string) ([]string, error) {
	f, err := openRead(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(f)
		if err != nil {
			return nil, err
		}
		r = zr
	}
	var lines []string
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			lines = append(lines, strings.TrimSuffix(line, "\n"))
		}
		if err == io.EOF {
			return lines, nil
		}
		if err != nil {
			return lines, err
		}
	}
}

// Follower reads the lines appended to a source, across rotations.
type Follower struct {
	src     Source
	f       *os.File
	partial []byte
	buf     []byte
}

// Follow starts after the current end of the source file.
func Follow(src Source) *Follower {
	fl := &Follower{src: src, buf: make([]byte, 64<<10)}
	if f, err := openRead(src.Path); err == nil {
		if _, err := f.Seek(0, io.SeekEnd); err == nil {
			fl.f = f
		} else {
			_ = f.Close()
		}
	}
	return fl
}

// Poll returns the complete lines written since the last call. When the
// file was rotated, the end of the old file is read before the new one.
func (fl *Follower) Poll() []Record {
	var out []Record
	if fl.f == nil {
		f, err := openRead(fl.src.Path)
		if err != nil {
			return nil // not created yet
		}
		fl.f = f
	}
	out = fl.drain(out)
	cur, err1 := fl.f.Stat()
	now, err2 := os.Stat(fl.src.Path)
	switch {
	case err2 != nil: // renamed, new file not created yet
	case err1 == nil && !os.SameFile(cur, now):
		_ = fl.f.Close()
		fl.f, fl.partial = nil, nil
		return append(out, fl.Poll()...)
	case err1 == nil:
		if pos, err := fl.f.Seek(0, io.SeekCurrent); err == nil && now.Size() < pos {
			_, _ = fl.f.Seek(0, io.SeekStart) // truncated
			fl.partial = nil
		}
	}
	return out
}

func (fl *Follower) drain(out []Record) []Record {
	for {
		n, err := fl.f.Read(fl.buf)
		data := fl.buf[:n]
		for len(data) > 0 {
			i := bytes.IndexByte(data, '\n')
			if i < 0 {
				fl.partial = append(fl.partial, data...)
				break
			}
			raw := string(append(fl.partial, data[:i]...))
			fl.partial = fl.partial[:0]
			out = append(out, fl.src.parse(raw))
			data = data[i+1:]
		}
		if err != nil || n == 0 {
			return out
		}
	}
}

// Close releases the file.
func (fl *Follower) Close() {
	if fl.f != nil {
		_ = fl.f.Close()
		fl.f = nil
	}
}
