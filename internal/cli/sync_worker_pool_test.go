// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// runSyncPool collects the results of the sync command's own pool by resource.
func runSyncPool(ctx context.Context, resources []string, last string, concurrency int, syncOne func(string) syncResult) map[string][]syncResult {
	got := map[string][]syncResult{}
	for res := range startSyncPool(ctx, resources, last, concurrency, syncOne) {
		got[res.Resource] = append(got[res.Resource], res)
	}
	return got
}

// TestSyncPoolReportsEveryResourceWhenCancelled pins the invariant a caller
// reads the result set against: every requested resource yields exactly one
// result. Before the fix, cancellation dropped the not-yet-enqueued resources
// and the ones a worker dequeued after ctx.Done, so a cancelled sync reported
// fewer resources than it was given and the missing ones were
// indistinguishable from resources nobody asked for.
func TestSyncPoolReportsEveryResourceWhenCancelled(t *testing.T) {
	resources := []string{"items", "collections", "searches", "items-trash", "groups"}
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		if before {
			cancel()
		}
		var events bytes.Buffer
		ctx = context.WithValue(ctx, syncEventWriterContextKey{}, &syncEventWriter{w: &events})
		// Otherwise cancel while the first resource is in flight.
		got := runSyncPool(ctx, resources, "tags", 1, func(resource string) syncResult {
			cancel()
			return syncResult{Resource: resource, Count: 1}
		})
		cancel()
		ran := 0
		for _, resource := range append([]string{"tags"}, resources...) {
			if len(got[resource]) != 1 {
				t.Errorf("cancelled before = %v: %s produced %d results, want exactly 1", before, resource, len(got[resource]))
				continue
			}
			if got[resource][0].Err == nil {
				ran++
			}
		}
		if want := map[bool]int{true: 0, false: 1}[before]; ran != want {
			t.Errorf("cancelled before = %v: %d resources ran, want %d", before, ran, want)
		}
		if n := strings.Count(events.String(), `"event":"sync_error"`); n != len(resources)+1-ran {
			t.Errorf("cancelled before = %v: %d sync_error events for %d failed resources", before, n, len(resources)+1-ran)
		}
	}
}

// TestSyncPoolReportsEveryResourceWhenComplete guards the other direction: an
// uncancelled run must not gain phantom cancellation results from the drain.
func TestSyncPoolReportsEveryResourceWhenComplete(t *testing.T) {
	resources := []string{"items", "collections", "tags"}
	var others atomic.Int64
	got := runSyncPool(context.Background(), resources[:2], "tags", 2, func(resource string) syncResult {
		if resource != "tags" {
			others.Add(1)
		} else if n := others.Load(); n != 2 {
			t.Errorf("the last resource started after %d of 2 others", n)
		}
		return syncResult{Resource: resource, Count: 7}
	})

	if len(got) != len(resources) {
		t.Fatalf("got results for %d resources, want %d: %v", len(got), len(resources), got)
	}
	for _, resource := range resources {
		if len(got[resource]) != 1 {
			t.Fatalf("%s produced %d results, want exactly 1", resource, len(got[resource]))
		}
		res := got[resource][0]
		if res.Err != nil {
			t.Errorf("%s: unexpected error %v", resource, res.Err)
		}
		if res.Count != 7 {
			t.Errorf("%s: count = %d, want 7", resource, res.Count)
		}
	}
}
