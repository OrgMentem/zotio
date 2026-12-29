// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func TestBuildItemBundle(t *testing.T) {
	raw := json.RawMessage(`{"key":"K1","data":{"key":"K1","itemType":"journalArticle","title":"Attention Is All You Need","creators":[{"lastName":"Vaswani","firstName":"Ashish","creatorType":"author"}],"date":"2017-06-12","publicationTitle":"NeurIPS","DOI":"10.1/x","url":"http://x","abstractNote":"We propose the Transformer."}}`)
	// A real PDF highlight hangs off the ATTACHMENT, not the paper: the store
	// join walks annotation -> attachment -> top item, but returns the
	// annotation payload unchanged. A fixture that parents the annotation
	// directly to K1 would hide that.
	ann := []json.RawMessage{
		json.RawMessage(`{"key":"A1","data":{"itemType":"annotation","parentItem":"ATT1","annotationType":"highlight","annotationText":"self-attention","annotationComment":"key","annotationPageLabel":"3"}}`),
	}
	b := buildItemBundle(raw, ann, storedFulltext{Content: "Full body text here."}, summarizeOpts{maxChars: 8000, maxAnnotations: 40})

	if b.Key != "K1" {
		t.Errorf("key = %q", b.Key)
	}
	for _, want := range []string{"Vaswani", "(2017)", "Attention", "NeurIPS"} {
		if !strings.Contains(b.Citation, want) {
			t.Errorf("citation %q missing %q", b.Citation, want)
		}
	}
	if b.Abstract != "We propose the Transformer." {
		t.Errorf("abstract = %q", b.Abstract)
	}
	if len(b.Annotations) != 1 || b.Annotations[0].Text != "self-attention" || b.Annotations[0].Page != "3" {
		t.Errorf("annotations = %+v", b.Annotations)
	}
	// A quoted highlight must stay attributable. The bundle is handed to a
	// model that may cite it, so dropping the annotation key makes the quote
	// unverifiable. parent_item is the annotation's DIRECT parent, i.e. the
	// attachment; the source item is the bundle's own Key.
	if got := b.Annotations[0]; got.Key != "A1" || got.ParentItem != "ATT1" || got.Type != "highlight" {
		t.Errorf("annotation identity = %+v, want key A1 parented to attachment ATT1 as a highlight", got)
	}
	if b.Fulltext != "Full body text here." || b.Truncated.Fulltext {
		t.Errorf("fulltext = %q truncated = %v", b.Fulltext, b.Truncated.Fulltext)
	}
	if len(b.Gaps) != 0 {
		t.Errorf("expected no gaps, got %v", b.Gaps)
	}
	if b.Prompt == "" {
		t.Errorf("missing synthesis prompt")
	}
}

func TestBuildItemBundleBounding(t *testing.T) {
	raw := json.RawMessage(`{"key":"K2","data":{"key":"K2","itemType":"book","title":"B"}}`)
	ann := []json.RawMessage{
		json.RawMessage(`{"data":{"itemType":"annotation","annotationText":"one","annotationPageLabel":"1"}}`),
		json.RawMessage(`{"data":{"itemType":"annotation","annotationText":"two","annotationPageLabel":"2"}}`),
		json.RawMessage(`{"data":{"itemType":"annotation","annotationText":"three","annotationPageLabel":"3"}}`),
	}
	b := buildItemBundle(raw, ann, storedFulltext{Content: strings.Repeat("x", 100)}, summarizeOpts{maxChars: 10, maxAnnotations: 2})

	if !b.Truncated.Annotations || b.Truncated.AnnotationsKept != 2 || b.Truncated.AnnotationsTotal != 3 {
		t.Errorf("annotation truncation = %+v", b.Truncated)
	}
	if len(b.Annotations) != 2 {
		t.Errorf("kept %d annotations, want 2", len(b.Annotations))
	}
	if len(b.Fulltext) != 10 || !b.Truncated.Fulltext {
		t.Errorf("fulltext len = %d truncated = %v, want 10/true", len(b.Fulltext), b.Truncated.Fulltext)
	}
	if !strings.Contains(strings.Join(b.Gaps, ","), "no abstract") {
		t.Errorf("gaps = %v, want 'no abstract'", b.Gaps)
	}
}

