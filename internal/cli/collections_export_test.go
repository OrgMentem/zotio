// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"zotio/internal/store"
)

type exportResponse struct {
	data json.RawMessage
	err  error
}

// exportClientStub serves one recorded page per path: a request past the first
// page gets an empty page, the way the API answers a start beyond the end.
// Multi-page fixtures use exportPageStub instead.
type exportClientStub map[string]exportResponse

func (c exportClientStub) Get(path string, params map[string]string) (json.RawMessage, error) {
	response, ok := c[path]
	if !ok {
		return nil, errors.New("unexpected path: " + path)
	}
	if start := params["start"]; start != "" && start != "0" {
		return json.RawMessage(`[]`), nil
	}
	return response.data, response.err
}

func (c exportClientStub) GetWithResponseHeadersContext(_ context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error) {
	data, err := c.Get(path, params)
	return data, nil, err
}

func TestExportCollectionRejectsMalformedSubcollections(t *testing.T) {
	client := exportClientStub{
		"/collections/ROOT/items":       {data: json.RawMessage(`[]`)},
		"/collections/ROOT/collections": {data: json.RawMessage(`{`)},
	}
	var out bytes.Buffer
	err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 200)
	if err == nil || !strings.Contains(err.Error(), "decoding subcollections for ROOT") {
		t.Fatalf("exportCollection error = %v, want contextual decode failure", err)
	}
}

func TestExportCollectionRejectsIncompleteChildListing(t *testing.T) {
	for _, page := range []string{`[{"key":"SUB"},{}]`, `[{"key":"SUB"},{"key":"SUB"}]`} {
		c := exportClientStub{
			"/collections/ROOT/items":       {data: json.RawMessage(`[]`)},
			"/collections/ROOT/collections": {data: json.RawMessage(page)},
			"/collections/SUB/items":        {data: json.RawMessage(`[]`)},
			"/collections/SUB/collections":  {data: json.RawMessage(`[]`)},
		}
		var out bytes.Buffer
		err := exportCollection(t.Context(), c, &out, "ROOT", "csljson", false, 0)
		if err == nil || !strings.Contains(err.Error(), "subcollection") || out.Len() != 0 {
			t.Errorf("children %s: err=%v output=%q, want refusal without output", page, err, out.String())
		}
	}
}

func TestExportCollectionSkipsTrashedSubtree(t *testing.T) {
	c := exportClientStub{
		"/collections/ROOT/items":       {data: json.RawMessage(`[]`)},
		"/collections/ROOT/collections": {data: json.RawMessage(`[{"key":"BIN","data":{"deleted":true}},{"key":"LIVE"}]`)},
		"/collections/LIVE/items":       {data: json.RawMessage(`[{"key":"PAPER"}]`)},
		"/collections/LIVE/collections": {data: json.RawMessage(`[]`)},
	}
	var items []json.RawMessage
	if err := newCollectionWalk(t.Context(), c, false, 0).collectItems("ROOT", &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || exportItemKey(items[0]) != "PAPER" {
		t.Fatalf("got %s, want only the live branch", items)
	}
}

func TestCollectionsExportRejectsShortOrChangedChildListing(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	for _, version := range []string{"4", "5"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/collections/ROOT":
				_, _ = w.Write([]byte(`{"key":"ROOT"}`))
				return
			case "/collections/ROOT/items":
				w.Header().Set("Last-Modified-Version", "4")
			case "/collections/ROOT/collections":
				w.Header().Set("Last-Modified-Version", version)
				if version == "4" {
					w.Header().Set("Total-Results", "1")
				}
			default:
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		}))
		t.Setenv("ZOTERO_BASE_URL", srv.URL)
		out, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "live"}, "ROOT", "--format", "json")
		srv.Close()
		if err == nil || out != "" || !strings.Contains(err.Error(), "collections") {
			t.Fatalf("version %s: err=%v output=%q, want refusal without a partial export", version, err, out)
		}
	}
}

func TestCollectionsExportClassifiesItemPageRefusal(t *testing.T) {
	helpersTestIsolateConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/collections/ROOT" {
			_, _ = w.Write([]byte(`{"key":"ROOT"}`))
			return
		}
		http.Error(w, "permission denied", http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("ZOTERO_BASE_URL", srv.URL)
	for _, format := range []string{"json", "bibtex"} {
		out, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "live"}, "ROOT", "--format", format)
		if ExitCode(err) != 4 || out != "" {
			t.Fatalf("%s: err=%v output=%q, want auth exit 4 and no output", format, err, out)
		}
	}
}

func TestCollectionsExportNeedsSyncedChildrenUnlessFlat(t *testing.T) {
	seedCommandMirror(t, true, `{"key":"PAPER","data":{"itemType":"book","collections":["COL"]}}`)
	flags := &rootFlags{dataSource: "local"}
	if out, err := runCollectionsExportCmd(t, flags, "COL", "--format", "json"); ExitCode(err) != 9 || out != "" {
		t.Fatalf("unsynced children: err=%v output=%q, want refusal", err, out)
	}
	out, err := runCollectionsExportCmd(t, flags, "COL", "--format", "json", "--flat")
	if err != nil || !strings.Contains(out, "PAPER") {
		t.Fatalf("flat export: err=%v output=%q, want the direct member", err, out)
	}
}

func TestExportCollectionPropagatesRecursiveFailure(t *testing.T) {
	client := exportClientStub{
		"/collections/ROOT/items":       {data: json.RawMessage(`[]`)},
		"/collections/ROOT/collections": {data: json.RawMessage(`[{"key":"SUB"}]`)},
		"/collections/SUB/items":        {err: errors.New("network unavailable")},
	}
	var out bytes.Buffer
	err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 200)
	if err == nil || !strings.Contains(err.Error(), "exporting subcollection SUB") || !strings.Contains(err.Error(), "fetching items for collection SUB") {
		t.Fatalf("exportCollection error = %v, want recursive fetch context", err)
	}
}

