package ratelimit

import (
	"testing"
	"time"
)

func TestBurstThenRefill(t *testing.T) {
	l := New(60, 3) // one token per second, burst 3
	clock := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return clock }

	for i := range 3 {
		if ok, _ := l.Allow("k"); !ok {
			t.Fatalf("request %d within burst refused", i+1)
		}
	}
	ok, retry := l.Allow("k")
	if ok {
		t.Fatal("request over burst allowed")
	}
	if retry != time.Second {
		t.Errorf("retryAfter = %v, want 1s", retry)
	}

	// Refused requests must not use up tokens: after one second exactly one is back.
	clock = clock.Add(time.Second)
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("token did not refill after 1s")
	}
	if ok, _ := l.Allow("k"); ok {
		t.Fatal("second request after refill allowed")
	}
}

func TestKeysAreIndependent(t *testing.T) {
	l := New(60, 1)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("a refused")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("a allowed twice")
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("b refused because of a")
	}
}

func TestSweepDropsIdleBuckets(t *testing.T) {
	l := New(60, 1)
	clock := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return clock }
	l.Allow("old")
	clock = clock.Add(time.Hour)
	l.Allow("new")
	l.Sweep(10 * time.Minute)
	if _, ok := l.buckets["old"]; ok {
		t.Error("idle bucket kept")
	}
	if _, ok := l.buckets["new"]; !ok {
		t.Error("active bucket dropped")
	}
}