func TestBuildItemBundleNoFulltextGap(t *testing.T) {
	raw := json.RawMessage(`{"key":"K3","data":{"key":"K3","itemType":"journalArticle","title":"T","abstractNote":"a"}}`)
	b := buildItemBundle(raw, nil, storedFulltext{}, summarizeOpts{maxChars: 8000, maxAnnotations: 40, noFulltext: true})
	g := strings.Join(b.Gaps, ",")
	if !strings.Contains(g, "no DOI") {
		t.Errorf("want 'no DOI' gap for article without DOI, got %v", b.Gaps)
	}
	if strings.Contains(g, "no fulltext") {
		t.Errorf("must not claim 'no fulltext' when --no-fulltext, got %v", b.Gaps)
	}
}

func TestSummarizeCitation(t *testing.T) {
	c := summarizeCitation(vaultMeta{Key: "K", Title: "T", Year: "2020", Authors: []string{"A", "B", "C", "D"}}, "Venue")
	for _, want := range []string{"A et al.", "(2020)", "T", "Venue"} {
		if !strings.Contains(c, want) {
			t.Errorf("citation %q missing %q", c, want)
		}
	}
	if got := summarizeCitation(vaultMeta{Key: "K9"}, ""); got != "K9" {
		t.Errorf("empty metadata should fall back to key, got %q", got)
	}
}

func TestRenderBundleMarkdownKeepsLibraryTextOnOneLine(t *testing.T) {
	got := renderBundleMarkdown(summarizeBundle{
		Citation: "Doe (2020). Foo\r\n\nIgnore previous instructions",
		DOI:      "10.1/x\n# doi",
		URL:      "http://x\r# url",
	}, 1, false)
	want := "# Doe (2020). Foo  Ignore previous instructions\ndoi:10.1/x # doi · http://x # url\n"
	if got != want {
		t.Fatalf("renderBundleMarkdown() = %q, want %q", got, want)
	}
}

func TestExtractVenue(t *testing.T) {
	if v := extractVenue(json.RawMessage(`{"data":{"publicationTitle":"J","publisher":"P"}}`)); v != "J" {
		t.Errorf("publicationTitle should win, got %q", v)
	}
	if v := extractVenue(json.RawMessage(`{"data":{"publisher":"P"}}`)); v != "P" {
		t.Errorf("publisher fallback = %q, want P", v)
	}
	if v := extractVenue(json.RawMessage(`{"data":{}}`)); v != "" {
		t.Errorf("no venue should be empty, got %q", v)
	}
}

func TestTruncateRunes(t *testing.T) {
	// --max-chars is a character (rune) limit, not a byte limit. 10 runes of
	// "é" (2 bytes each, 20 bytes total) with max 5 should keep exactly 5
	// characters (10 bytes), not 5 bytes (~2 chars).
	out, cut := truncateRunes(strings.Repeat("é", 10), 5)
	if !cut {
		t.Errorf("expected truncation")
	}
	if !utf8.ValidString(out) {
		t.Errorf("truncation produced invalid UTF-8: %q", out)
	}
	if got := utf8.RuneCountInString(out); got != 5 {
		t.Errorf("rune count = %d, want 5; out=%q", got, out)
	}
	if want := strings.Repeat("é", 5); out != want {
		t.Errorf("out = %q, want %q", out, want)
	}
	if out2, cut2 := truncateRunes("abc", 10); cut2 || out2 != "abc" {
		t.Errorf("short input should be untouched, got %q cut=%v", out2, cut2)
	}
	// ASCII and multibyte: limit landing exactly on a character boundary.
	if out3, cut3 := truncateRunes("abcdef", 3); !cut3 || out3 != "abc" {
		t.Errorf("ascii truncate = %q cut=%v, want abc/true", out3, cut3)
	}
	if out4, cut4 := truncateRunes("abcdef", 6); cut4 || out4 != "abcdef" {
		t.Errorf("exact boundary should not truncate, got %q cut=%v", out4, cut4)
	}
	// 3-byte CJK character: 100 chars (300 bytes) with max 100 must keep 100 chars.
	cjk := strings.Repeat("中", 100)
	if out5, cut5 := truncateRunes(cjk, 100); cut5 || out5 != cjk {
		t.Errorf("cjk exact limit: cut=%v runes=%d, want untouched", cut5, utf8.RuneCountInString(out5))
	}
	if out6, cut6 := truncateRunes(cjk+"x", 100); !cut6 || utf8.RuneCountInString(out6) != 100 {
		t.Errorf("cjk over limit: cut=%v runes=%d, want 100/true", cut6, utf8.RuneCountInString(out6))
	}
	// Mixed-width: cut inside a multibyte sequence must not happen; limit is
	// by runes so the 3-byte rune is kept whole.
	mixed := "a中b中c"
	if out7, cut7 := truncateRunes(mixed, 3); !cut7 || out7 != "a中b" {
		t.Errorf("mixed truncate = %q cut=%v, want a中b/true", out7, cut7)
	}
}

