// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/client"
)

func withLivePageWorkers(t *testing.T, n int) {
	t.Helper()
	old := livePageWorkers
	livePageWorkers = n
	t.Cleanup(func() { livePageWorkers = old })
}

func readaheadKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = snapshotTestKey(i + 1)
	}
	return keys
}

func readaheadRows(keys []string, start, limit int) string {
	start = min(start, len(keys))
	end := min(start+limit, len(keys))
	return totalsItems(keys[start:end]...)
}

// arrivals records the requests a fake plane receives and lets a handler
// wait for another request to arrive first.
type arrivals struct {
	mu      sync.Mutex
	starts  []int
	times   []time.Time
	seen    map[int]int
	signals map[int]chan struct{}
}

func newArrivals() *arrivals {
	return &arrivals{seen: make(map[int]int), signals: make(map[int]chan struct{})}
}

func (a *arrivals) signal(start int) chan struct{} {
	ch := a.signals[start]
	if ch == nil {
		ch = make(chan struct{})
		a.signals[start] = ch
	}
	return ch
}

// record logs one request and returns how many requests for start arrived,
// this one included.
func (a *arrivals) record(start int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starts = append(a.starts, start)
	a.times = append(a.times, time.Now())
	a.seen[start]++
	if a.seen[start] == 1 {
		close(a.signal(start))
	}
	return a.seen[start]
}

func (a *arrivals) count(start int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seen[start]
}

// await blocks until a request for start arrived. A sequential walk never
// sends it while an earlier page is unanswered, so the wait times out.
func (a *arrivals) await(t *testing.T, start int, why string) {
	t.Helper()
	a.mu.Lock()
	ch := a.signal(start)
	a.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Errorf("no request for start=%d arrived: %s", start, why)
	}
}

func queryStart(r *http.Request) int {
	start, _ := strconv.Atoi(r.URL.Query().Get("start"))
	return start
}

// A read-ahead walk returns exactly what the sequential walk returns, in
// offset order, even when a later page is answered before an earlier one.
func TestLiveListReadaheadReturnsSequentialResultInOffsetOrder(t *testing.T) {
	keys := readaheadKeys(950)
	run := func(workers int) (json.RawMessage, *arrivals) {
		withLivePageWorkers(t, workers)
		log := newArrivals()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := queryStart(r)
			log.record(start)
			if workers > 1 && start == 100 {
				// Page 100 is answered only after page 200 was requested.
				log.await(t, 200, "pages were not read ahead")
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
			w.Header().Set("Last-Modified-Version", "77")
			_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
		}))
		defer srv.Close()
		got, err := walkLiveListPages(context.Background(), syncTestClient(srv.URL), "/items", map[string]string{"limit": "0"}, 0, 0, nil)
		if err != nil {
			t.Fatalf("walk with %d worker(s): %v", workers, err)
		}
		return got, log
	}
	sequential, _ := run(1)
	ahead, log := run(4)
	if !bytes.Equal(sequential, ahead) {
		t.Fatalf("read-ahead walk differs from the sequential walk:\n%s\nwant\n%s", ahead, sequential)
	}
	for start := 0; start < len(keys); start += 100 {
		if n := log.count(start); n != 1 {
			t.Errorf("start=%d requested %d times, want once", start, n)
		}
	}
}

