package popup

import (
	"sync"
	"testing"
	"time"
)

func TestQueueFIFO(t *testing.T) {
	var q Queue[int]
	for i := 1; i <= 5; i++ {
		q.Push(i)
	}
	if q.Len() != 5 {
		t.Fatalf("len=%d", q.Len())
	}
	for want := 1; want <= 5; want++ {
		got, ok := q.Pop()
		if !ok || got != want {
			t.Fatalf("pop=%d ok=%v want %d", got, ok, want)
		}
	}
	if _, ok := q.Pop(); ok {
		t.Fatal("empty pop ok")
	}
}

func TestQueueConcurrentPushPop(t *testing.T) {
	var q Queue[int]
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				q.Push(base + i)
			}
		}(g * 1000)
	}
	wg.Wait()
	if q.Len() != 800 {
		t.Fatalf("len=%d want 800", q.Len())
	}
	seen := map[int]bool{}
	for q.Len() > 0 {
		v, _ := q.Pop()
		if seen[v] {
			t.Fatalf("duplicate %d", v)
		}
		seen[v] = true
	}
}

func TestStalled(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Minute)
	if Stalled(false, old, old, now) {
		t.Fatal("idle must not stall")
	}
	if Stalled(true, now.Add(-time.Second), old, now) {
		t.Fatal("young prompt gets grace")
	}
	if !Stalled(true, old, old, now) {
		t.Fatal("active + silent loop must stall")
	}
	if Stalled(true, old, now.Add(-time.Second), now) {
		t.Fatal("recent heartbeat must not stall")
	}
}