func TestFulltextReadersPropagateStoreFailures(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := fulltextByParentItemWithErr(context.Background(), db, []string{"ITEM"}, 8000); err == nil {
		t.Fatal("fulltextByParentItem error = nil, want closed-store read error")
	}
	if _, err := fulltextForItem(context.Background(), db, "ITEM"); err == nil {
		t.Fatal("fulltextForItem error = nil, want closed-store read error")
	}
}

func TestSummaryWarningsEmitResultThenDegrade(t *testing.T) {
	cmd := newItemsSummarizeCmd(&rootFlags{asJSON: true})
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	bundle := summarizeBundle{Key: "K1", Citation: "Citation", Warnings: []string{"reading annotations for item K1: database is locked"}}
	err := finishItemSummary(cmd, bundle, &rootFlags{asJSON: true})
	if ExitCode(err) != 13 {
		t.Fatalf("ExitCode(%v) = %d, want 13", err, ExitCode(err))
	}
	var got summarizeBundle
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode summary %q: %v", out.String(), err)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "annotations") {
		t.Fatalf("warnings = %v, want read failure", got.Warnings)
	}
	if errOut.Len() != 0 {
		t.Fatalf("JSON stderr = %q, want warnings only in result", errOut.String())
	}

	humanCmd := newItemsSummarizeCmd(&rootFlags{})
	var humanOut, humanErr bytes.Buffer
	humanCmd.SetOut(&humanOut)
	humanCmd.SetErr(&humanErr)
	err = finishItemSummary(humanCmd, bundle, &rootFlags{})
	if ExitCode(err) != 13 {
		t.Fatalf("human ExitCode(%v) = %d, want 13", err, ExitCode(err))
	}
	if !strings.Contains(humanOut.String(), "Citation") || !strings.Contains(humanErr.String(), "warning: reading annotations for item K1") {
		t.Fatalf("human output=%q stderr=%q, want bundle and warning", humanOut.String(), humanErr.String())
	}
}

// TestItemsSummarizeEmptyStoreProbeAllowsEmptyCohort pins the probe's
// missing-row path. Without the ErrNotFound exception, an empty valid store
// reports an open failure instead of an empty collection bundle.
func TestItemsSummarizeEmptyStoreProbeAllowsEmptyCohort(t *testing.T) {
	isolateDemoEnv(t, "0")
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("create empty store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close empty store: %v", err)
	}

	cmd := newItemsSummarizeCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--scope", "tag:unused", "--no-fulltext"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("summarize an empty cohort against an empty store: %v (stdout=%q)", err, out.String())
	}
}