func TestPageReadaheadCancellationStopsTheNextRequest(t *testing.T) {
	withLivePageWorkers(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := newOffsetReadahead(ctx, "https://api.zotero.org/users/1", "/items", 0, func(_ context.Context, params map[string]string) livePage {
		if params["start"] != "0" {
			t.Errorf("requested offset %s after cancellation", params["start"])
		}
		return livePage{version: 7, total: "500"}
	})
	defer r.close()
	r.get(map[string]string{"start": "0", "limit": "100"})
	cancel()
	page := r.get(map[string]string{"start": "100", "limit": "100"})
	if !errors.Is(page.err, context.Canceled) {
		t.Fatalf("next page = %+v, want cancellation", page)
	}
}

// A read-ahead response from another library version is discarded. The walk
// receives that page from a fresh sequential request, and every later page
// is requested only when the walk asks for it.
func TestPageReadaheadDiscardsChangedVersionAndContinuesSequentially(t *testing.T) {
	withLivePageWorkers(t, 4)
	var (
		mu    sync.Mutex
		calls int
		seen  = map[string]int{}
	)
	fetch := func(_ context.Context, params map[string]string) livePage {
		mu.Lock()
		defer mu.Unlock()
		calls++
		start := params["start"]
		seen[start]++
		version := 10
		if start == "300" && seen[start] == 1 {
			version = 11
		}
		return livePage{body: json.RawMessage(strconv.Itoa(calls)), version: version, total: "1000"}
	}
	r := newOffsetReadahead(context.Background(), "https://api.zotero.org/users/1", "/items", 0, fetch)
	defer r.close()
	call := func(start int) int {
		page := r.get(map[string]string{"start": strconv.Itoa(start), "limit": "100"})
		if page.err != nil || page.version != 10 {
			t.Fatalf("start=%d: version %d error %v, want version 10", start, page.version, page.err)
		}
		n, _ := strconv.Atoi(string(page.body))
		return n
	}
	for start := 0; start < 300; start += 100 {
		call(start)
	}
	fallback := call(300)
	mu.Lock()
	if seen["300"] != 2 {
		t.Errorf("start=300 requested %d times, want the read-ahead copy and one sequential request", seen["300"])
	}
	mu.Unlock()
	for start := 400; start < 1000; start += 100 {
		if n := call(start); n <= fallback {
			t.Fatalf("start=%d came from request %d, sent before the fallback request %d", start, n, fallback)
		}
	}
}

// Nothing is read ahead before the walk accepts its first page by asking for
// the second. The desktop local API has no library version and tag listings
// keep the ADR 0010 walk, so neither ever sends a request the walk did not
// ask for.
func TestPageReadaheadStartsOnlyAfterTheFirstPageOnTheWebPlane(t *testing.T) {
	withLivePageWorkers(t, 4)
	const web = "https://api.zotero.org/users/1"
	for _, tc := range []struct {
		name, plane, path string
		pages, want       int // pages the walk asks for; requests sent
	}{
		{"web, first page only", web, "/items", 1, 1},
		// The second page, three ahead, and one more as the second is taken.
		{"web, second page", web, "/items", 2, 6},
		{"desktop", "http://localhost:23119/api/users/0", "/items", 2, 2},
		{"web tags", web, "/tags", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			calls := 0
			r := newOffsetReadahead(context.Background(), tc.plane, tc.path, 0, func(context.Context, map[string]string) livePage {
				mu.Lock()
				defer mu.Unlock()
				calls++
				return livePage{body: json.RawMessage(`[]`), version: 7, total: "5000"}
			})
			for i := range tc.pages {
				r.get(map[string]string{"start": strconv.Itoa(i * 100), "limit": "100"})
			}
			r.close()
			if calls != tc.want {
				t.Fatalf("requests = %d after %d page(s), want %d", calls, tc.pages, tc.want)
			}
		})
	}
}

// Each predicted request is built only when a slot opens, so a huge
// Total-Results costs nothing, and offsets near the largest int do not wrap.
func TestPageReadaheadPlansLazilyWithoutOverflow(t *testing.T) {
	withLivePageWorkers(t, 4)
	for _, tc := range []struct {
		name  string
		first int
		want  []int
	}{
		{"huge total", 0, []int{0, 100, 200, 300, 400, 500}},
		{"offset near the largest int", math.MaxInt - 150, []int{math.MaxInt - 150, math.MaxInt - 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var starts []int
			r := newOffsetReadahead(context.Background(), "https://api.zotero.org/users/1", "/items", 0, func(_ context.Context, params map[string]string) livePage {
				start, _ := strconv.Atoi(params["start"])
				mu.Lock()
				defer mu.Unlock()
				starts = append(starts, start)
				return livePage{body: json.RawMessage(`[]`), version: 7, total: strconv.Itoa(math.MaxInt)}
			})
			r.get(map[string]string{"start": strconv.Itoa(tc.first), "limit": "100"})
			r.get(map[string]string{"start": strconv.Itoa(tc.first + 100), "limit": "100"})
			r.close()
			slices.Sort(starts)
			if !slices.Equal(starts, tc.want) {
				t.Fatalf("requested starts %v, want %v", starts, tc.want)
			}
		})
	}
}

