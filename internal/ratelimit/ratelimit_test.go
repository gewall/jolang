package ratelimit

import (
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestPerKey_BurstThenRefill(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	l := New(10, 3, c.now)

	for i := range 3 {
		if !l.Allow("JKA") {
			t.Fatalf("request %d of the burst refused", i+1)
		}
	}
	if l.Allow("JKA") {
		t.Fatal("request past the burst allowed")
	}
	c.advance(100 * time.Millisecond) // one token at 10/s
	if !l.Allow("JKA") {
		t.Fatal("refilled token refused")
	}
	if l.Allow("JKA") {
		t.Fatal("second request after one refill allowed")
	}
}

func TestPerKey_KeysAreIndependent(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	l := New(1, 1, c.now)

	if !l.Allow("JKA") || l.Allow("JKA") {
		t.Fatal("JKA burst of 1 not enforced")
	}
	if !l.Allow("JKB") {
		t.Fatal("JKB was limited by JKA's usage")
	}
}

func TestPerKey_DisabledAllowsEverything(t *testing.T) {
	l := New(0, 0, time.Now)
	for range 10000 {
		if !l.Allow("JKA") {
			t.Fatal("disabled limiter refused a request")
		}
	}
}

func TestPerKey_ConcurrentUse(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	l := New(1, 50, c.now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for range 100 {
		wg.Go(func() {
			if l.Allow("JKA") {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if allowed != 50 {
		t.Fatalf("%d concurrent requests allowed, want exactly the burst of 50", allowed)
	}
}