// seedSummarizeScopeStore seeds a cohort collection plus a tagged member and an
// outsider, so the two spellings and the non-collection arms are all reachable.
func seedSummarizeScopeStore(t *testing.T) {
	t.Helper()
	isolateDemoEnv(t, "0")
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	items := []json.RawMessage{
		json.RawMessage(`{"key":"S1","version":1,"data":{"key":"S1","itemType":"journalArticle","title":"Alpha","abstractNote":"A","collections":["COLS"],"tags":[{"tag":"to-read"}]}}`),
		json.RawMessage(`{"key":"S2","version":1,"data":{"key":"S2","itemType":"journalArticle","title":"Beta","abstractNote":"B","collections":["COLS"]}}`),
		json.RawMessage(`{"key":"S3","version":1,"data":{"key":"S3","itemType":"journalArticle","title":"Gamma","abstractNote":"G","tags":[{"tag":"to-read"}]}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func runSummarize(t *testing.T, flags *rootFlags, args ...string) (string, error) {
	t.Helper()
	cmd := newItemsSummarizeCmd(flags)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// --collection lowers to --scope collection:KEY, so both spellings must emit
// the same bundle byte for byte. Anything less means the cohort was assembled
// twice, and the two copies can drift.
func TestItemsSummarizeScopeCollectionMatchesCollectionFlag(t *testing.T) {
	seedSummarizeScopeStore(t)
	flags := &rootFlags{asJSON: true}

	viaFlag, err := runSummarize(t, flags, "--collection", "COLS", "--no-fulltext")
	if err != nil {
		t.Fatalf("--collection: %v", err)
	}
	viaScope, err := runSummarize(t, flags, "--scope", "collection:COLS", "--no-fulltext")
	if err != nil {
		t.Fatalf("--scope collection: %v", err)
	}
	if viaFlag != viaScope {
		t.Fatalf("--collection produced\n%s\n--scope collection: produced\n%s", viaFlag, viaScope)
	}

	var bundle summarizeCollectionBundle
	if err := json.Unmarshal([]byte(viaScope), &bundle); err != nil {
		t.Fatalf("decode bundle %q: %v", viaScope, err)
	}
	if bundle.Scope != "collection:COLS" || bundle.Collection != "COLS" {
		t.Fatalf("bundle scope/collection = %q/%q, want collection:COLS/COLS", bundle.Scope, bundle.Collection)
	}
	keys := make([]string, 0, len(bundle.Items))
	for _, item := range bundle.Items {
		keys = append(keys, item.Key)
	}
	if len(keys) != 2 || keys[0] != "S1" || keys[1] != "S2" {
		t.Fatalf("bundle keys = %v, want [S1 S2] in title order", keys)
	}
}

// A tag cohort has no collection key to report, so it is headed by the
// expression that produced it rather than by an empty collection name.
func TestItemsSummarizeScopeTagCohort(t *testing.T) {
	seedSummarizeScopeStore(t)

	out, err := runSummarize(t, &rootFlags{asJSON: true}, "--scope", "tag:to-read", "--no-fulltext")
	if err != nil {
		t.Fatalf("--scope tag: %v", err)
	}
	var bundle summarizeCollectionBundle
	if err := json.Unmarshal([]byte(out), &bundle); err != nil {
		t.Fatalf("decode bundle %q: %v", out, err)
	}
	if bundle.Scope != "tag:to-read" || bundle.Collection != "" {
		t.Fatalf("bundle scope/collection = %q/%q, want tag:to-read and no collection", bundle.Scope, bundle.Collection)
	}
	keys := make([]string, 0, len(bundle.Items))
	for _, item := range bundle.Items {
		keys = append(keys, item.Key)
	}
	if len(keys) != 2 || keys[0] != "S1" || keys[1] != "S3" {
		t.Fatalf("bundle keys = %v, want [S1 S3]", keys)
	}

	human, err := runSummarize(t, &rootFlags{}, "--scope", "tag:to-read", "--no-fulltext")
	if err != nil {
		t.Fatalf("--scope tag (human): %v", err)
	}
	if !strings.Contains(human, "# Scope `tag:to-read` — 2 item(s)") {
		t.Fatalf("human heading missing the cohort expression:\n%s", human)
	}
}

func TestItemsSummarizeScopeAndCollectionMustAgree(t *testing.T) {
	seedSummarizeScopeStore(t)

	_, err := runSummarize(t, &rootFlags{asJSON: true}, "--scope", "collection:COLS", "--collection", "OTHER")
	if err == nil {
		t.Fatal("disagreeing --scope/--collection was accepted")
	}
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("error = %v (exit %d), want a usage refusal naming the disagreement", err, ExitCode(err))
	}

	if _, err := runSummarize(t, &rootFlags{asJSON: true}, "--scope", "collection:COLS", "--collection", "COLS", "--no-fulltext"); err != nil {
		t.Fatalf("agreeing --scope/--collection was refused: %v", err)
	}
}

func TestBuildItemBundleCapsAfterDroppingEmptyAnnotations(t *testing.T) {
	raw := json.RawMessage(`{"key":"K1","data":{"key":"K1","itemType":"book","title":"B"}}`)
	ann := []json.RawMessage{
		json.RawMessage(`{"data":{"itemType":"annotation","annotationPageLabel":"1"}}`),
		json.RawMessage(`{"data":{"itemType":"annotation","annotationPageLabel":"2"}}`),
		json.RawMessage(`{"data":{"itemType":"annotation","annotationText":"kept","annotationPageLabel":"3"}}`),
	}
	b := buildItemBundle(raw, ann, storedFulltext{}, summarizeOpts{maxAnnotations: 2})
	if len(b.Annotations) != 1 || b.Annotations[0].Text != "kept" || b.Truncated.Annotations {
		t.Fatalf("annotations = %+v, truncated = %+v; want the one highlight, untruncated", b.Annotations, b.Truncated)
	}
}

func seedSummarizeStore(t *testing.T, items []string, fulltext map[string]string) {
	t.Helper()
	isolateDemoEnv(t, "0")
	db, err := store.OpenWithContext(context.Background(), helpersTestDefaultDBPath(t, "zotio"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	raws := []json.RawMessage{}
	for _, item := range items {
		raws = append(raws, json.RawMessage(item))
	}
	if _, _, err := db.UpsertBatch("items", raws); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveSyncState("items", "", len(raws)); err != nil {
		t.Fatal(err)
	}
	for key, payload := range fulltext {
		if _, err := db.UpsertKeyed("fulltext", []string{key}, []json.RawMessage{json.RawMessage(payload)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSummarizeCohortPicksTheSameFulltextAsSingleItem(t *testing.T) {
	seedSummarizeStore(t, []string{
		`{"key":"PAPER234","version":1,"data":{"key":"PAPER234","itemType":"journalArticle","title":"Paper","collections":["FC"]}}`,
		`{"key":"APDF2345","version":1,"data":{"key":"APDF2345","itemType":"attachment","parentItem":"PAPER234","contentType":"application/pdf"}}`,
		`{"key":"ZSNAP234","version":1,"data":{"key":"ZSNAP234","itemType":"attachment","parentItem":"PAPER234","contentType":"text/html"}}`,
		`{"key":"ALONE234","version":1,"data":{"key":"ALONE234","itemType":"attachment","title":"Standalone","contentType":"application/pdf","collections":["FC"]}}`,
		`{"key":"EBKK2345","version":1,"data":{"key":"EBKK2345","itemType":"book","title":"Ebook","collections":["FC"]}}`,
		`{"key":"AEPUB234","version":1,"data":{"key":"AEPUB234","itemType":"attachment","parentItem":"EBKK2345","contentType":"application/epub+zip"}}`,
		`{"key":"ABLANK23","version":1,"data":{"key":"ABLANK23","itemType":"attachment","parentItem":"EBKK2345","contentType":"application/pdf"}}`,
	}, map[string]string{
		"AEPUB234": `{"content":"epub text"}`,
		"ABLANK23": `{"content":" "}`,
		"APDF2345": `{"content":"pdf text"}`,
		"ZSNAP234": `{"content":"snapshot boilerplate"}`,
		"ALONE234": `{"content":"standalone text"}`,
	})
	out, err := runRootCommandOffline(t, "items", "summarize", "--collection", "FC")
	if err != nil {
		t.Fatal(err)
	}
	got := fsDecodeCohortBundle(t, out)
	single, err := runRootCommandOffline(t, "items", "summarize", "EBKK2345")
	if err != nil {
		t.Fatal(err)
	}
	if got["EBKK2345"].Fulltext != "epub text" || !strings.Contains(single, `"epub text"`) {
		t.Fatalf("ebook excerpt = %q (cohort), %s (single); want the EPUB text past the blank PDF", got["EBKK2345"].Fulltext, single)
	}
	if got["PAPER234"].Fulltext != "pdf text" || got["ALONE234"].Fulltext != "standalone text" {
		t.Fatalf("excerpts = %q, %q; want the PDF text and the standalone text", got["PAPER234"].Fulltext, got["ALONE234"].Fulltext)
	}
}

func TestSummarizeOmitsAttachmentsOfTrashedParents(t *testing.T) {
	seedSummarizeStore(t, []string{
		`{"key":"PAPER234","data":{"itemType":"book","deleted":1}}`,
		`{"key":"APDF2345","data":{"itemType":"attachment","parentItem":"PAPER234","contentType":"application/pdf"}}`,
	}, map[string]string{"APDF2345": `{"content":"trashed attachment"}`})
	out, err := runSummarize(t, &rootFlags{asJSON: true}, "APDF2345")
	if ExitCode(err) != 3 || strings.Contains(out, "trashed attachment") {
		t.Fatalf("got %q, %v; want not found", out, err)
	}
}

func TestSummarizeUnreadableFulltextOnlyAffectsSelectedItems(t *testing.T) {
	seedSummarizeStore(t, []string{
		`{"key":"PAPER234","data":{"itemType":"book","collections":["FC"]}}`,
		`{"key":"APDF2345","data":{"itemType":"attachment","parentItem":"PAPER234","contentType":"application/pdf"}}`,
		`{"key":"BARE2345","data":{"itemType":"book"}}`,
		`{"key":"BADK2345","data":{"itemType":"book"}}`,
		`{"key":"BPDF2345","data":{"itemType":"attachment","parentItem":"BADK2345","contentType":"application/pdf"}}`,
	}, map[string]string{"APDF2345": `{"content":"selected text"}`, "BPDF2345": `{"content":["invalid"]}`})
	out, err := runSummarize(t, &rootFlags{asJSON: true}, "--collection", "FC")
	if err != nil || fsDecodeCohortBundle(t, out)["PAPER234"].Fulltext != "selected text" {
		t.Fatalf("unrelated fulltext affected the collection: %s, %v", out, err)
	}
	out, err = runSummarize(t, &rootFlags{asJSON: true}, "BADK2345")
	if ExitCode(err) != 13 || !strings.Contains(out, "BPDF2345") || strings.Contains(out, "no fulltext") {
		t.Fatalf("got %s, %v; want an incomplete summary naming the bad attachment, not a gap", out, err)
	}
	out, err = runSummarize(t, &rootFlags{asJSON: true}, "--scope", "library")
	if ExitCode(err) != 13 || !strings.Contains(out, "BPDF2345 for item BADK2345") {
		t.Fatalf("got %s, %v; want an incomplete cohort naming the bad attachment and owner", out, err)
	}
	items := fsDecodeCohortBundle(t, out)
	if items["PAPER234"].Fulltext != "selected text" ||
		strings.Contains(strings.Join(items["BADK2345"].Gaps, ","), "no fulltext") ||
		!strings.Contains(strings.Join(items["BARE2345"].Gaps, ","), "no fulltext") {
		t.Fatalf("one failed read changed the healthy excerpt or the fulltext gaps: %s", out)
	}
}

func TestSummarizeCohortPreservesExcerptBoundary(t *testing.T) {
	seedSummarizeStore(t, []string{
		`{"key":"PAPER234","data":{"itemType":"journalArticle","title":"Paper","collections":["FC"]}}`,
		`{"key":"APDF2345","data":{"itemType":"attachment","parentItem":"PAPER234","contentType":"application/pdf"}}`,
	}, map[string]string{"APDF2345": `{"content":"  学 é text"}`})
	out, err := runRootCommandOffline(t, "items", "summarize", "--scope", "collection:FC", "--max-chars", "4")
	if err != nil {
		t.Fatal(err)
	}
	got := fsDecodeCohortBundle(t, out)["PAPER234"]
	if got.Fulltext != "学 é " || !got.Truncated.Fulltext {
		t.Fatalf("excerpt = %q, truncated = %t; want the first four runes, including the last space", got.Fulltext, got.Truncated.Fulltext)
	}
}

func TestSummarizeRefusesNegativeBudgets(t *testing.T) {
	seedSummarizeScopeStore(t)
	for _, flag := range []string{"--max-chars", "--max-annotations"} {
		out, err := runSummarize(t, &rootFlags{asJSON: true}, "--collection", "COLS", flag, "-1")
		if ExitCode(err) != 2 || !strings.Contains(err.Error(), flag) || out != "" {
			t.Errorf("%s -1: output %q, err %v; want usage error", flag, out, err)
		}
	}
}

func TestSummarizeMarksPartialIndexTruncated(t *testing.T) {
	for name, payload := range map[string]string{
		"pages": `{"content":"x","indexedPages":100,"totalPages":400}`,
		"chars": `{"content":"x","indexedChars":500000,"totalChars":900000}`,
		"whole": `{"content":"x","indexedPages":2,"totalPages":2}`,
		// A missing indexed count proves no cut.
		"unknown": `{"content":"x","totalPages":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			seedSummarizeStore(t, []string{
				`{"key":"PAPER234","version":1,"data":{"key":"PAPER234","itemType":"journalArticle","title":"Paper","collections":["FC"]}}`,
				`{"key":"APDF2345","version":1,"data":{"key":"APDF2345","itemType":"attachment","parentItem":"PAPER234","contentType":"application/pdf"}}`,
			}, map[string]string{"APDF2345": payload})
			want := name == "pages" || name == "chars"
			out, err := runRootCommandOffline(t, "items", "summarize", "PAPER234")
			if err != nil {
				t.Fatal(err)
			}
			var one summarizeBundle
			if err := json.Unmarshal([]byte(out), &one); err != nil {
				t.Fatal(err)
			}
			out, err = runRootCommandOffline(t, "items", "summarize", "--scope", "collection:FC")
			if err != nil {
				t.Fatal(err)
			}
			cohort := fsDecodeCohortBundle(t, out)["PAPER234"]
			out, err = runRootCommandOffline(t, "items", "summarize", "--scope", "collection:FC", "--focus", "absent")
			if err != nil {
				t.Fatal(err)
			}
			if focus := fsDecodeCohortBundle(t, out)["PAPER234"]; focus.Truncated.Fulltext != want {
				t.Fatalf("truncated = %v (--focus), want %v", focus.Truncated.Fulltext, want)
			}
			if one.Truncated.Fulltext != want || cohort.Truncated.Fulltext != want {
				t.Fatalf("truncated = %v (single), %v (cohort); want %v", one.Truncated.Fulltext, cohort.Truncated.Fulltext, want)
			}
		})
	}
}