func TestExportCollectionHealthyOutputUnchanged(t *testing.T) {
	client := exportClientStub{
		"/collections/ROOT/items":       {data: json.RawMessage(`[{"key":"ONE","data":{"itemType":"book"},"bibtex":"@article{one}"}]`)},
		"/collections/ROOT/collections": {data: json.RawMessage(`[]`)},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 200); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if got := out.String(); got != "@article{one}\n" {
		t.Fatalf("output = %q, want unchanged export", got)
	}
}

func TestExportCollectionCSLJSONCombinesRecursiveItems(t *testing.T) {
	client := exportClientStub{
		"/collections/ROOT/items":       {data: json.RawMessage(`[{"key":"R","data":{"itemType":"book"},"csljson":{"id":"root"}}]`)},
		"/collections/ROOT/collections": {data: json.RawMessage(`[{"key":"SUB"}]`)},
		"/collections/SUB/items":        {data: json.RawMessage(`[{"key":"S","data":{"itemType":"book"},"csljson":"[{\"id\":\"sub\"}]"}]`)},
		"/collections/SUB/collections":  {data: json.RawMessage(`[]`)},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "csljson", false, 200); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	var items []map[string]string
	if err := json.Unmarshal(out.Bytes(), &items); err != nil {
		t.Fatalf("output is not a single CSL-JSON array: %q (%v)", out.String(), err)
	}
	if len(items) != 2 || items[0]["id"] != "root" || items[1]["id"] != "sub" {
		t.Fatalf("items = %#v, want root and sub", items)
	}
}

// exportPageStub answers start/limit the way the API does, so a walk that
// stops after page one is visible as missing records rather than as a passing
// test against a stub that ignores pagination.
type exportPageStub struct {
	items           map[string][]string
	bibtex          map[string]string
	subcols         map[string][]string
	noTotal         bool
	ignoreStart     bool
	clampLateStarts bool
	starts          []string
	limits          []string
}

func (s *exportPageStub) resolve(path string, params map[string]string) (json.RawMessage, string, error) {
	parts := strings.SplitN(strings.TrimPrefix(path, "/collections/"), "/", 2)
	if len(parts) != 2 {
		return nil, "", errors.New("unexpected path: " + path)
	}
	key, kind := parts[0], parts[1]
	s.starts = append(s.starts, params["start"])
	s.limits = append(s.limits, params["limit"])

	limit, _ := strconv.Atoi(params["limit"])
	start, _ := strconv.Atoi(params["start"])
	if s.ignoreStart {
		start = 0
	} else if s.clampLateStarts && start >= 100 {
		start = 100
	}
	window := func(n int) (int, int) {
		if start >= n {
			return 0, 0
		}
		end := start + limit
		if limit <= 0 || end > n {
			end = n
		}
		return start, end
	}

	switch kind {
	case "items":
		records := s.items[key]
		total := strconv.Itoa(len(records))
		if s.noTotal {
			total = ""
		}
		lo, hi := window(len(records))
		include := strings.TrimPrefix(params["include"], "data,")
		page := make([]json.RawMessage, 0, hi-lo)
		for _, id := range records[lo:hi] {
			page = append(page, stubExportItem(id, include, s.bibtex[id]))
		}
		body, err := json.Marshal(page)
		return body, total, err
	case "collections":
		children := s.subcols[key]
		lo, hi := window(len(children))
		page := make([]map[string]string, 0, hi-lo)
		for _, child := range children[lo:hi] {
			page = append(page, map[string]string{"key": child})
		}
		body, err := json.Marshal(page)
		return body, strconv.Itoa(len(children)), err
	}
	return nil, "", errors.New("unexpected path: " + path)
}

func (s *exportPageStub) GetWithResponseHeadersContext(_ context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error) {
	data, total, err := s.resolve(path, params)
	return data, http.Header{"Total-Results": {total}}, err
}

// stubExportItem is one row of a format=json listing. An "attachment..." key
// is a child item, which carries no translator rendering.
func stubExportItem(key, include, citationKey string) json.RawMessage {
	row := map[string]any{"key": key, "version": 1, "data": map[string]any{"key": key, "itemType": "journalArticle"}}
	switch {
	case strings.HasPrefix(key, "attachment"):
		row["data"] = map[string]any{"key": key, "itemType": "attachment"}
	case include == "bibtex":
		row[include] = fmt.Sprintf("@article{%s}", key)
		if citationKey != "" {
			row[include] = fmt.Sprintf("@article{%s,\n  title = {%s},\n}", citationKey, citationKey)
		}
	case include == "ris":
		row[include] = fmt.Sprintf("ID  - %s\nER  - \n", key)
	case include == "csljson":
		row[include] = map[string]string{"id": key}
	}
	body, _ := json.Marshal(row)
	return body
}

func manyIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s%03d", prefix, i)
	}
	return ids
}

// A collection larger than one page used to export its first page and stop,
// with no error and no warning -- the export simply lost every item past the
// API's page cap.
func TestExportCollectionWalksEveryItemPage(t *testing.T) {
	ids := manyIDs("item", 250)
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": ids},
		subcols: map[string][]string{"ROOT": nil},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	for _, id := range ids {
		if !strings.Contains(out.String(), "@article{"+id+"}") {
			t.Fatalf("export dropped %s", id)
		}
	}
	if got := client.starts; !reflect.DeepEqual(got, []string{"0", "100", "200"}) {
		t.Fatalf("item page starts = %v, want one read per page: 0/100/200", got)
	}
}

