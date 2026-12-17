package tools

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTTLCache(t *testing.T) {
	var c ttlCache[string]

	if _, ok := c.get("a"); ok {
		t.Fatalf("unexpected hit in an empty cache")
	}

	c.set("a", "1", 0)
	if _, ok := c.get("a"); ok {
		t.Fatalf("zero ttl must not store the entry")
	}

	c.set("a", "1", time.Minute)
	if v, ok := c.get("a"); !ok || v != "1" {
		t.Fatalf("unexpected result for a fresh entry: %q, %v", v, ok)
	}

	// Expire the entry: it must not be returned, and the next set must remove it.
	c.mu.Lock()
	e := c.items["a"]
	e.expiresAt = time.Now().Add(-time.Second)
	c.items["a"] = e
	c.mu.Unlock()

	if _, ok := c.get("a"); ok {
		t.Fatalf("expired entry must not be returned")
	}
	c.set("b", "2", time.Minute)
	if _, ok := c.items["a"]; ok {
		t.Fatalf("expired entry must be removed on set")
	}
	if v, ok := c.get("b"); !ok || v != "2" {
		t.Fatalf("unexpected result for a fresh entry: %q, %v", v, ok)
	}
}

func TestTTLCacheLoad(t *testing.T) {
	var c ttlCache[string]
	ctx := context.Background()

	// Errors are not cached.
	if _, err := c.load(ctx, "a", time.Minute, func(context.Context) (string, error) { return "", errors.New("boom") }); err == nil {
		t.Fatalf("expected an error")
	}
	if _, ok := c.get("a"); ok {
		t.Fatalf("failed fetch must not be cached")
	}

	// Concurrent misses share a single fetch call.
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	fetch := func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return "1", nil
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := c.load(ctx, "a", time.Minute, fetch)
			if err != nil || v != "1" {
				t.Errorf("unexpected result: %q, %v", v, err)
			}
		}()
	}
	<-started
	// Give the other goroutines time to join the fetch in flight.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected a single fetch call, got %d", n)
	}

	// A hit doesn't call fetch.
	v, err := c.load(ctx, "a", time.Minute, func(context.Context) (string, error) { return "2", nil })
	if err != nil || v != "1" {
		t.Fatalf("unexpected result for a cached entry: %q, %v", v, err)
	}

	// An entry is deleted only if its value matches, and is fetched again after that.
	c.deleteIf("a", func(v string) bool { return v == "other" })
	if _, ok := c.get("a"); !ok {
		t.Fatalf("entry with another value must be kept")
	}
	c.deleteIf("a", func(v string) bool { return v == "1" })
	v, err = c.load(ctx, "a", time.Minute, func(context.Context) (string, error) { return "2", nil })
	if err != nil || v != "2" {
		t.Fatalf("unexpected result after delete: %q, %v", v, err)
	}

	// A caller that goes away mid-fetch gets its own error and doesn't fail the fetch for the others.
	started = make(chan struct{})
	release = make(chan struct{})
	slowFetch := func(fetchCtx context.Context) (string, error) {
		close(started)
		<-release
		return "3", fetchCtx.Err()
	}
	firstCtx, cancelFirst := context.WithCancel(ctx)
	firstErr := make(chan error, 1)
	go func() {
		_, err := c.load(firstCtx, "b", time.Minute, slowFetch)
		firstErr <- err
	}()
	<-started
	secondRes := make(chan string, 1)
	go func() {
		v, err := c.load(ctx, "b", time.Minute, slowFetch)
		if err != nil {
			t.Errorf("unexpected error for the caller that stays: %v", err)
		}
		secondRes <- v
	}()
	// Give the second caller time to join the fetch in flight.
	time.Sleep(50 * time.Millisecond)
	cancelFirst()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled for the canceled caller, got: %v", err)
	}
	close(release)
	if v := <-secondRes; v != "3" {
		t.Fatalf("unexpected result for the caller that stays: %q", v)
	}
}