// A version change found by read-ahead ends the export exactly as a
// sequential walk does: the pages before it are delivered in order and the
// walk reports that the library changed.
func TestExportWalkVersionChangeKeepsChangedDuringExportOutcome(t *testing.T) {
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(650)
	log := newArrivals()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := queryStart(r)
		log.record(start)
		version := "10"
		if start >= 300 {
			version = "11"
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		w.Header().Set("Last-Modified-Version", version)
		_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
	}))
	defer srv.Close()
	var cp exportCheckpoint
	var visited []int
	err := walkExportPages(context.Background(), syncTestClient(srv.URL), &rootFlags{}, "/items", nil, 100, 0, &cp, nil, func(page []json.RawMessage, cursor *exportCheckpoint) error {
		visited = append(visited, cursor.NextStart-len(page))
		return nil
	})
	if ExitCode(err) != 9 || !strings.Contains(fmt.Sprint(err), "the library changed during the export") {
		t.Fatalf("err = %v (exit %d), want the changed-during-export precondition", err, ExitCode(err))
	}
	if !slices.Equal(visited, []int{0, 100, 200}) {
		t.Fatalf("visited pages %v, want [0 100 200]", visited)
	}
	if n := log.count(300); n != 2 {
		t.Fatalf("start=300 requested %d times, want the discarded read-ahead copy and one sequential request", n)
	}
}

// A full item pass with read-ahead stores what the sequential pass stores,
// both when the library holds still and when it changes during the walk.
func TestFullSyncReadaheadMatchesSequentialPass(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	keys := readaheadKeys(350)
	type outcome struct {
		ids     map[string]bool
		version int
		count   int
		err     error
	}
	for _, tc := range []struct {
		name    string
		version func(start int) string
	}{
		{"stable library", func(int) string { return "20" }},
		{"changed during walk", func(start int) string {
			if start >= 200 {
				return "21"
			}
			return "20"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(workers int) (outcome, *arrivals) {
				withLivePageWorkers(t, workers)
				log := newArrivals()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("format") == "keys" {
						w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
						_, _ = w.Write([]byte(strings.Join(keys, "\n")))
						return
					}
					start := queryStart(r)
					attempt := log.record(start)
					if workers > 1 && start == 100 && attempt == 1 && tc.name == "stable library" {
						log.await(t, 200, "item pages were not read ahead")
					}
					w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
					w.Header().Set("Last-Modified-Version", tc.version(start))
					_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
				}))
				defer srv.Close()
				db := syncTestOpenStore(t)
				defer db.Close()
				res := syncResource(context.Background(), syncTestClient(srv.URL), db, "items", 0, true, 0, false)
				ids, err := db.ResourceIDs("items")
				if err != nil {
					t.Fatalf("ResourceIDs: %v", err)
				}
				version, _, _ := db.StoredLibraryVersionContext(context.Background(), "items")
				return outcome{ids: ids, version: version, count: res.Count, err: res.Err}, log
			}
			sequential, _ := run(1)
			ahead, log := run(4)
			if sequential.err != nil || ahead.err != nil {
				t.Fatalf("sync errors: sequential %v, read-ahead %v", sequential.err, ahead.err)
			}
			if !maps.Equal(sequential.ids, ahead.ids) || len(ahead.ids) != len(keys) ||
				sequential.version != ahead.version || sequential.count != ahead.count {
				t.Fatalf("read-ahead pass (%d rows, version %d, count %d) differs from sequential (%d rows, version %d, count %d)",
					len(ahead.ids), ahead.version, ahead.count, len(sequential.ids), sequential.version, sequential.count)
			}
			if tc.name == "changed during walk" && log.count(200) != 2 {
				t.Fatalf("start=200 requested %d times, want the discarded read-ahead copy and one sequential request", log.count(200))
			}
		})
	}
}