// --page-size is a page size, not a cap on the export: the API clamps anything
// over 100, so asking for 200 must not become a 200-item ceiling.
func TestExportCollectionClampsPageSizeAndStillExportsEverything(t *testing.T) {
	ids := manyIDs("item", 250)
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": ids},
		subcols: map[string][]string{"ROOT": nil},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 200); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if !strings.Contains(out.String(), "@article{item249}") {
		t.Fatal("export stopped before the last item")
	}
	for _, limit := range client.limits {
		if limit != "100" {
			t.Fatalf("requested export limit = %s, want the API maximum of 100", limit)
		}
	}
}

// Total-Results drives the walk, but a server that omits it must still be
// paged to exhaustion rather than truncated at page one.
func TestExportCollectionWalksEveryPageWithoutTotalResults(t *testing.T) {
	ids := manyIDs("item", 250)
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": ids},
		subcols: map[string][]string{"ROOT": nil},
		noTotal: true,
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if !strings.Contains(out.String(), "@article{item249}") {
		t.Fatal("header-free walk stopped early")
	}
}

// A server that ignores start cannot be treated as a successful one-page
// export: the keys probe proves it returned the first item at a later offset.
func TestExportCollectionErrorsWhenTheServerIgnoresStart(t *testing.T) {
	client := &exportPageStub{
		items:       map[string][]string{"ROOT": manyIDs("item", 250)},
		subcols:     map[string][]string{"ROOT": nil},
		ignoreStart: true,
	}
	var out bytes.Buffer
	err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0)
	if err == nil || !strings.Contains(err.Error(), "ignored start") {
		t.Fatalf("exportCollection error = %v, want ignored-start failure", err)
	}
}

// A server can honor the first page boundary and clamp every later request.
// Every probed page key must be distinct; comparing only with offset zero
// would accept the repeated second page.
func TestExportCollectionErrorsWhenServerClampsAtLaterOffset(t *testing.T) {
	for _, noTotal := range []bool{false, true} {
		t.Run(fmt.Sprintf("no_total=%t", noTotal), func(t *testing.T) {
			client := &exportPageStub{
				items:           map[string][]string{"ROOT": manyIDs("item", 350)},
				subcols:         map[string][]string{"ROOT": nil},
				noTotal:         noTotal,
				clampLateStarts: true,
			}
			var out bytes.Buffer
			err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0)
			if err == nil || !strings.Contains(err.Error(), "ignored start") {
				t.Fatalf("exportCollection error = %v, want ignored-start failure", err)
			}
		})
	}
}

func TestCollectCollectionCSLJSONWalksEveryItemPage(t *testing.T) {
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": manyIDs("item", 250)},
		subcols: map[string][]string{"ROOT": nil},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "csljson", true, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	var items []map[string]string
	if err := json.Unmarshal(out.Bytes(), &items); err != nil {
		t.Fatalf("output is not a CSL-JSON array: %v", err)
	}
	if len(items) != 250 {
		t.Fatalf("exported %d items, want 250", len(items))
	}
}

// The subcollection read was unpaginated, so a broad collection lost whole
// subtrees: every child past the API's default page size was never visited.
func TestExportCollectionWalksEverySubcollectionPage(t *testing.T) {
	children := manyIDs("SUB", 150)
	items := map[string][]string{"ROOT": nil}
	subcols := map[string][]string{"ROOT": children}
	for _, child := range children {
		items[child] = []string{child + "-item"}
		subcols[child] = nil
	}
	client := &exportPageStub{items: items, subcols: subcols}

	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	for _, child := range children {
		if !strings.Contains(out.String(), "@article{"+child+"-item}") {
			t.Fatalf("export never visited subcollection %s", child)
		}
	}
}

// The CSL-JSON walk used to `break` on a repeated page, so a server that
// ignores `start` produced a complete-looking JSON array holding only the
// first page. The text walk already failed loudly here; this one committed
// silent truncation, and an atomic publisher would faithfully publish it.
func TestCollectCollectionCSLJSONErrorsWhenTheServerIgnoresStart(t *testing.T) {
	client := &exportPageStub{
		items:       map[string][]string{"ROOT": manyIDs("item", 250)},
		subcols:     map[string][]string{"ROOT": nil},
		ignoreStart: true,
	}
	var out bytes.Buffer
	err := exportCollection(context.Background(), client, &out, "ROOT", "csljson", true, 0)
	if err == nil || !strings.Contains(err.Error(), "ignored start") {
		t.Fatalf("exportCollection error = %v, want ignored-start failure", err)
	}
	// Nothing may reach the writer: a partial array is worse than no array,
	// because it parses.
	if out.Len() != 0 {
		t.Fatalf("truncated CSL-JSON was emitted despite the error: %q", out.String())
	}
}

// The subcollection walk used to `return keys, nil` on a repeated page, so a
// server that ignores `start` silently dropped every subtree past page one
// while reporting success.
func TestExportCollectionErrorsWhenSubcollectionPagingIgnoresStart(t *testing.T) {
	children := manyIDs("SUB", 150)
	items := map[string][]string{"ROOT": nil}
	subcols := map[string][]string{"ROOT": children}
	for _, child := range children {
		items[child] = []string{child + "-item"}
		subcols[child] = nil
	}
	client := &exportPageStub{items: items, subcols: subcols, ignoreStart: true}

	var out bytes.Buffer
	// flat=false, or exportCollection returns before it ever reads subcollections.
	err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 0)
	if err == nil || !strings.Contains(err.Error(), "ignored start") {
		t.Fatalf("exportCollection error = %v, want ignored-start failure", err)
	}
}

// Without Total-Results the walk cannot read termination out of the page body:
// BibTeX renders nothing for an attachment, so a whole page of them is blank
// in the middle of a full collection. Stopping there would silently drop
// everything after it, which is the same class of bug as the single-shot
// export this pagination replaced.
func TestExportCollectionKeepsGoingPastABlankMiddlePageWithoutTotalResults(t *testing.T) {
	records := append(manyIDs("attachment", 100), manyIDs("item", 50)...)
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": records},
		subcols: map[string][]string{"ROOT": nil},
		noTotal: true,
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	for _, id := range manyIDs("item", 50) {
		if !strings.Contains(out.String(), "@article{"+id+"}") {
			t.Fatalf("export stopped at the blank attachment page and dropped %s", id)
		}
	}
}

