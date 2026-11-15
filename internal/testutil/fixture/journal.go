package fixture

import (
	"bufio"
	"errors"
	"os"
	"strconv"
	"strings"
)

// Entry is one journal line.
type Entry struct {
	PID    int
	Name   string
	Event  string
	Fields map[string]string
}

// ReadJournal parses a journal file. A missing file yields no entries.
func ReadJournal(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		e := Entry{Fields: map[string]string{}}
		for _, kv := range strings.Fields(sc.Text()) {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "pid":
				e.PID, _ = strconv.Atoi(v)
			case "name":
				e.Name = v
			case "event":
				e.Event = v
			default:
				e.Fields[k] = v
			}
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// Filter returns the entries of the given event.
func Filter(entries []Entry, event string) []Entry {
	var out []Entry
	for _, e := range entries {
		if e.Event == event {
			out = append(out, e)
		}
	}
	return out
}

// PIDs returns the PIDs of the processes that logged "start".
func PIDs(entries []Entry) []int {
	var out []int
	for _, e := range Filter(entries, "start") {
		out = append(out, e.PID)
	}
	return out
}
