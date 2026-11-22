package logs

import (
	"fmt"
	"strings"
	"testing"
)

func lineOn(s Stream, text string) Line { return Line{Time: t0, Stream: s, Text: []byte(text)} }

func TestRingKeepsLastLines(t *testing.T) {
	r := newRing(3, 1<<20)
	if got := r.tail(10, nil); len(got) != 0 {
		t.Fatalf("empty ring: %v", got)
	}
	for i := 1; i <= 5; i++ {
		r.add(line(fmt.Sprint(i)))
	}
	if got := texts(r.tail(0, nil)); strings.Join(got, ",") != "3,4,5" {
		t.Fatalf("got %v", got)
	}
	if got := texts(r.tail(2, nil)); strings.Join(got, ",") != "4,5" {
		t.Fatalf("tail 2: %v", got)
	}
	for i := 6; i <= 12; i++ { // wraps several times
		r.add(line(fmt.Sprint(i)))
	}
	if got := texts(r.tail(0, nil)); strings.Join(got, ",") != "10,11,12" {
		t.Fatalf("after wrap: %v", got)
	}
}

func TestRingBytesLimit(t *testing.T) {
	big := strings.Repeat("x", 100)
	r := newRing(1000, 3*line(big).size())
	for i := 0; i < 5; i++ {
		r.add(line(big))
	}
	if n := len(r.tail(0, nil)); n != 3 {
		t.Fatalf("%d lines kept, want 3", n)
	}
	r.add(line(strings.Repeat("y", 1000))) // bigger than the limit alone
	if got := r.tail(0, nil); len(got) != 1 || got[0].Text[0] != 'y' {
		t.Fatalf("got %d lines", len(got))
	}
	for i := 0; i < 20; i++ {
		r.add(line("z"))
	}
	if got, want := len(r.tail(0, nil)), r.maxBytes/line("z").size(); got != want || r.bytes > r.maxBytes {
		t.Fatalf("%d lines (want %d), %d bytes", got, want, r.bytes)
	}
}

func TestRingDefaults(t *testing.T) {
	r := newRing(ringLines, ringBytes)
	for i := 0; i < 2500; i++ { // wraps once the slice is full
		r.add(line(fmt.Sprint(i)))
	}
	got := r.tail(0, nil)
	if len(got) != ringLines || string(got[0].Text) != "1500" || string(got[len(got)-1].Text) != "2499" {
		t.Fatalf("%d lines, first %q", len(got), got[0].Text)
	}
}

func TestRingTailStreams(t *testing.T) {
	r := newRing(10, 1<<20)
	r.add(lineOn(Stdout, "o1"))
	r.add(lineOn(Stderr, "e1"))
	r.add(lineOn(System, "s1"))
	r.add(lineOn(Stdout, "o2"))
	r.add(lineOn(Stderr, "e2"))
	onlyErr := func(s Stream) bool { return s == Stderr }
	if got := texts(r.tail(0, onlyErr)); strings.Join(got, ",") != "e1,e2" {
		t.Fatalf("stderr: %v", got)
	}
	if got := texts(r.tail(1, onlyErr)); strings.Join(got, ",") != "e2" {
		t.Fatalf("stderr tail 1: %v", got)
	}
	if got := texts(r.tail(3, nil)); strings.Join(got, ",") != "s1,o2,e2" {
		t.Fatalf("all: %v", got)
	}
}

func TestFilter(t *testing.T) {
	tests := []struct {
		f    Filter
		inst string
		want bool
	}{
		{Filter{}, "api:1", true},
		{Filter{Service: "api"}, "api:2", true},
		{Filter{Service: "api"}, "api2:1", false},
		{Filter{Instance: "api:1"}, "api:1", true},
		{Filter{Instance: "api:1"}, "api:10", false},
	}
	for _, tt := range tests {
		if got := tt.f.match(tt.inst); got != tt.want {
			t.Errorf("%+v.match(%q) = %v", tt.f, tt.inst, got)
		}
	}
}

func TestHub(t *testing.T) {
	h := newHub()
	all := h.subscribe(Filter{}, 10)
	api := h.subscribe(Filter{Service: "api"}, 10)
	slow := h.subscribe(Filter{Instance: "web:1"}, 1)
	h.publish(Entry{"api:1", line("a")})
	h.publish(Entry{"web:1", line("w1")})
	h.publish(Entry{"web:1", line("w2")}) // slow is full
	if n := len(all.C()); n != 3 {
		t.Errorf("all got %d", n)
	}
	if e := <-api.C(); e.Instance != "api:1" || string(e.Text) != "a" || len(api.C()) != 0 {
		t.Errorf("api got %+v", e)
	}
	if slow.Dropped() != 1 || len(slow.C()) != 1 {
		t.Errorf("slow: %d dropped, %d queued", slow.Dropped(), len(slow.C()))
	}
	api.Close()
	api.Close()
	if _, ok := <-api.C(); ok {
		t.Error("closed subscription still open")
	}
	h.publish(Entry{"api:1", line("b")}) // no panic on a closed subscription
	h.closeAll()
	for range all.C() {
	}
	slow.Close() // after closeAll: no double close
}