// --max-pages ends a sync walk early, so read-ahead requests nothing past it.
func TestSyncReadaheadStopsAtMaxPages(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(950)
	log := newArrivals()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := queryStart(r)
		log.record(start)
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		w.Header().Set("Last-Modified-Version", "20")
		_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
	}))
	defer srv.Close()
	db := syncTestOpenStore(t)
	defer db.Close()
	res := syncResource(context.Background(), syncTestClient(srv.URL), db, "items", 0, true, 2, false)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "--max-pages") {
		t.Fatalf("err = %v, want the --max-pages incomplete pass", res.Err)
	}
	if log.count(0) != 1 || log.count(100) != 1 {
		t.Fatalf("pages 0 and 100 requested %d and %d times, want once each", log.count(0), log.count(100))
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	if len(log.starts) != 2 {
		t.Fatalf("requests %v, want only the two pages --max-pages allows", log.starts)
	}
}

// A 429 on one read-ahead request pauses every worker: no request leaves the
// client inside the Retry-After window.
func TestReadaheadRateLimitPausesEveryWorker(t *testing.T) {
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(950)
	log := newArrivals()
	limited := make(chan struct{})
	var limitedAt time.Time
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := queryStart(r)
		attempt := log.record(start)
		switch {
		case start == 300 && attempt == 1:
			// Answer the 429 only once every other first request is in.
			for _, other := range []int{100, 200, 400} {
				log.await(t, other, "pages were not read ahead")
			}
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		case attempt == 1 && (start == 100 || start == 200 || start == 400):
			select {
			case <-limited:
			case <-time.After(5 * time.Second):
				t.Errorf("start=%d: the 429 was never observed", start)
			}
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		w.Header().Set("Last-Modified-Version", "77")
		_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
	}))
	defer srv.Close()
	c := syncTestClient(srv.URL)
	c.Quiet = true
	c.OnRateLimitRetry = func() {
		once.Do(func() {
			limitedAt = time.Now()
			close(limited)
		})
	}
	if _, err := walkLiveListPages(context.Background(), c, "/items", map[string]string{"limit": "0"}, 0, 0, nil); err != nil {
		t.Fatalf("walk: %v", err)
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	after := 0
	for i, at := range log.times {
		if !at.After(limitedAt) {
			continue
		}
		after++
		if gap := at.Sub(limitedAt); gap < 950*time.Millisecond {
			t.Errorf("start=%d sent %v after the 429, inside its 1s Retry-After", log.starts[i], gap)
		}
	}
	// The retry of 300 and the pages after 400 all follow the 429.
	if after < 6 {
		t.Fatalf("only %d requests followed the 429, want the retry and the remaining pages", after)
	}
}

// The import snapshot target read sends its keyed chunks ahead, and a chunk
// from another library version takes today's changed-during-read path.
func TestSnapshotTargetChunksReadAheadUnderOneVersion(t *testing.T) {
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(150)
	slices.Sort(keys)
	chunkOf := func(r *http.Request) int {
		first := strings.Split(r.URL.Query().Get("itemKey"), ",")[0]
		return slices.Index(keys, first) / zoteroBatchWriteMax
	}
	for _, tc := range []struct {
		name    string
		changed int // chunk whose read-ahead copy reports another version; -1 for none
	}{{"stable target", -1}, {"changed target", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			log := newArrivals()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				chunk := chunkOf(r)
				log.record(chunk)
				if tc.changed < 0 && chunk == 1 {
					log.await(t, 2, "itemKey chunks were not read ahead")
				}
				version := "100"
				if chunk == tc.changed {
					version = "101"
				}
				wanted := strings.Split(r.URL.Query().Get("itemKey"), ",")
				rows := make([]map[string]any, len(wanted))
				for i, key := range wanted {
					rows[i] = snapshotTestWire(snapshotTestLibrary, snapshotTestData(key, "book", key))
				}
				w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
				w.Header().Set("Last-Modified-Version", version)
				_ = json.NewEncoder(w).Encode(rows)
			}))
			defer srv.Close()
			state, err := readSnapshotTargetOnce(syncTestClient(srv.URL+"/"+snapshotTestLibrary), &rootFlags{}, snapshotTestLibrary, keys, false, false)
			if tc.changed < 0 {
				if err != nil || len(state.items) != len(keys) {
					t.Fatalf("read %d of %d items: %v", len(state.items), len(keys), err)
				}
				for chunk := range 3 {
					if n := log.count(chunk); n != 1 {
						t.Errorf("chunk %d requested %d times, want once", chunk, n)
					}
				}
				return
			}
			if !errors.Is(err, errSnapshotTargetGeneration) {
				t.Fatalf("err = %v, want the target generation error", err)
			}
			if n := log.count(tc.changed); n != 2 {
				t.Fatalf("chunk %d requested %d times, want the discarded read-ahead copy and one sequential request", tc.changed, n)
			}
		})
	}
}