// Two adjacent pages can be byte-identical when they contain only
// unrenderable attachments. Their opaque output is not a pagination signal.
func TestExportCollectionWalksPastConsecutiveBlankPages(t *testing.T) {
	records := append(manyIDs("attachment", 200), manyIDs("item", 50)...)
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": records},
		subcols: map[string][]string{"ROOT": nil},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 0); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if !strings.Contains(out.String(), "@article{item049}") {
		t.Fatal("export stopped after consecutive blank pages")
	}
}

// Zotero resolves a duplicate citation key only within one translator call.
// Paginated output must preserve that uniqueness across calls.
func TestExportCollectionDeduplicatesBibTeXKeysAcrossPages(t *testing.T) {
	client := &exportPageStub{
		items:   map[string][]string{"ROOT": {"first", "second"}},
		subcols: map[string][]string{"ROOT": nil},
		bibtex:  map[string]string{"first": "same", "second": "same"},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", true, 1); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if got := out.String(); strings.Count(got, "@article{same,") != 1 || strings.Count(got, "@article{same-1,") != 1 || strings.Count(got, "title = {same}") != 2 {
		t.Fatalf("BibTeX keys = %q, want distinct keys and unchanged field values", got)
	}
}

func TestDeduplicateBibTeXCitationKeysPreservesAtSignsInFieldValues(t *testing.T) {
	input := `@article{same,
  annote = {Contact a@example.com \textit{urgent}, follow up},
  title = {First}
}
@article{same,
  annote = {Contact a@example.com \textit{urgent}, follow up},
  title = {Second}
}`
	want := `@article{same,
  annote = {Contact a@example.com \textit{urgent}, follow up},
  title = {First}
}
@article{same-1,
  annote = {Contact a@example.com \textit{urgent}, follow up},
  title = {Second}
}`
	if got := deduplicateBibTeXCitationKeys(input, make(map[string]bool)); got != want {
		t.Fatalf("deduplicateBibTeXCitationKeys corrupted field content:\n%s\nwant:\n%s", got, want)
	}
}

func TestDeduplicateBibTeXCitationKeysIgnoresEntrySyntaxInsideFieldValues(t *testing.T) {
	input := `@article{same,
  annote = {The literal @article{not-a-record, value} belongs in this note}
}
@article{same,
  annote = {The literal @article{not-a-record, value} belongs in this note}
}`
	want := `@article{same,
  annote = {The literal @article{not-a-record, value} belongs in this note}
}
@article{same-1,
  annote = {The literal @article{not-a-record, value} belongs in this note}
}`
	if got := deduplicateBibTeXCitationKeys(input, make(map[string]bool)); got != want {
		t.Fatalf("deduplicateBibTeXCitationKeys rewrote field content:\n%s\nwant:\n%s", got, want)
	}
}

func TestDeduplicateBibTeXCitationKeysLeavesNonRecordsAndCommentsUntouched(t *testing.T) {
	input := `@comment{same, metadata}
@comment{same, metadata}
@preamble{"one, two"}
@preamble{"one, two"}
@string{abbr = "one, two"}
@string{abbr = "one, two"}
% @article{fake, title = {commented}}
@article
{fake, title = {real}}
@article
{fake, title = {real duplicate}}`
	want := `@comment{same, metadata}
@comment{same, metadata}
@preamble{"one, two"}
@preamble{"one, two"}
@string{abbr = "one, two"}
@string{abbr = "one, two"}
% @article{fake, title = {commented}}
@article
{fake, title = {real}}
@article
{fake-1, title = {real duplicate}}`
	if got := deduplicateBibTeXCitationKeys(input, make(map[string]bool)); got != want {
		t.Fatalf("deduplicateBibTeXCitationKeys rewrote a non-record:\n%s\nwant:\n%s", got, want)
	}
}

func TestDeduplicateBibTeXCitationKeysHonorsEscapedBraces(t *testing.T) {
	input := `@article{same,
  annote = {Contact \} a@example.com \textit{urgent}, follow up}
}
@article{same,
  annote = {Contact \} a@example.com \textit{urgent}, follow up}
}`
	want := `@article{same,
  annote = {Contact \} a@example.com \textit{urgent}, follow up}
}
@article{same-1,
  annote = {Contact \} a@example.com \textit{urgent}, follow up}
}`
	if got := deduplicateBibTeXCitationKeys(input, make(map[string]bool)); got != want {
		t.Fatalf("deduplicateBibTeXCitationKeys misread escaped braces:\n%s\nwant:\n%s", got, want)
	}
}

func TestExportCollectionDeduplicatesBibTeXKeysAcrossSubcollections(t *testing.T) {
	client := &exportPageStub{
		items: map[string][]string{
			"ROOT": {"root"},
			"SUB":  {"sub"},
		},
		subcols: map[string][]string{
			"ROOT": {"SUB"},
			"SUB":  nil,
		},
		bibtex: map[string]string{"root": "same", "sub": "same"},
	}
	var out bytes.Buffer
	if err := exportCollection(context.Background(), client, &out, "ROOT", "bibtex", false, 1); err != nil {
		t.Fatalf("exportCollection: %v", err)
	}
	if got := out.String(); strings.Count(got, "@article{same,") != 1 || strings.Count(got, "@article{same-1,") != 1 {
		t.Fatalf("BibTeX keys = %q, want same and same-1", got)
	}
}

// collectionExportFixtureItems are stored exactly as the API serves them, so a
// mirror-backed export and a live export can be compared on identical rows.
var collectionExportFixtureItems = []json.RawMessage{
	json.RawMessage(`{"key":"IROOT","version":3,"data":{"key":"IROOT","itemType":"journalArticle","title":"Root Item","collections":["ROOT"]}}`),
	json.RawMessage(`{"key":"ISUB","version":4,"data":{"key":"ISUB","itemType":"book","title":"Sub Item","collections":["SUB"]}}`),
	json.RawMessage(`{"key":"IELSE","version":5,"data":{"key":"IELSE","itemType":"book","title":"Unrelated","collections":["OTHER"]}}`),
}

var collectionExportFixtureCollections = []json.RawMessage{
	json.RawMessage(`{"key":"ROOT","version":1,"data":{"key":"ROOT","name":"Root","parentCollection":false}}`),
	json.RawMessage(`{"key":"SUB","version":2,"data":{"key":"SUB","name":"Sub","parentCollection":"ROOT"}}`),
	json.RawMessage(`{"key":"OTHER","version":6,"data":{"key":"OTHER","name":"Other","parentCollection":false}}`),
}

// seedCollectionExportStore mirrors a two-level collection tree plus one
// unrelated collection, so a local export that ignored the requested scope
// would show up as a leaked item rather than as a passing test.
func seedCollectionExportStore(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatalf("mkdir store dir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if _, _, err := db.UpsertBatch("items", collectionExportFixtureItems); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, _, err := db.UpsertBatch("collections", collectionExportFixtureCollections); err != nil {
		t.Fatalf("seed collections: %v", err)
	}
	if err := db.SaveSyncState("items", "", len(collectionExportFixtureItems)); err != nil {
		t.Fatalf("save items sync state: %v", err)
	}
	if err := db.SaveSyncState("collections", "", len(collectionExportFixtureCollections)); err != nil {
		t.Fatalf("save collections sync state: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// newCollectionExportServer serves the same subtree the mirror holds, using the
// package's httptest Zotero pattern.
func newCollectionExportServer(t *testing.T) *httptest.Server {
	t.Helper()
	byCollection := map[string][]json.RawMessage{
		"ROOT": {collectionExportFixtureItems[0]},
		"SUB":  {collectionExportFixtureItems[1]},
	}
	children := map[string][]json.RawMessage{
		"ROOT": {collectionExportFixtureCollections[1]},
		"SUB":  {},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encode := func(rows []json.RawMessage) {
			if rows == nil {
				rows = []json.RawMessage{}
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
			if start := r.URL.Query().Get("start"); start != "" && start != "0" {
				rows = []json.RawMessage{}
			}
			body, err := json.Marshal(rows)
			if err != nil {
				t.Errorf("encode fixture rows: %v", err)
				return
			}
			_, _ = w.Write(body)
		}
		switch path := strings.TrimPrefix(r.URL.Path, "/users/0"); path {
		case "/collections/ROOT", "/collections/SUB":
			// The existence check every collection-scoped command runs first.
			_, _ = w.Write(collectionExportFixtureCollections[map[string]int{"ROOT": 0, "SUB": 1}[strings.Split(path, "/")[2]]])
		case "/collections/ROOT/items", "/collections/SUB/items":
			encode(byCollection[strings.Split(path, "/")[2]])
		case "/collections/ROOT/collections", "/collections/SUB/collections":
			encode(children[strings.Split(path, "/")[2]])
		default:
			t.Errorf("unexpected live request %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runCollectionsExportCmd(t *testing.T, flags *rootFlags, args ...string) (string, error) {
	t.Helper()
	cmd := newCollectionsExportCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func exportedItemKeys(t *testing.T, out string) []string {
	t.Helper()
	var rows []struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("export output is not a JSON array (%v): %q", err, out)
	}
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.Key)
	}
	sort.Strings(keys)
	return keys
}

// TestCollectionsExportJSONLocalMatchesLivePath is the offline promise: with
// Zotero closed and a synced store, the subtree export still resolves the same
// items. It compares the mirror-backed run against the live run rather than
// against a hand-written expectation, so a scope bug on either side fails here.
func TestCollectionsExportJSONLocalMatchesLivePath(t *testing.T) {
	seedCollectionExportStore(t)
	srv := newCollectionExportServer(t)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	liveOut, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "live", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", "json")
	if err != nil {
		t.Fatalf("live export: %v", err)
	}
	liveKeys := exportedItemKeys(t, liveOut)
	if len(liveKeys) != 2 {
		t.Fatalf("live export keys = %v, want the root item and the subcollection item", liveKeys)
	}

	// Zotero closed: the base URL now points at a port nothing serves, so any
	// live read would fail rather than quietly answer.
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")
	localOut, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "local", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", "json")
	if err != nil {
		t.Fatalf("local export with Zotero closed: %v", err)
	}
	localKeys := exportedItemKeys(t, localOut)
	if !reflect.DeepEqual(localKeys, liveKeys) {
		t.Fatalf("local export keys = %v, live = %v", localKeys, liveKeys)
	}
	if strings.Contains(localOut, "IELSE") {
		t.Fatalf("local export leaked an item from an unrelated collection: %q", localOut)
	}
}

// TestCollectionsExportJSONLocalHonorsFlat proves the local subcollection
// planner is what descends the tree: --flat must stop at the root.
func TestCollectionsExportJSONLocalHonorsFlat(t *testing.T) {
	seedCollectionExportStore(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")

	out, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "local", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", "json", "--flat")
	if err != nil {
		t.Fatalf("flat local export: %v", err)
	}
	if got := exportedItemKeys(t, out); !reflect.DeepEqual(got, []string{"IROOT"}) {
		t.Fatalf("flat local export keys = %v, want [IROOT]", got)
	}
}

// TestCollectionsExportTranslatorFormatsRefuseOffline covers the deliberate
// non-goal: bibtex/ris/csljson come from Zotero's export translators, which the
// mirror cannot render. A local .bib would carry citation keys that Better
// BibTeX never assigned, so the refusal is the product decision — and it has to
// name the offline route rather than just failing.
func TestCollectionsExportTranslatorFormatsRefuseOffline(t *testing.T) {
	for _, format := range []string{"bibtex", "ris", "csljson"} {
		t.Run(format, func(t *testing.T) {
			seedCollectionExportStore(t)
			t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")

			out, err := runCollectionsExportCmd(t, &rootFlags{asJSON: true, dataSource: "local", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", format)
			if err == nil {
				t.Fatalf("--format %s --data-source local succeeded; output %q", format, out)
			}
			assertPreconditionExitCode(t, err, 9)
			var env preconditionUnmetEnvelope
			if decodeErr := json.Unmarshal([]byte(out), &env); decodeErr != nil {
				t.Fatalf("output is not a precondition_unmet envelope; decode %q: %v", out, decodeErr)
			}
			if env.Kind != "precondition_unmet" || env.Precondition != preconditionLiveLocalAPI {
				t.Fatalf("envelope = %+v, want precondition_unmet/live_local_api", env)
			}
			if env.Capability != "collections export" {
				t.Fatalf("capability = %q, want collections export", env.Capability)
			}
			if !strings.Contains(strings.Join(env.Remediation, " "), "--format json") {
				t.Fatalf("remediation does not name the offline route: %v", env.Remediation)
			}
		})
	}
}

// TestCollectionsExportTranslatorFormatRefusesWhenZoteroGoesAway covers auto
// mode: a translator export must not degrade into a mirror dump when the
// desktop stops answering mid-flight.
func TestCollectionsExportTranslatorFormatRefusesWhenZoteroGoesAway(t *testing.T) {
	seedCollectionExportStore(t)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/users/0")

	out, err := runCollectionsExportCmd(t, &rootFlags{asJSON: true, dataSource: "auto", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", "bibtex")
	if err == nil {
		t.Fatalf("auto-mode bibtex export succeeded with Zotero unreachable; output %q", out)
	}
	assertPreconditionExitCode(t, err, 9)
	if !strings.Contains(out, "precondition_unmet") {
		t.Fatalf("output = %q, want a precondition_unmet envelope", out)
	}
	if strings.Contains(out, "Root Item") {
		t.Fatalf("translator export degraded into mirrored item JSON: %q", out)
	}
}

// bibtexExportServer serves one BibTeX page for ROOT and answers any other
// collection's /items the way Zotero's local API does: with library data
// instead of a 404. Only /collections/<key> itself reveals the miss.
func bibtexExportServer(t *testing.T, requests *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		path := strings.TrimPrefix(r.URL.Path, "/users/0")
		switch {
		case path == "/collections/ROOT":
			_, _ = w.Write([]byte(`{"key":"ROOT","version":1,"data":{"key":"ROOT","name":"Root"}}`))
		case path == "/collections/ROOT/collections":
			_, _ = w.Write([]byte(`[]`))
		case strings.HasSuffix(path, "/items"):
			w.Header().Set("Total-Results", "1")
			_, _ = w.Write([]byte(`[{"key":"IROOTAB2","data":{"itemType":"journalArticle"},"bibtex":"@article{rootitem}\n"}]`))
		default:
			http.Error(w, "Collection not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runCollectionsExportCmdWithStderr(t *testing.T, flags *rootFlags, args ...string) (string, string, error) {
	t.Helper()
	cmd := newCollectionsExportCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

// Zotero's local API answers /collections/<unknown>/items with the whole
// library. The export must refuse an unknown key (exit 3) before it reads or
// writes anything, so `collections export KEY > refs.bib` can never produce a
// plausible .bib of the wrong library.
func TestCollectionsExportUnknownCollectionIsNotFound(t *testing.T) {
	seedCollectionExportStore(t)
	for _, format := range []string{"bibtex", "json"} {
		t.Run(format, func(t *testing.T) {
			var requests int
			srv := bibtexExportServer(t, &requests)
			t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
			target := filepath.Join(t.TempDir(), "refs.out")

			out, stderr, err := runCollectionsExportCmdWithStderr(t, &rootFlags{dataSource: "live", noCache: true, timeout: 5 * time.Second}, "MISSAB23", "--format", format, "-o", target)
			if err == nil || ExitCode(err) != 3 {
				t.Fatalf("error = %v, exit=%d; want not found (exit 3)", err, ExitCode(err))
			}
			if out != "" || stderr != "" {
				t.Fatalf("stdout=%q stderr=%q, want nothing printed", out, stderr)
			}
			for _, path := range []string{target, target + ".lock"} {
				if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Fatalf("%s exists after a refused export: %v", path, statErr)
				}
			}
		})
	}

	t.Run("local mirror", func(t *testing.T) {
		_, _, err := runCollectionsExportCmdWithStderr(t, &rootFlags{dataSource: "local", noCache: true, timeout: 5 * time.Second}, "MISSAB23", "--format", "json")
		if err == nil || ExitCode(err) != 3 {
			t.Fatalf("error = %v, exit=%d; want not found (exit 3)", err, ExitCode(err))
		}
	})
}

// A bad --format is a usage error (exit 2) decided before any request.
func TestCollectionsExportRejectsBadFormatBeforeWork(t *testing.T) {
	var requests int
	srv := bibtexExportServer(t, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	_, _, err := runCollectionsExportCmdWithStderr(t, &rootFlags{noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", "bogus")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("error = %v, exit=%d; want usage error (exit 2)", err, ExitCode(err))
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want none before the format is validated", requests)
	}
}

// --dry-run reads the collection but writes nothing: no file, no temporary
// file, no .lock sibling, and an existing target keeps its bytes.
func TestCollectionsExportDryRunWritesNothing(t *testing.T) {
	var requests int
	srv := bibtexExportServer(t, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.bib")
	if err := os.WriteFile(existing, []byte("PRECIOUS"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(dir, "fresh.bib")

	for _, tc := range []struct {
		target       string
		wantReplaced bool
		wantMessage  string
	}{
		{existing, true, "replacing the existing file; nothing was written"},
		{fresh, false, "new file"},
	} {
		out, stderr, err := runCollectionsExportCmdWithStderr(t, &rootFlags{dryRun: true, noCache: true, timeout: 5 * time.Second}, "ROOT", "--flat", "-o", tc.target)
		if err != nil {
			t.Fatalf("dry-run export to %s: %v", tc.target, err)
		}
		if out != "" || !strings.Contains(stderr, "Dry run: would write") || !strings.Contains(stderr, tc.wantMessage) || !strings.Contains(stderr, "nothing was written") {
			t.Fatalf("stdout=%q stderr=%q, want the dry-run notice on stderr only", out, stderr)
		}

		jsonOut, _, err := runCollectionsExportCmdWithStderr(t, &rootFlags{asJSON: true, dryRun: true, noCache: true, timeout: 5 * time.Second}, "ROOT", "--flat", "-o", tc.target)
		if err != nil {
			t.Fatalf("dry-run export --json to %s: %v", tc.target, err)
		}
		var result collectionExportResult
		if err := json.Unmarshal([]byte(jsonOut), &result); err != nil {
			t.Fatalf("decode %q: %v", jsonOut, err)
		}
		if !result.DryRun || result.Replaced != tc.wantReplaced || result.Bytes == 0 || result.Output != tc.target {
			t.Fatalf("result = %+v, want a dry run of %s (replaced=%v) that counts the bytes", result, tc.target, tc.wantReplaced)
		}
	}
	if got, _ := os.ReadFile(existing); string(got) != "PRECIOUS" {
		t.Fatalf("existing file = %q, want it untouched by --dry-run", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries, want only existing.bib (no new file, temp file or .lock)", len(entries))
	}
}

// A real export reports whether it replaced a file, like `export -o`.
func TestCollectionsExportOutputReportsReplaced(t *testing.T) {
	var requests int
	srv := bibtexExportServer(t, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	target := filepath.Join(t.TempDir(), "refs.bib")

	for i, wantReplaced := range []bool{false, true} {
		out, _, err := runCollectionsExportCmdWithStderr(t, &rootFlags{asJSON: true, noCache: true, timeout: 5 * time.Second}, "ROOT", "--flat", "-o", target)
		if err != nil {
			t.Fatalf("export %d: %v", i, err)
		}
		var result collectionExportResult
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatalf("decode %q: %v", out, err)
		}
		if result.Replaced != wantReplaced || result.DryRun || result.Bytes != int64(len("@article{rootitem}\n")) {
			t.Fatalf("export %d result = %+v, want replaced=%v", i, result, wantReplaced)
		}
	}
	if got, _ := os.ReadFile(target); string(got) != "@article{rootitem}\n" {
		t.Fatalf("exported file = %q", got)
	}
}

// Under --json/--agent a text export is one JSON document.
func TestCollectionsExportJSONWrapsTextPayload(t *testing.T) {
	var requests int
	srv := bibtexExportServer(t, &requests)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	out, _, err := runCollectionsExportCmdWithStderr(t, &rootFlags{asJSON: true, noCache: true, timeout: 5 * time.Second}, "ROOT", "--flat")
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	var wrapped struct {
		Format  string `json:"format"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(out), &wrapped); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	if wrapped.Format != "bibtex" || wrapped.Content != "@article{rootitem}\n" {
		t.Fatalf("wrapped = %+v, want the bibtex text as content", wrapped)
	}
}

// A literal % inside a field value is not a comment: Zotero writes url and doi
// unescaped, so it must not hide the entry's closing brace.
func TestDeduplicateBibTeXCitationKeysAfterPercentInFieldValue(t *testing.T) {
	input := "@article{a,\n\turl = {https://x.org/a%20},\n}\n@article{a,\n}\n"
	want := "@article{a,\n\turl = {https://x.org/a%20},\n}\n@article{a-1,\n}\n"
	if got := deduplicateBibTeXCitationKeys(input, make(map[string]bool)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// exportLibrary is a live API over collections of item keys. It honors include,
// start, limit and itemKey, and reports Total-Results, so a walk is judged on
// what it asks for rather than on a canned page.
type exportLibrary struct {
	mu          sync.Mutex
	collections map[string][]string
	children    map[string][]string
	version     int
	// childItems are the attachments of a parent. Like the desktop API, an
	// itemKey query returns them along with the requested parents.
	childItems map[string][]string
	noVersion  bool // a server that sends no Last-Modified-Version
	// onItemPage runs before each collection item page;
	// returning false cuts the response short.
	onItemPage func(l *exportLibrary, collKey string, start int) bool
}

func (l *exportLibrary) start(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		defer l.mu.Unlock()
		q := r.URL.Query()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/users/0/"), "/")
		start, _ := strconv.Atoi(q.Get("start"))
		var keys []string
		switch {
		case len(parts) == 2 && parts[0] == "collections":
			fmt.Fprintf(w, `{"key":%q,"version":1,"data":{"key":%q,"name":"c"}}`, parts[1], parts[1])
			return
		case len(parts) == 3 && parts[2] == "collections":
			rows := make([]string, 0)
			if start == 0 {
				for _, child := range l.children[parts[1]] {
					rows = append(rows, fmt.Sprintf(`{"key":%q}`, child))
				}
			}
			fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
			return
		case len(parts) == 3 && parts[2] == "items":
			if l.onItemPage != nil && !l.onItemPage(l, parts[1], start) {
				// A body cut short is what the client reports as a
				// network failure.
				w.Header().Set("Content-Length", "1024")
				_, _ = w.Write([]byte("["))
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			keys = l.collections[parts[1]]
		case len(parts) == 1 && parts[0] == "items" && q.Get("itemKey") != "":
			for _, key := range strings.Split(q.Get("itemKey"), ",") {
				keys = append(append(keys, key), l.childItems[key]...)
			}
		default:
			t.Errorf("unexpected live request %q", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
		if !l.noVersion {
			w.Header().Set("Last-Modified-Version", strconv.Itoa(l.version+1))
		}
		limit, err := strconv.Atoi(q.Get("limit"))
		if err != nil {
			limit = len(keys)
		}
		page := keys[min(start, len(keys)):min(start+limit, len(keys))]
		rows := make([]json.RawMessage, 0, len(page))
		for _, key := range page {
			rows = append(rows, stubExportItem(key, strings.TrimPrefix(q.Get("include"), "data,"), ""))
		}
		body, err := json.Marshal(rows)
		if err != nil {
			t.Errorf("encode rows: %v", err)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
}

// Live and mirror offsets do not address the same rows, so one walk must not
// change source after its first page.
func TestCollectionsExportJSONDoesNotMixLiveAndMirrorPages(t *testing.T) {
	seedCollectionExportStore(t)
	library := &exportLibrary{
		collections: map[string][]string{"ROOT": manyIDs("item", 150)},
		onItemPage:  func(_ *exportLibrary, _ string, start int) bool { return start == 0 },
	}
	srv := library
	home, config := os.Getenv("HOME"), os.Getenv("ZOTERO_CONFIG")
	srv.start(t)
	t.Setenv("HOME", home)
	t.Setenv("ZOTERO_CONFIG", config)

	output := filepath.Join(t.TempDir(), "items.json")
	_, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "auto", noCache: true, quiet: true, timeout: 5 * time.Second}, "ROOT", "--format", "json", "--flat", "-o", output)
	if err == nil {
		data, _ := os.ReadFile(output)
		t.Fatalf("export mixed live and mirror pages and succeeded with %d rows", len(exportedItemKeys(t, string(data))))
	}
	if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
		t.Fatalf("partial export was published: %v", statErr)
	}
}

// An edit or removal between pages shifts every later offset, so a changed
// version or count must refuse the export instead of publishing around the gap.
func TestCollectionsExportRefusesAChangingCollection(t *testing.T) {
	removeFirst := func(l *exportLibrary, collKey string, start int) bool {
		if start > 0 && len(l.collections[collKey]) == 150 {
			l.collections[collKey] = l.collections[collKey][1:]
			l.version++
		}
		return true
	}
	editBetweenCollections := func(l *exportLibrary, collKey string, _ int) bool {
		if collKey == "SUB" {
			l.version = 1
		}
		return true
	}
	for _, format := range []string{"bibtex", "ris", "csljson", "json"} {
		for name, change := range map[string]struct {
			noVersion bool
			hook      func(*exportLibrary, string, int) bool
		}{
			"removal":                   {hook: removeFirst},
			"removal without a version": {noVersion: true, hook: removeFirst},
			"edit between collections":  {hook: editBetweenCollections},
			// Zotero 7 to 9: a local edit moves an item to the front while the
			// version and the count stay as they were.
			"reorder": {hook: func(l *exportLibrary, collKey string, start int) bool {
				if keys := l.collections[collKey]; start > 0 && keys[0] == "item000" {
					l.collections[collKey] = append([]string{keys[len(keys)-1]}, keys[:len(keys)-1]...)
				}
				return true
			}},
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				library := &exportLibrary{
					collections: map[string][]string{"ROOT": manyIDs("item", 150), "SUB": {"subitem"}},
					children:    map[string][]string{"ROOT": {"SUB"}},
					noVersion:   change.noVersion,
					onItemPage:  change.hook,
				}
				library.start(t)
				output := filepath.Join(t.TempDir(), "refs")
				if err := os.WriteFile(output, []byte("previous"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "live", noCache: true, quiet: true, timeout: 5 * time.Second}, "ROOT", "--format", format, "-o", output)
				if err == nil {
					t.Fatal("export of a changing collection succeeded")
				}
				assertPreconditionExitCode(t, err, 9)
				// Stdout exports may be partly written by now.
				if strings.Contains(err.Error(), "nothing was exported") {
					t.Fatalf("refusal claims nothing was exported: %v", err)
				}
				if data, readErr := os.ReadFile(output); readErr != nil || string(data) != "previous" {
					t.Fatalf("previous artifact = %q, %v", data, readErr)
				}
			})
		}
	}
}

// An item filed in a collection and in its subcollection is one work: it must
// appear once, or BibTeX gets a second key for it and CSL-JSON a duplicate id.
func TestCollectionsExportListsASharedItemOnce(t *testing.T) {
	// New items with attachments sit next to the shared one.
	fresh := manyIDs("fresh", 60)
	for _, format := range []string{"bibtex", "ris", "csljson", "json"} {
		t.Run(format, func(t *testing.T) {
			library := &exportLibrary{
				collections: map[string][]string{
					"ROOT": {"shared", "rootonly"},
					"SUB":  append([]string{"shared"}, fresh...),
					"SUB2": {"shared", "rootonly"},
				},
				children:   map[string][]string{"ROOT": {"SUB", "SUB2"}},
				childItems: map[string][]string{"fresh000": {"attachment000"}},
			}
			library.start(t)
			out, err := runCollectionsExportCmd(t, &rootFlags{dataSource: "live", noCache: true, timeout: 5 * time.Second}, "ROOT", "--format", format)
			if err != nil {
				t.Fatalf("export: %v", err)
			}
			marker := map[string]string{"bibtex": "@article{%s", "ris": "ID  - %s", "csljson": `"id":%q`, "json": `{"data":{"itemType":"journalArticle","key":%q}`}[format]
			for _, key := range append([]string{"shared", "rootonly"}, fresh...) {
				if n := strings.Count(out, fmt.Sprintf(marker, key)); n != 1 {
					t.Fatalf("%s appears %d times, want 1", key, n)
				}
			}
		})
	}
}