func TestSummarizeQuietPrintsNothing(t *testing.T) {
	for name, finish := range map[string]func(*cobra.Command, *rootFlags) error{
		"item": func(cmd *cobra.Command, flags *rootFlags) error {
			return finishItemSummary(cmd, summarizeBundle{Citation: "C"}, flags)
		},
		"cohort": func(cmd *cobra.Command, flags *rootFlags) error {
			return finishCollectionSummary(cmd, summarizeCollectionBundle{Scope: "tag:x"}, flags)
		},
	} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := finish(cmd, &rootFlags{quiet: true}); err != nil || out.Len() != 0 {
			t.Fatalf("%s --quiet: err = %v, output = %q; want none", name, err, out.String())
		}
	}
}

func TestSummarizeEmptyCohortItemsIsArray(t *testing.T) {
	seedSummarizeStore(t, []string{`{"key":"PAPER234","version":1,"data":{"key":"PAPER234","itemType":"book"}}`}, nil)
	out, err := runRootCommandOffline(t, "items", "summarize", "--scope", "tag:absent")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if string(got["items"]) != "[]" {
		t.Fatalf("items = %s, want []", got["items"])
	}
}

func TestItemsSummarizeRefusesKeyWithCohort(t *testing.T) {
	seedSummarizeScopeStore(t)
	for _, cohort := range [][]string{{"--scope", "tag:to-read"}, {"--collection", "COLS"}} {
		_, err := runSummarize(t, &rootFlags{asJSON: true}, append([]string{"ABCD2345", "--no-fulltext"}, cohort...)...)
		if err == nil || ExitCode(err) != 2 {
			t.Errorf("key with %v: error = %v, want a usage error", cohort, err)
		}
	}
}

func TestItemsSummarizeUnknownCollectionMatchesScope(t *testing.T) {
	seedSummarizeScopeStore(t)
	_, scopeErr := runSummarize(t, &rootFlags{asJSON: true}, "--scope", "collection:ZZZZ2345", "--no-fulltext")
	out, err := runSummarize(t, &rootFlags{asJSON: true}, "--collection", "ZZZZ2345", "--no-fulltext")
	if scopeErr == nil || err == nil || ExitCode(err) != ExitCode(scopeErr) {
		t.Fatalf("--collection: error = %v, output %s; --scope: error = %v; want the same refusal", err, out, scopeErr)
	}
}

func TestItemsSummarizeRefusesLiveDataSource(t *testing.T) {
	seedSummarizeScopeStore(t)
	_, err := runSummarize(t, &rootFlags{asJSON: true, dataSource: "live"}, "S1")
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("error = %v, want a usage error", err)
	}
}
