package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// runUsageStoreConformance is the UsageStore contract both stores satisfy.
// Run IDs are unique per subtest, so a shared database needs no reset.
func runUsageStoreConformance(t *testing.T, s UsageStore) {
	t.Helper()
	ctx := context.Background()

	t.Run("starts at zero, accumulates, and keeps runs apart", func(t *testing.T) {
		a, b := newUID(), newUID()
		if u, err := s.GetUsage(ctx, a); err != nil || u != (Usage{}) {
			t.Fatalf("before any call: %+v, %v", u, err)
		}
		one := Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15, Calls: 1}
		if u, err := s.AddUsage(ctx, a, "acme", "r1", one); err != nil || u != one {
			t.Fatalf("first add: %+v, %v", u, err)
		}
		got, err := s.AddUsage(ctx, a, "acme", "r1", Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3, Calls: 1})
		want := Usage{InputTokens: 11, OutputTokens: 7, TotalTokens: 18, Calls: 2}
		if err != nil || got != want {
			t.Fatalf("second add: %+v, %v", got, err)
		}
		if u, err := s.GetUsage(ctx, a); err != nil || u != want {
			t.Fatalf("get: %+v, %v", u, err)
		}
		// Same colony and Run name, another UID: a different Run.
		if u, err := s.GetUsage(ctx, b); err != nil || u != (Usage{}) {
			t.Fatalf("another run: %+v, %v", u, err)
		}
	})

	t.Run("concurrent additions are all counted", func(t *testing.T) {
		id := newUID()
		var wg sync.WaitGroup
		for range 40 {
			wg.Go(func() {
				if _, err := s.AddUsage(ctx, id, "acme", "r1", Usage{InputTokens: 2, OutputTokens: 1, TotalTokens: 3, Calls: 1}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		want := Usage{InputTokens: 80, OutputTokens: 40, TotalTokens: 120, Calls: 40}
		if u, err := s.GetUsage(ctx, id); err != nil || u != want {
			t.Fatalf("total: %+v, %v", u, err)
		}
	})

	t.Run("usage never goes down", func(t *testing.T) {
		id := newUID()
		for _, d := range []Usage{{InputTokens: -1}, {OutputTokens: -1}, {TotalTokens: -1}, {Calls: -1}} {
			if _, err := s.AddUsage(ctx, id, "acme", "r1", d); !errors.Is(err, ErrInvalidUsage) {
				t.Errorf("%+v: err = %v, want ErrInvalidUsage", d, err)
			}
		}
		if _, err := s.AddUsage(ctx, "", "acme", "r1", Usage{}); !errors.Is(err, ErrInvalidUsage) {
			t.Errorf("no run: err = %v", err)
		}
		if u, err := s.GetUsage(ctx, id); err != nil || u != (Usage{}) {
			t.Fatalf("a refused add changed usage: %+v, %v", u, err)
		}
	})
}

func TestMemoryStore_UsageStoreConformance(t *testing.T) {
	runUsageStoreConformance(t, NewMemoryStore())
}
