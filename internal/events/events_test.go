package events

import (
	"sync"
	"testing"
)

func TestAlertable(t *testing.T) {
	if len(Alertable()) != 8 {
		t.Fatalf("Alertable = %v", Alertable())
	}
	for _, k := range Alertable() {
		if !k.IsAlertable() {
			t.Errorf("%s not alertable", k)
		}
	}
	for _, k := range []Kind{Started, Exited, Stopped, Backoff, Waiting} {
		if k.IsAlertable() {
			t.Errorf("%s alertable", k)
		}
	}
	a := Alertable()
	a[0] = "changed"
	if Alertable()[0] != Crashed {
		t.Error("Alertable exposes its internal slice")
	}
}

func TestPublishSubscribe(t *testing.T) {
	b := NewBus()
	b.Publish(Event{Kind: Started}) // no subscriber: nothing happens
	s1, s2 := b.Subscribe(4), b.Subscribe(4)
	b.Publish(Event{Kind: Crashed, Instance: "api:1"})
	for _, s := range []*Subscription{s1, s2} {
		if e := <-s.C(); e.Kind != Crashed || e.Instance != "api:1" {
			t.Errorf("got %+v", e)
		}
	}
}

func TestSlowSubscriberDoesNotBlock(t *testing.T) {
	b := NewBus()
	slow, fast := b.Subscribe(1), b.Subscribe(10)
	for i := 0; i < 5; i++ {
		b.Publish(Event{Kind: Started})
	}
	if slow.Dropped() != 4 || fast.Dropped() != 0 {
		t.Fatalf("dropped: slow %d, fast %d", slow.Dropped(), fast.Dropped())
	}
	if len(fast.C()) != 5 {
		t.Fatalf("fast got %d events", len(fast.C()))
	}
}

func TestClose(t *testing.T) {
	b := NewBus()
	s := b.Subscribe(1)
	s.Close()
	s.Close()
	if _, ok := <-s.C(); ok {
		t.Fatal("channel not closed")
	}
	b.Publish(Event{Kind: Started}) // must not panic on a closed channel
}

func TestConcurrentPublishAndClose(t *testing.T) {
	b := NewBus()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				b.Publish(Event{Kind: Started})
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				s := b.Subscribe(2)
				s.Close()
			}
		}()
	}
	wg.Wait()
}
