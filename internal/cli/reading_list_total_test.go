// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// readingQueueServer serves a queue of size papers, at most 100 per request,
// with the given Total-Results header ("" = none).
func readingQueueServer(t *testing.T, size int, totalHeader string) *rootFlags {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/items" || r.URL.Query().Get("tag") != "to-read" {
			t.Errorf("unexpected request %s", r.URL)
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		var rows []string
		for i := start; i < min(size, start+min(limit, 100)); i++ {
			rows = append(rows, fmt.Sprintf(`{"key":"Q%07d","version":1,"data":{"key":"Q%07d","itemType":"book","title":"Paper %d","dateAdded":"2026-01-01T00:%02d:%02dZ"}}`, i, i, i, i/60, i%60))
		}
		if totalHeader != "" {
			w.Header().Set("Total-Results", totalHeader)
		}
		fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	return &rootFlags{asJSON: true, dataSource: "live", timeout: 5 * time.Second, configPath: testConfigFile(t, srv.URL)}
}

type readingQueueEnvelope struct {
	Count   int               `json:"count"`
	Total   *int              `json:"total"`
	Oldest  string            `json:"oldest"`
	Results []readingListItem `json:"results"`
}

func runReadingQueue(t *testing.T, flags *rootFlags, args ...string) readingQueueEnvelope {
	t.Helper()
	out := runReadCmd(t, newReadingListCmd(flags), args)
	var env readingQueueEnvelope
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return env
}

func assertQueueSize(t *testing.T, env readingQueueEnvelope, count, total int) {
	t.Helper()
	if env.Count != count || len(env.Results) != count {
		t.Errorf("count = %d with %d rows, want %d", env.Count, len(env.Results), count)
	}
	if env.Total == nil || *env.Total != total {
		t.Errorf("total = %v, want %d", env.Total, total)
	}
}

func TestReadingListReportsTheLiveQueueSize(t *testing.T) {
	isolateDemoEnv(t, "0")
	flags := readingQueueServer(t, 200, "200")
	// Twice: a repeated read must not lose the size to the response cache.
	for range 2 {
		assertQueueSize(t, runReadingQueue(t, flags), 20, 200)
	}
	assertQueueSize(t, runReadingQueue(t, flags, "--limit", "0"), 200, 200)
	assertQueueSize(t, runReadingQueue(t, flags, "--limit", "150"), 150, 200)
	assertQueueSize(t, runReadingQueue(t, flags, "--limit", "300"), 200, 200)
}

// Fewer rows than asked for are the whole queue, header or not.
func TestReadingListCountsACompleteQueueWithoutTheHeader(t *testing.T) {
	isolateDemoEnv(t, "0")
	assertQueueSize(t, runReadingQueue(t, readingQueueServer(t, 7, "")), 7, 7)
}

func TestReadingListOmitsAnUnusableLiveQueueSize(t *testing.T) {
	for name, header := range map[string]string{"absent": "", "malformed": "many", "below the rows received": "3"} {
		t.Run(name, func(t *testing.T) {
			isolateDemoEnv(t, "0")
			env := runReadingQueue(t, readingQueueServer(t, 50, header))
			if env.Count != 20 || env.Total != nil {
				t.Errorf("count = %d, total = %v, want 20 and no total", env.Count, env.Total)
			}
		})
	}
}

// The mirror counts the whole queue and still returns only the oldest rows,
// both when asked for and as the fallback of an unreachable API.
func TestReadingListReportsTheMirrorQueueSize(t *testing.T) {
	for _, source := range []string{"local", "auto"} {
		t.Run(source, func(t *testing.T) {
			isolateDemoEnv(t, "0") // demo mode has no live source to fall back from
			if _, err := seedDemoStore(context.Background(), helpersTestDefaultDBPath(t, "zotio")); err != nil {
				t.Fatal(err)
			}
			all := runReadingQueue(t, &rootFlags{asJSON: true, dataSource: "local"})
			assertQueueSize(t, all, 5, 5)

			env := runReadingQueue(t, &rootFlags{asJSON: true, dataSource: source, timeout: 5 * time.Second}, "--limit", "2")
			assertQueueSize(t, env, 2, 5)
			for i, item := range env.Results {
				if item.Key != all.Results[i].Key {
					t.Errorf("row %d = %s, want %s", i, item.Key, all.Results[i].Key)
				}
			}
			if env.Oldest != all.Oldest {
				t.Errorf("oldest = %q, want %q", env.Oldest, all.Oldest)
			}
			assertQueueSize(t, runReadingQueue(t, &rootFlags{asJSON: true, dataSource: source, timeout: 5 * time.Second}, "--tag", "no-such-tag"), 0, 0)
		})
	}
}

func TestPrintReadingListHeaderStatesTheQueueSize(t *testing.T) {
	size := func(n int) *int { return &n }
	for _, tc := range []struct {
		count int
		total *int
		want  string
	}{
		{20, size(200), "Reading queue: 20 of 200 items (oldest: n/a)\n"},
		{5, size(5), "Reading queue: 5 items (oldest: n/a)\n"},
		{0, size(0), "Reading queue: 0 items (oldest: n/a)\n"},
		{20, nil, "Reading queue: 20 items shown, total unknown (oldest: n/a)\n"},
	} {
		cmd := newReadingListCmd(&rootFlags{})
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := printReadingList(cmd, readingListResult{Count: tc.count, Total: tc.total}); err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.want {
			t.Errorf("header = %q, want %q", out.String(), tc.want)
		}
	}
}