// Canceling a walk while pages are read ahead returns the cancellation and
// leaves no read-ahead goroutine behind.
func TestLiveListReadaheadCancellationLeavesNoGoroutine(t *testing.T) {
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(950)
	log := newArrivals()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := queryStart(r)
		log.record(start)
		if start > 0 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		w.Header().Set("Last-Modified-Version", "77")
		_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	canceled := make(chan time.Time, 1)
	go func() {
		for _, start := range []int{100, 200, 300, 400} {
			log.await(t, start, "pages were not read ahead")
		}
		canceled <- time.Now()
		cancel()
	}()
	_, err := walkLiveListPages(ctx, syncTestClient(srv.URL), "/items", map[string]string{"limit": "0"}, 0, 0, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	// The walk waits for its read-ahead requests, so they must end with it.
	if took := time.Since(<-canceled); took > 2*time.Second {
		t.Fatalf("the walk returned %v after the cancellation; read-ahead requests outlived it", took)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "(*pageReadahead).launch") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a read-ahead goroutine outlived the canceled walk:\n%s", stacks)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A --limit that ends inside a page makes the last read-ahead request ask
// only for the rows left, exactly as the sequential walk does.
func TestReadaheadShortFinalLimitPage(t *testing.T) {
	withLivePageWorkers(t, 4)
	keys := readaheadKeys(950)
	type request struct{ start, limit int }
	for _, walk := range []struct {
		name string
		run  func(c *client.Client) (int, error)
	}{
		{"list", func(c *client.Client) (int, error) {
			data, err := walkLiveListPages(context.Background(), c, "/items", map[string]string{"limit": "250"}, 0, 250, nil)
			var rows []json.RawMessage
			if err == nil {
				err = json.Unmarshal(data, &rows)
			}
			return len(rows), err
		}},
		{"export", func(c *client.Client) (int, error) {
			var cp exportCheckpoint
			rows := 0
			err := walkExportPages(context.Background(), c, &rootFlags{}, "/items", nil, 100, 250, &cp, nil, func(page []json.RawMessage, _ *exportCheckpoint) error {
				rows += len(page)
				return nil
			})
			return rows, err
		}},
	} {
		t.Run(walk.name, func(t *testing.T) {
			var mu sync.Mutex
			var requests []request
			log := newArrivals()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start := queryStart(r)
				limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
				mu.Lock()
				requests = append(requests, request{start, limit})
				mu.Unlock()
				log.record(start)
				if start == 100 {
					// The short last page is sent ahead, not after this one.
					log.await(t, 200, "the short last page was not read ahead")
				}
				w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
				w.Header().Set("Last-Modified-Version", "77")
				_, _ = w.Write([]byte(readaheadRows(keys, start, limit)))
			}))
			defer srv.Close()
			rows, err := walk.run(syncTestClient(srv.URL))
			if err != nil || rows != 250 {
				t.Fatalf("walk read %d rows (err %v), want 250", rows, err)
			}
			mu.Lock()
			defer mu.Unlock()
			slices.SortFunc(requests, func(a, b request) int { return a.start - b.start })
			if want := []request{{0, 100}, {100, 100}, {200, 50}}; !slices.Equal(requests, want) {
				t.Fatalf("requests %v, want %v", requests, want)
			}
		})
	}
}

// An incremental Web pass whose changed objects span several pages reads
// them ahead, under the session's cap, and still reaches the ADR 0013
// deletion transaction that commits its checkpoint.
func TestIncrementalSyncReadaheadReachesDeletionTransaction(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	withLivePageWorkers(t, 4)
	fake := newDeletedFeedFake("/users/0")
	seedDeletedFeedFake(fake)
	log := newArrivals()
	var mu sync.Mutex
	inFlight, peak := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		if r.URL.Path == "/users/0/items" && r.URL.Query().Get("since") != "" {
			start := queryStart(r)
			if log.record(start) == 1 && start == 100 {
				log.await(t, 200, "changed items were not read ahead")
			}
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()
	base := srv.URL + "/users/0"
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	baselineDeletedFeedMirror(t, fake, base, dbPath)

	deleteUpstream(fake)
	added := readaheadKeys(250)
	objs := []deletedFeedObject{deletedFeedItem(deletedFeedKeepKey, 8, `"itemType":"book","title":"Kept item"`)}
	for _, key := range added {
		objs = append(objs, deletedFeedItem(key, 11, `"itemType":"book","title":"Added"`))
	}
	fake.set("items", objs...)
	events, err := runDeletedFeedSync(t, base, dbPath, "--resources", deletedFeedResources)
	if err != nil {
		t.Fatalf("incremental sync: %v (events %v)", err, events)
	}
	fake.mu.Lock()
	since := slices.Clone(fake.deletedSince)
	fake.mu.Unlock()
	if len(since) != 1 || since[0] != "10" {
		t.Fatalf("/deleted requests = %v, want exactly one with since=10", since)
	}
	db := openDeletedFeedMirror(t, dbPath)
	ids, err := db.ResourceIDs("items")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range added {
		if !ids[key] {
			t.Fatalf("changed item %s missing from the mirror", key)
		}
	}
	if ids[deletedFeedItemKey] || ids[deletedFeedChildKey] || !ids[deletedFeedKeepKey] {
		t.Fatalf("deletion transaction did not apply: %v", ids)
	}
	if v := deletedFeedVersion(t, db, "items"); v != 11 {
		t.Fatalf("items checkpoint = %d, want 11", v)
	}
	if log.count(100) != 1 || log.count(200) != 1 {
		t.Fatalf("changed pages requested %d and %d times, want once each", log.count(100), log.count(200))
	}
	mu.Lock()
	defer mu.Unlock()
	if peak > 4 {
		t.Fatalf("%d requests in flight at once, want at most 4", peak)
	}
}

// A --max-pages cap whose end offset lies beyond the int range is no cap: it
// must not wrap into a small end that turns read-ahead off.
func TestSyncReadaheadPageCapBeyondIntRange(t *testing.T) {
	syncTestWithHumanFriendly(t, false)
	withLivePageWorkers(t, 4)
	for _, tc := range []struct {
		cursor       string
		pages, limit int
		want         int
	}{
		{"", 2, 100, 200},
		{"300", 2, 100, 500},
		{"", math.MaxInt, 100, 0},
		{"100", math.MaxInt / 100, 100, 0},
		{"not an offset", 2, 100, 0},
	} {
		if got := pageCapEnd(tc.cursor, tc.pages, tc.limit); got != tc.want {
			t.Errorf("pageCapEnd(%q, %d, %d) = %d, want %d", tc.cursor, tc.pages, tc.limit, got, tc.want)
		}
	}
	keys := readaheadKeys(350)
	log := newArrivals()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := queryStart(r)
		if log.record(start) == 1 && start == 100 {
			log.await(t, 200, "a huge --max-pages turned read-ahead off")
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		w.Header().Set("Last-Modified-Version", "20")
		_, _ = w.Write([]byte(readaheadRows(keys, start, 100)))
	}))
	defer srv.Close()
	db := syncTestOpenStore(t)
	defer db.Close()
	// 184467440737095517 pages of 100 rows wrap to an end offset of 84.
	res := syncResource(context.Background(), syncTestClient(srv.URL), db, "items", 0, true, 184467440737095517, false)
	if res.Err != nil || res.Count != len(keys) {
		t.Fatalf("sync: count %d err %v, want all %d rows", res.Count, res.Err, len(keys))
	}
}
