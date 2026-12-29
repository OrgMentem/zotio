// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// content), library-aware classification, and the DOI index build.

package cli

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/store"
)

func writeScanFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

func TestExtractPDFDOI(t *testing.T) {
	dir := t.TempDir()

	// Filename with a slash-encoded DOI (%2F) and no DOI in content.
	if doi, src, err := extractPDFDOI(writeScanFile(t, dir, "10.1234%2Fjournal.2020.5.pdf", "no doi in body")); err != nil || doi != "10.1234/journal.2020.5" || src != "filename" {
		t.Errorf("filename DOI = (%q,%q,%v), want (10.1234/journal.2020.5, filename, nil)", doi, src, err)
	}
	// DOI only in embedded content (filename has none).
	if doi, src, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", "%PDF-1.5\n<rdf>doi:10.5555/abc.def</rdf>")); err != nil || doi != "10.5555/abc.def" || src != "content" {
		t.Errorf("content DOI = (%q,%q,%v), want (10.5555/abc.def, content, nil)", doi, src, err)
	}
	// No DOI anywhere.
	if doi, src, err := extractPDFDOI(writeScanFile(t, dir, "scan001.pdf", "binary-ish bytes, no identifier")); err != nil || doi != "" || src != "none" {
		t.Errorf("no DOI = (%q,%q,%v), want (\"\", none, nil)", doi, src, err)
	}
}

// TestExtractPDFDOIDecodesPercentEncodedFilename covers the papio field report
// of 2026-08-22 round 2, finding 1: a staged filename is percent-encoded, and
// decoding only %2F left "%28" in the string. '%' is outside doiScanRE's
// character class, so the match stopped there and
// "10.47205%2Fjdss.2023%284-ii%2934" was looked up as "10.47205/jdss.2023" -
// a 404 zotio inflicted on itself, while CrossRef answers 200 for the full DOI.
func TestExtractPDFDOIDecodesPercentEncodedFilename(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, file, content, wantDOI, wantSrc string
	}{
		{
			name:    "parenthesised suffix survives decoding",
			file:    "10.47205%2Fjdss.2023%284-ii%2934.pdf",
			wantDOI: "10.47205/jdss.2023(4-ii)34",
			wantSrc: "filename",
		},
		{
			// Parentheses are legal in a DOI suffix, so an already-decoded
			// filename must reach the same result as the encoded one.
			name:    "already decoded is unchanged",
			file:    "10.47205%2Fjdss.2023(4-ii)34.pdf",
			wantDOI: "10.47205/jdss.2023(4-ii)34",
			wantSrc: "filename",
		},
		{
			// A DOI whose suffix ENDS in ')' must keep it. The trailing-closer
			// trim exists for prose like "(see 10.1/x)", so it must only strip
			// a closer that has no opener to match.
			name:    "balanced trailing paren is kept",
			file:    "10.1000%2Fends%28x%29.pdf",
			wantDOI: "10.1000/ends(x)",
			wantSrc: "filename",
		},
		{
			// An invalid escape means the name is not percent-encoded after
			// all; the narrow %2F decoding must still apply rather than
			// leaving the DOI unfindable.
			name:    "invalid escape falls back to slash decoding",
			file:    "10.1000%2Fbad%zz.pdf",
			wantDOI: "10.1000/bad",
			wantSrc: "filename",
		},
		{
			name:    "unencoded filename unaffected",
			file:    "10.1234%2Fjournal.2020.5.pdf",
			wantDOI: "10.1234/journal.2020.5",
			wantSrc: "filename",
		},
		{
			// The prose case the trim was written for: an unbalanced closer
			// belongs to the sentence, not the DOI.
			name:    "unbalanced closer in content still trimmed",
			file:    "prose.pdf",
			content: "as reported (see 10.1000/foo) elsewhere",
			wantDOI: "10.1000/foo",
			wantSrc: "content",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.content
			if content == "" {
				content = "no doi in body"
			}
			doi, src, err := extractPDFDOI(writeScanFile(t, dir, tc.file, content))
			if err != nil {
				t.Fatalf("extractPDFDOI: %v", err)
			}
			if doi != tc.wantDOI || src != tc.wantSrc {
				t.Errorf("= (%q,%q), want (%q,%q)", doi, src, tc.wantDOI, tc.wantSrc)
			}
		})
	}
}

// TestExtractPDFDOIDerivesArxivSelfDOIFromFilename covers the papio field
// report of 2026-08-22 round 2, finding 2: "arxiv-2301.08745.pdf" resolved with
// no identifier and no note. Filename extraction looked for DOIs only, so an
// arXiv ID in the name yielded nothing. Every arXiv paper has a DataCite
// self-DOI (10.48550/arXiv.<id>), so deriving it reuses the whole existing DOI
// pipeline instead of adding a second resolution path.
func TestExtractPDFDOIDerivesArxivSelfDOIFromFilename(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, file, wantDOI string
	}{
		{"hyphen separator", "arxiv-2301.08745.pdf", "10.48550/arXiv.2301.08745"},
		{"the sibling case", "arxiv-2605.10930.pdf", "10.48550/arXiv.2605.10930"},
		{"underscore and mixed case", "arXiv_2301.08745.pdf", "10.48550/arXiv.2301.08745"},
		{"colon separator", "arxiv:2301.08745.pdf", "10.48550/arXiv.2301.08745"},
		{"version suffix dropped", "arxiv-2301.08745v3.pdf", "10.48550/arXiv.2301.08745"},
		{"four-digit sequence", "arxiv-1234.5678.pdf", "10.48550/arXiv.1234.5678"},
		{"old style id", "arxiv-math%2F0309136.pdf", "10.48550/arXiv.math/0309136"},
		// A real DOI in the name is the stronger signal and must win.
		{"explicit doi wins", "10.1234%2Fx.arxiv-2301.08745.pdf", "10.1234/x.arxiv-2301.08745"},
		// Guards against inventing identifiers out of ordinary filenames.
		{"bare number is not an arxiv id", "2301.08745.pdf", ""},
		{"non-id after token", "arxiv-notanid.pdf", ""},
		{"scan filename", "scan001.pdf", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doi, src, err := extractPDFDOI(writeScanFile(t, dir, tc.file, "no identifier in body"))
			if err != nil {
				t.Fatalf("extractPDFDOI: %v", err)
			}
			if doi != tc.wantDOI {
				t.Errorf("doi = %q, want %q", doi, tc.wantDOI)
			}
			wantSrc := "filename"
			if tc.wantDOI == "" {
				wantSrc = "none"
			}
			if src != wantSrc {
				t.Errorf("source = %q, want %q", src, wantSrc)
			}
		})
	}
}

func TestImportScanRegularFileGuidesImportPDF(t *testing.T) {
	path := writeScanFile(t, t.TempDir(), "paper.pdf", "not a complete PDF")
	cmd := newImportScanCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{path})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "zotio import pdf") {
		t.Fatalf("import scan regular-file error = %v, want guidance to zotio import pdf", err)
	}
	if !strings.Contains(err.Error(), "expects a directory") {
		t.Fatalf("import scan regular-file error = %v, want directory guidance", err)
	}
}

func TestImportScanMissingPathPreservesNotFoundError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	cmd := newImportScanCmd(&rootFlags{})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{path})

	err := cmd.Execute()
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import scan missing-path error = %v, want not-found error", err)
	}
}

func TestExtractPDFDOIFromFlateContentStream(t *testing.T) {
	dir := t.TempDir()
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	_, _ = zw.Write([]byte("BT (doi 10.1037/0021-9010.87.4.611) ET"))
	if err := zw.Close(); err != nil {
		t.Fatalf("close compressed stream: %v", err)
	}
	pdf := fmt.Sprintf("%%PDF-1.7\n1 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%EOF\n", compressed.Len(), compressed.Bytes())
	path := writeScanFile(t, dir, "paper.pdf", pdf)
	doi, source, err := extractPDFDOI(path)
	if err != nil || doi != "10.1037/0021-9010.87.4.611" || source != "content" {
		t.Fatalf("flate DOI = (%q,%q,%v), want DOI from content stream", doi, source, err)
	}
}

func TestClassifyPDF(t *testing.T) {
	dir := t.TempDir()
	idx := libraryDOIIndex{byDOI: map[string]libItem{
		"10.1000/dup": {key: "K1", title: "Dup", hasPDF: true},
		"10.2000/att": {key: "K2", title: "Att", hasPDF: false},
	}}
	ctx := context.Background()

	if r, err := classifyPDFWithErr(ctx, writeScanFile(t, dir, "a.pdf", "doi 10.1000/dup here"), idx, nil); err != nil || r.Status != "duplicate" || r.ItemKey != "K1" {
		t.Errorf("duplicate: got result=%+v err=%v", r, err)
	}
	if r, err := classifyPDFWithErr(ctx, writeScanFile(t, dir, "b.pdf", "doi 10.2000/att here"), idx, nil); err != nil || r.Status != "attach_candidate" || r.ItemKey != "K2" {
		t.Errorf("attach_candidate: got result=%+v err=%v", r, err)
	}
	if r, err := classifyPDFWithErr(ctx, writeScanFile(t, dir, "c.pdf", "doi 10.9999/new here"), idx, nil); err != nil || r.Status != "new" || r.DOI != "10.9999/new" {
		t.Errorf("new: got result=%+v err=%v", r, err)
	}
	if r, err := classifyPDFWithErr(ctx, writeScanFile(t, dir, "d.pdf", "nothing useful"), idx, nil); err != nil || r.Status != "unidentified" {
		t.Errorf("unidentified: got result=%+v err=%v", r, err)
	}
}

func TestBuildLibraryDOIIndex(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	items := []json.RawMessage{
		json.RawMessage(`{"key":"I1","data":{"key":"I1","itemType":"journalArticle","title":"A","DOI":"10.1/A"}}`),
		json.RawMessage(`{"key":"I2","data":{"key":"I2","itemType":"journalArticle","title":"B","DOI":"10.2/b"}}`),
		json.RawMessage(`{"key":"I3","data":{"key":"I3","itemType":"book","title":"C"}}`),
		json.RawMessage(`{"key":"I4","data":{"key":"I4","itemType":"film","title":"D","extra":"tex.x: y\nDOI: 10.3/D"}}`),
		// The published article names its preprint; the preprint is an item too.
		json.RawMessage(`{"key":"X2","data":{"key":"X2","itemType":"journalArticle","title":"G","DOI":"10.5/g","extra":"arXiv: 2302.00001"}}`),
		json.RawMessage(`{"key":"AT3","data":{"key":"AT3","itemType":"attachment","parentItem":"X2","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"X3","data":{"key":"X3","itemType":"preprint","title":"G","DOI":"10.48550/arXiv.2302.00001"}}`),
		json.RawMessage(`{"key":"X1","data":{"key":"X1","itemType":"preprint","title":"E","archiveID":"arXiv:2301.08745","extra":"arXiv: 2301.08745"}}`),
		// Two items for one work: the one with the PDF stands for it.
		json.RawMessage(`{"key":"P1","data":{"key":"P1","itemType":"journalArticle","title":"F","DOI":"10.4/f","dateModified":"2026-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"P2","data":{"key":"P2","itemType":"journalArticle","title":"F","DOI":"10.4/F","dateModified":"2020-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"P0","data":{"key":"P0","itemType":"journalArticle","title":"F","DOI":"10.4/f","dateModified":"2019-01-01T00:00:00Z"}}`),
		json.RawMessage(`{"key":"AT2","data":{"key":"AT2","itemType":"attachment","parentItem":"P2","contentType":"application/pdf"}}`),
		json.RawMessage(`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"I1","contentType":"application/pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}

	idx, err := buildLibraryDOIIndex(context.Background(), db)
	if err != nil {
		t.Fatalf("buildLibraryDOIIndex: %v", err)
	}
	if li := idx.byDOI["10.48550/arxiv.2301.08745"]; li.key != "X1" {
		t.Errorf("arXiv entry = %+v, want key X1", li)
	}
	if li := idx.byDOI["10.4/f"]; li.key != "P2" || !li.hasPDF {
		t.Errorf("shared DOI entry = %+v, want P2, which has the PDF", li)
	}
	if li := idx.byDOI["10.48550/arxiv.2302.00001"]; li.key != "X3" {
		t.Errorf("preprint DOI entry = %+v, want X3, which holds it", li)
	}
	if len(idx.byDOI) != 7 {
		t.Errorf("indexed %d DOIs, want 7 (%v)", len(idx.byDOI), idx.byDOI)
	}
	// A type without a DOI field keeps its DOI in Extra.
	if li := idx.byDOI["10.3/d"]; li.key != "I4" {
		t.Errorf("Extra DOI entry = %+v, want key I4", li)
	}
	// Case-insensitive key; I1 has a PDF attachment.
	if li, ok := idx.byDOI["10.1/a"]; !ok || li.key != "I1" || !li.hasPDF {
		t.Errorf("I1 entry = %+v (ok=%v), want key I1 hasPDF true", li, ok)
	}
	if li := idx.byDOI["10.2/b"]; li.hasPDF {
		t.Errorf("I2 should have no PDF, got hasPDF true")
	}
}

func TestItemsWithPDFSetExcludesTrashedAttachments(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.Upsert("items", "I1", json.RawMessage(`{"key":"I1","data":{"key":"I1","itemType":"journalArticle","title":"Live parent","DOI":"10.1/live"}}`)); err != nil {
		t.Fatalf("seed live parent: %v", err)
	}
	if err := db.Upsert("items-trash", "ATT", json.RawMessage(`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"I1","contentType":"application/pdf"}}`)); err != nil {
		t.Fatalf("seed trashed attachment: %v", err)
	}

	withPDF, _, err := itemsWithPDFSet(context.Background(), db)
	if err != nil {
		t.Fatalf("itemsWithPDFSet: %v", err)
	}
	if withPDF["I1"] {
		t.Errorf("trashed attachment marked I1 as having a PDF: %v", withPDF)
	}
}

func TestExtractPDFDOIReadError(t *testing.T) {
	if _, _, err := extractPDFDOI(t.TempDir()); err == nil {
		t.Fatal("extractPDFDOI directory error = nil, want read error")
	}
}

func TestItemsWithPDFSetPropagatesReadError(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, _, err := itemsWithPDFSet(context.Background(), db); err == nil {
		t.Fatal("itemsWithPDFSet error = nil, want closed-store read error")
	}
}

func TestImportScanUnreadablePDFProducesWarning(t *testing.T) {
	isolateDemoEnv(t, "0")
	dbPath := helpersTestDefaultDBPath(t, "zotio")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatalf("mkdir db dir: %v", err)
	}
	db, err := store.OpenWithContext(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SaveSyncState("items", "", 0); err != nil {
		t.Fatalf("save completed empty items sync: %v", err)
	}

	dir := t.TempDir()
	broken := filepath.Join(dir, "unreadable.pdf")
	if err := os.Symlink(filepath.Join(dir, "missing.pdf"), broken); err != nil {
		t.Fatalf("create broken symlink: %v", err)
	}
	cmd := newImportScanCmd(&rootFlags{asJSON: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{dir})
	err = cmd.Execute()
	if ExitCode(err) != 13 {
		t.Fatalf("ExitCode(%v) = %d, want 13", err, ExitCode(err))
	}
	var report scanReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode report %q: %v", out.String(), err)
	}
	if len(report.Results) != 0 || len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], broken) || !strings.Contains(report.Warnings[0], "opening") {
		t.Fatalf("report = %+v, want no result and path-qualified read warning", report)
	}
	if errOut.Len() != 0 {
		t.Fatalf("JSON stderr = %q, want no warnings outside result", errOut.String())
	}

	humanCmd := newImportScanCmd(&rootFlags{})
	humanCmd.SilenceErrors, humanCmd.SilenceUsage = true, true
	var humanOut, humanErr bytes.Buffer
	humanCmd.SetOut(&humanOut)
	humanCmd.SetErr(&humanErr)
	humanCmd.SetArgs([]string{dir})
	err = humanCmd.Execute()
	if ExitCode(err) != 13 {
		t.Fatalf("human ExitCode(%v) = %d, want 13", err, ExitCode(err))
	}
	if !strings.Contains(humanOut.String(), "Scanned 1 PDF(s)") || !strings.Contains(humanErr.String(), broken) || !strings.Contains(humanErr.String(), "warning: reading PDF") {
		t.Fatalf("human output=%q stderr=%q, want scan report and path-qualified warning", humanOut.String(), humanErr.String())
	}
}

func TestInflatePDFStreamClosesReaders(t *testing.T) {
	origZlib := inflateZlibReader
	origFlate := inflateFlateReader
	defer func() {
		inflateZlibReader = origZlib
		inflateFlateReader = origFlate
	}()

	var zlibConstructed, zlibClosed, flateConstructed, flateClosed int
	inflateZlibReader = func(r io.Reader) (io.ReadCloser, error) {
		rc, err := origZlib(r)
		if err != nil {
			return nil, err
		}
		zlibConstructed++
		wrapped := rc
		return closeCounting(wrapped, &zlibClosed), nil
	}
	inflateFlateReader = func(r io.Reader) io.ReadCloser {
		flateConstructed++
		wrapped := origFlate(r)
		return closeCounting(wrapped, &flateClosed)
	}
	resetCounts := func() {
		zlibConstructed, zlibClosed, flateConstructed, flateClosed = 0, 0, 0, 0
	}
	assertAllClosed := func() {
		t.Helper()
		if zlibConstructed != zlibClosed {
			t.Fatalf("zlib reader leak: constructed %d, closed %d", zlibConstructed, zlibClosed)
		}
		if flateConstructed != flateClosed {
			t.Fatalf("flate reader leak: constructed %d, closed %d (expected every constructed decompressor to be closed exactly once, including on early-return)", flateConstructed, flateClosed)
		}
	}

	// Case 1: valid zlib payload must decompress correctly and not leak flate.
	// The original bug eagerly constructed both readers and returned on the first
	// success without closing the remaining flate reader; this case catches that.
	var buf bytes.Buffer
	zw := zlib.NewWriter(&buf)
	plain := []byte("hello from zlib stream for inflatePDFStream hygiene check")
	if _, err := zw.Write(plain); err != nil {
		t.Fatalf("zlib write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zlib close: %v", err)
	}
	out := inflatePDFStream(buf.Bytes())
	if string(out) != string(plain) {
		t.Fatalf("inflate zlib = %q, want %q", string(out), string(plain))
	}
	if zlibConstructed != 1 || zlibClosed != 1 {
		t.Fatalf("zlib constructed=%d closed=%d, want 1 1", zlibConstructed, zlibClosed)
	}
	assertAllClosed()
	if flateConstructed != 0 {
		t.Fatalf("flate should not be constructed when zlib succeeds (fixed path); got constructed=%d — eager pre-allocation would leak it", flateConstructed)
	}

	// Case 2: raw flate payload — zlib construction should fail or be closed,
	// flate must be constructed and closed exactly once and bytes must match.
	resetCounts()
	var buf2 bytes.Buffer
	fw, err := flate.NewWriter(&buf2, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate NewWriter: %v", err)
	}
	plain2 := []byte("hello from raw flate stream for inflatePDFStream check")
	if _, err := fw.Write(plain2); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	out2 := inflatePDFStream(buf2.Bytes())
	if string(out2) != string(plain2) {
		t.Fatalf("inflate flate = %q, want %q", string(out2), string(plain2))
	}
	assertAllClosed()
	if flateConstructed != 1 || flateClosed != 1 {
		t.Fatalf("flate constructed=%d closed=%d, want 1 1", flateConstructed, flateClosed)
	}

	// Case 3: non-compressed bytes must fall through and still close flate.
	resetCounts()
	if got := inflatePDFStream([]byte("not compressed at all")); got != nil {
		t.Fatalf("inflate non-compressed = %q, want nil", string(got))
	}
	assertAllClosed()
	if flateConstructed != 1 || flateClosed != 1 {
		t.Fatalf("flate constructed=%d closed=%d on invalid data, want 1 1", flateConstructed, flateClosed)
	}
}

func closeCounting(rc io.ReadCloser, ctr *int) io.ReadCloser {
	return &scanCountingCloser{ReadCloser: rc, count: ctr}
}

type scanCountingCloser struct {
	io.ReadCloser
	count *int
}

func (c *scanCountingCloser) Close() error {
	*c.count++
	return c.ReadCloser.Close()
}

// flatePDF wraps each content in its own FlateDecode stream, after an
// uncompressed prefix (annotations, Info dictionary) and before a suffix
// (an XMP packet near the trailer).
func flatePDF(t *testing.T, prefix string, contents []string, suffix string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("%PDF-1.7\n" + prefix + "\n")
	for i, content := range contents {
		var compressed bytes.Buffer
		zw := zlib.NewWriter(&compressed)
		_, _ = zw.Write([]byte(content))
		if err := zw.Close(); err != nil {
			t.Fatalf("compress stream: %v", err)
		}
		fmt.Fprintf(&b, "%d 0 obj\n<< /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n", i+1, compressed.Len(), compressed.Bytes())
	}
	b.WriteString(suffix + "\n%%EOF\n")
	return b.String()
}

// A scholarly PDF carries its own DOI and one per linked reference. The
// 2026-12-06 Downloads import took the first DOI in the bytes, which was a
// cited work's link annotation, a landing-page URL, or a string with the
// content-stream operator still attached.
func TestExtractPDFDOIPrefersTheArticlesOwnDOI(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, file, pdf, want string
	}{
		{
			// ScienceDirect: reference links precede the XMP packet.
			name: "xmp prism:doi beats a reference link annotation",
			file: "1-s2.0-S0028393215300658-main.pdf",
			pdf: flatePDF(t,
				"<< /Type /Annot /Subtype /Link /A << /S /URI /URI (https://doi.org/10.1016/j.jneumeth.2003.10.009) >> >>",
				[]string{"BT (Delorme and Makeig, 2004. EEGLAB 10.1016/j.jneumeth.2003.10.009) Tj ET"},
				"<x:xmpmeta><prism:doi>10.1016/j.neuropsychologia.2015.06.017</prism:doi></x:xmpmeta>"),
			want: "10.1016/j.neuropsychologia.2015.06.017",
		},
		{
			name: "info dictionary doi beats a bare reference",
			file: "paper.pdf",
			pdf:  flatePDF(t, "", []string{"BT (Smith 2010 10.1000/cited.ref) Tj ET"}, "<< /Title (X) /doi (10.1000/own.article) >>"),
			want: "10.1000/own.article",
		},
		{
			// PMC author manuscript: a Wiley "/full" reference link, and the
			// article's own DOI printed on page 1.
			name: "labelled first-page doi beats a landing-page link",
			file: "nihms583262.pdf",
			pdf: flatePDF(t,
				"<< /A << /S /URI /URI (http://onlinelibrary.wiley.com/doi/10.1002/cpp.1776/full) >> >>",
				[]string{"BT (Clin Psychol Rev. 2013; 33\\(8\\). doi:10.1016/j.cpr.2013.09.002) Tj ET"},
				""),
			want: "10.1016/j.cpr.2013.09.002",
		},
		{
			name: "content-stream operator is not part of the doi",
			file: "sheldon-krieger-2007.pdf",
			pdf:  flatePDF(t, "", []string{"BT /F1 9 Tf (10.1177/0146167207301014)Tj ET"}, ""),
			want: "10.1177/0146167207301014",
		},
		{
			// Cochrane: kerning splits the DOI across TJ strings.
			name: "doi split across a TJ array is joined",
			file: "CD013850.pdf",
			pdf:  flatePDF(t, "", []string{"BT [(DOI: 10.1002/14651858.CD0)-20(13850.pub2.)]TJ ET"}, ""),
			want: "10.1002/14651858.CD013850.pub2",
		},
		{
			// A parenthesis is escaped inside a PDF string.
			name: "escaped parentheses in the info doi",
			file: "lancet.pdf",
			pdf:  flatePDF(t, "", []string{"BT (No identifier here) Tj ET"}, `<< /doi (10.1016/S0140-6736\(20\)30183-5) >>`),
			want: "10.1016/S0140-6736(20)30183-5",
		},
		{
			// A working paper without a DOI is not the first work it cites.
			name: "labelled dois of the reference list",
			file: "preprint.pdf",
			pdf: flatePDF(t, "", []string{
				"BT (A working paper) Tj ET",
				"BT [(R)-20(EFERENCES)]TJ T* (LeCun. Deep learning. doi:10.1038/nature14539) Tj ET",
				"BT (More work. https://doi.org/10.1038/s41586-020-2649-2) Tj ET",
			}, ""),
		},
		{
			name: "uncompressed reference list",
			file: "plain.pdf",
			pdf:  "%PDF-1.4\n1 0 obj\n<< >>\nstream\nBT (7. References and Notes) Tj T* (doi:10.1038/nature14539) Tj ET\nendstream\nendobj\n%%EOF\n",
		},
		{
			name: "own bare doi beats a labelled reference",
			file: "own.pdf",
			pdf: flatePDF(t, "", []string{
				"BT (Journal 1, 2020. 10.5555/own.article) Tj ET",
				"BT (References) Tj T* (doi:10.1038/nature14539) Tj ET",
			}, ""),
			want: "10.5555/own.article",
		},
		{
			name: "several linked dois name no article",
			file: "links.pdf",
			pdf: flatePDF(t,
				"<< /A << /S /URI /URI (https://doi.org/10.1038/nature14539) >> >>\n<< /A << /S /URI /URI (https://doi.org/10.1000/other) >> >>",
				[]string{"BT (A working paper) Tj ET"}, ""),
		},
		{
			name: "one linked doi beside a reference list",
			file: "link.pdf",
			pdf: flatePDF(t,
				"<< /A << /S /URI /URI (https://doi.org/10.1038/nature14539) >> >>",
				[]string{"BT (References) Tj T* (LeCun. Deep learning.) Tj ET"}, ""),
		},
		{
			name: "springer legacy filename",
			file: "BF03392100.pdf",
			pdf:  "no identifier in body",
			want: "10.1007/BF03392100",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doi, _, err := extractPDFDOI(writeScanFile(t, dir, tc.file, tc.pdf))
			if err != nil {
				t.Fatalf("extractPDFDOI: %v", err)
			}
			if doi != tc.want {
				t.Fatalf("doi = %q, want %q", doi, tc.want)
			}
		})
	}
}

func TestCleanDOICandidate(t *testing.T) {
	for raw, want := range map[string]string{
		"10.1177/0146167207301014)Tj":     "10.1177/0146167207301014",
		"10.1000/ends(x)":                 "10.1000/ends(x)",
		"10.1002/14651858.CD013850.pub2.": "10.1002/14651858.CD013850.pub2",
		// Outside a link URL, a path-like ending is part of the DOI.
		"10.1234/record/pdf": "10.1234/record/pdf",
	} {
		if got := cleanDOICandidate(raw); got != want {
			t.Errorf("cleanDOICandidate(%q) = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{
		"10.1002/cpp.1776/full":      "10.1002/cpp.1776",
		"10.1002/cpp.1776/abstract":  "10.1002/cpp.1776",
		"10.1111/j.1467-9280.x/epdf": "10.1111/j.1467-9280.x",
		"10.1234/full":               "10.1234/full",
	} {
		if got := trimDOIURLSuffix(raw); got != want {
			t.Errorf("trimDOIURLSuffix(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A reference link's doi.org URL is a link, not labelled page text, even when
// page text sits uncompressed in the same file; and a DOI from a filename keeps
// a path-like ending.
func TestExtractPDFDOIRanksUncompressedPageTextAboveLaterReferenceLinks(t *testing.T) {
	dir := t.TempDir()
	pdf := "%PDF-1.4\n1 0 obj\n<< /Length 60 >>\nstream\nBT (Journal 12, 2019. 10.5555/own.article) Tj ET\nendstream\nendobj\n" +
		"2 0 obj\n<< /Type /Annot /A << /S /URI /URI (https://doi.org/10.9999/cited.work) >> >>\nendobj\n%%EOF\n"
	if doi, _, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", pdf)); err != nil || doi != "10.5555/own.article" {
		t.Fatalf("doi = %q, err = %v; want the page DOI over the reference link", doi, err)
	}
	if doi, _, err := extractPDFDOI(writeScanFile(t, dir, "10.1234%2Frecord%2Fpdf.pdf", "no body")); err != nil || doi != "10.1234/record/pdf" {
		t.Fatalf("filename doi = %q, err = %v; want 10.1234/record/pdf", doi, err)
	}
}

// Stream framing and link handling that decide which DOI is the article's.
func TestExtractPDFDOIStreamFramingAndLinks(t *testing.T) {
	dir := t.TempDir()
	deflate := func(s string) string {
		var b bytes.Buffer
		zw := zlib.NewWriter(&b)
		_, _ = zw.Write([]byte(s))
		_ = zw.Close()
		return b.String()
	}
	page := "BT (Article 10.5555/own.article) Tj ET"
	for _, tc := range []struct{ name, pdf, want string }{
		{
			// The cited DOI ends in "Tj", which must not make an object
			// stream's /URI string read as page text.
			name: "link inside an object stream stays a link",
			pdf: fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Type /ObjStm /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
				deflate("<< /A << /S /URI /URI (https://doi.org/10.1000/citedTj) >> >>"), deflate(page)),
			want: "10.5555/own.article",
		},
		{
			name: "comment between the dictionary and stream",
			pdf:  fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Filter /FlateDecode >>\n%% a comment\nstream\n%s\nendstream\nendobj\n%%%%EOF\n", deflate("BT (DOI: 10.5555/after.comment) Tj ET")),
			want: "10.5555/after.comment",
		},
		{
			// The word "endstream" inside a text string must not end the
			// payload before the DOI.
			name: "declared length beats an endstream inside the payload",
			pdf: func() string {
				body := "BT (see endstream here) Tj (DOI: 10.5555/past.the.word) Tj ET"
				return fmt.Sprintf("%%PDF-1.4\n1 0 obj\n<< /Length %d >>\nstream\n%s\nendstream\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
					len(body), body, deflate("BT (References. DOI: 10.9999/cited) Tj ET"))
			}(),
			want: "10.5555/past.the.word",
		},
		{
			name: "resolver link keeps a path-like DOI whole",
			pdf:  "%PDF-1.4\n<< /A << /S /URI /URI (https://doi.org/10.1234/record/pdf) >> >>\n%%EOF\n",
			want: "10.1234/record/pdf",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doi, _, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", tc.pdf))
			if err != nil || doi != tc.want {
				t.Fatalf("doi = %q, err = %v; want %q", doi, err, tc.want)
			}
		})
	}
}

func TestExtractPDFDOIStreamEdgeCases(t *testing.T) {
	dir := t.TempDir()
	deflate := func(s string) string {
		var b bytes.Buffer
		zw := zlib.NewWriter(&b)
		_, _ = zw.Write([]byte(s))
		_ = zw.Close()
		return b.String()
	}
	for _, tc := range []struct{ name, pdf, want string }{
		{
			// "stream" inside a comment is not a keyword; taking it would
			// swallow the next object's real stream.
			name: "stream word in a comment",
			pdf: fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Type /Catalog >>\n%% no stream here\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
				deflate("BT (DOI: 10.5555/real.stream) Tj ET")),
			want: "10.5555/real.stream",
		},
		{
			name: "length near the int limit does not panic",
			pdf:  "%PDF-1.4\n1 0 obj\n<< /Length 9223372036854775807 >>\nstream\nBT (DOI: 10.5555/huge.length) Tj ET\nendstream\nendobj\n%%EOF\n",
			want: "10.5555/huge.length",
		},
		{
			// A page's text object can open in one /Contents stream and
			// continue in the next.
			name: "split TJ in a stream without BT",
			pdf: fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
				deflate("BT /F1 9 Tf"), deflate("[(DOI: 10.1002/14651858.CD0)-20(13850.pub2)]TJ ET")),
			want: "10.1002/14651858.CD013850.pub2",
		},
		{
			name: "resolver link with a port keeps the DOI whole",
			pdf:  "%PDF-1.4\n<< /A << /S /URI /URI (https://doi.org:443/10.1234/record/pdf) >> >>\n%%EOF\n",
			want: "10.1234/record/pdf",
		},
		{
			// NUL is PDF whitespace.
			name: "NUL between the dictionary and stream",
			pdf:  fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Filter /FlateDecode >>\x00stream\n%s\nendstream\nendobj\n%%%%EOF\n", deflate("BT (DOI: 10.5555/after.nul) Tj ET")),
			want: "10.5555/after.nul",
		},
		{
			name: "percent inside a dictionary string is not a comment",
			pdf:  fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Title (50%% off) /Filter /FlateDecode >> stream\n%s\nendstream\nendobj\n%%%%EOF\n", deflate("BT (DOI: 10.5555/percent.title) Tj ET")),
			want: "10.5555/percent.title",
		},
		{
			name: "comment ending in >> does not open a stream",
			pdf: fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Type /Catalog >>\n%% see << x >> stream\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
				deflate("BT (DOI: 10.5555/real.one) Tj ET")),
			want: "10.5555/real.one",
		},
		{
			// An object stream named with a #-escape still holds a link,
			// not page text, even when the cited DOI ends in "Tj".
			name: "escaped ObjStm name with a DOI ending in Tj",
			pdf: fmt.Sprintf("%%PDF-1.5\n1 0 obj\n<< /Type /ObjSt#6D /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n2 0 obj\n<< /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n%%%%EOF\n",
				deflate("<< /A << /S /URI /URI (https://doi.org/10.1000/citedTj) >> >>"), deflate("BT (Article 10.5555/own.article) Tj ET")),
			want: "10.5555/own.article",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doi, _, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", tc.pdf))
			if err != nil || doi != tc.want {
				t.Fatalf("doi = %q, err = %v; want %q", doi, err, tc.want)
			}
		})
	}
}

// pagedPDF builds a PDF whose objects appear in the given order. Object 1 is
// the catalog; streams are Flate-compressed.
func pagedPDF(t *testing.T, objects ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("%PDF-1.5\n")
	for _, object := range objects {
		number, body, _ := strings.Cut(object, " ")
		dict, content, isStream := strings.Cut(body, "|")
		if !isStream {
			fmt.Fprintf(&b, "%s 0 obj\n%s\nendobj\n", number, body)
			continue
		}
		var compressed bytes.Buffer
		zw := zlib.NewWriter(&compressed)
		_, _ = zw.Write([]byte(content))
		if err := zw.Close(); err != nil {
			t.Fatalf("compress stream: %v", err)
		}
		fmt.Fprintf(&b, "%s 0 obj\n<< %s /Length %d /Filter /FlateDecode >>\nstream\n%s\nendstream\nendobj\n", number, dict, compressed.Len(), compressed.Bytes())
	}
	b.WriteString("trailer\n<< /Root 1 0 R >>\n%%EOF\n")
	return b.String()
}

// The paper's own DOI stands on its first page, wherever that page is in the
// file, and a readable first page without a DOI settles that there is none.
func TestExtractPDFDOIReadsTheFirstPage(t *testing.T) {
	dir := t.TempDir()
	prose := "(" + strings.Repeat("words of running text ", 12) + ") Tj "
	references := "7 |BT (References) Tj T* (doi:10.1038/nature14539) Tj T* (doi:10.1000/other) Tj ET"
	moreReferences := "8 |BT (doi:10.1000/more) Tj ET"
	tree := []string{"1 << /Type /Catalog /Pages 2 0 R >>", "2 << /Type /Pages /Kids [3 0 R 4 0 R 5 0 R] /Count 3 >>",
		"3 << /Type /Page /Parent 2 0 R /Contents 6 0 R /Annots [9 0 R 10 0 R] >>", "4 << /Type /Page /Contents 7 0 R >>", "5 << /Type /Page /Contents [8 0 R] >>"}
	citedLink := "9 << /Subtype /Link /A << /S /URI /URI (https://doi.org/10.1038/nature14539) >> >>"
	file := func(objects ...string) string { return pagedPDF(t, append(objects, tree...)...) }
	for _, tc := range []struct{ name, pdf, want string }{
		{name: "first page last in the file", pdf: file(references, moreReferences, "6 |BT "+prose+"(doi:10.5555/own.article) Tj ET"), want: "10.5555/own.article"},
		{name: "bare doi on the first page", pdf: file(references, "6 |BT (Journal 1, 2020. 10.5555/own.article) Tj "+prose+"ET"), want: "10.5555/own.article"},
		{name: "no doi on a readable first page", pdf: file("6 |BT "+prose+"ET", moreReferences, references, citedLink)},
		{name: "crossmark link names the article", pdf: file("6 |BT "+prose+"ET", references, citedLink, "10 << /A << /S /URI /URI (http://crossmark.crossref.org/dialog/?doi=10.5555/own.article&domain=pdf) >> >>"), want: "10.5555/own.article"},
		{name: "single link beside unreadable text", pdf: file("6 |BT <0012003400560078> Tj ET", references, "10 << /A 11 0 R >>", "11 << /S /URI /URI (https://doi.org/10.5555/own.article) >>"), want: "10.5555/own.article"},
		{name: "info dictionary in an object stream", pdf: file("6 |BT "+prose+"ET", "20 /Type /ObjStm /N 2 /First 11|30 0 31 40 << /Title (Untitled) /Author (A)         >><< /Subject (J. Things, 12 \\(2020\\) 1-9. doi:10.5555/own.article) >>"), want: "10.5555/own.article"},
		{name: "wiley article doi, not the journal's", pdf: file("6 |BT "+prose+"ET", `30 << /WPS-JOURNALDOI (10.1002/\(ISSN\)1099-1379) /WPS-ARTICLEDOI (10.1002/job.1) >>`), want: "10.1002/job.1"},
		{name: "journal doi alone", pdf: file("6 |BT "+prose+"ET", `30 << /WPS-JOURNALDOI (10.1002/\(ISSN\)1099-1379) >>`)},
		{name: "running text that ends on literature", pdf: file("6 |BT (We review the) Tj T* (literature.) Tj T* (references) Tj T* " + prose + "T* (doi:10.5555/own.article) Tj ET"), want: "10.5555/own.article"},
		{name: "references on the first page", pdf: file("6 |BT " + prose + "T* (REFERENCES) Tj T* (doi:10.1038/nature14539) Tj ET")},
		{name: "font changes at the slash", pdf: file(references, "6 |BT "+prose+"[(890; doi:)]TJ [(10.5555)]TJ/F2 8 Tf 59 0 Td [(/)]TJ/F1 8 Tf 2 0 Td [(own.article)]TJ 9 0 Td [(www)92(.example.com)]TJ ET"), want: "10.5555/own.article"},
		{name: "sparse title page", pdf: file("6 |BT (A Study of Many Interesting Things) Tj T* (Jane Author, University) Tj ET", "7 |BT "+prose+"(see doi:10.1038/nature14539) Tj ET", moreReferences)},
		{name: "link that is not the only one", pdf: file("6 |BT <0012003400560078> Tj ET", references, "10 << /A 11 0 R >>", "11 << /S /URI /URI (https://doi.org/10.1038/nature14539) >>", "12 << /S /URI /URI (https://doi.org/10.1000/other) >>")},
		{name: "small capitals heading", pdf: file("6 |BT " + prose + "ET BT /F1 12 Tf (R) Tj /F1 9 Tf (EFERENCES) Tj ET BT (doi:10.1038/nature14539) Tj ET")},
		{name: "annotation text named contents", pdf: file(references, "6 |BT "+prose+"(doi:10.5555/own.article) Tj ET", "3 << /Annots [ << /Contents (note) >> ] /Contents 6 0 R >>"), want: "10.5555/own.article"},
		{name: "crossmark links of several articles", pdf: file("6 |BT "+prose+"(doi:10.5555/thesis) Tj ET", "10 << /A << /S /URI /URI (http://crossmark.crossref.org/dialog/?doi=10.1000/a) >> >>", "11 << /A << /S /URI /URI (http://crossmark.crossref.org/dialog/?doi=10.1000/b) >> >>"), want: "10.5555/thesis"},
		{name: "octal escapes in the info doi", pdf: file("6 |BT "+prose+"ET", `30 << /doi (10.1016/S0140-6736\05020\05130183-5) >>`), want: "10.1016/S0140-6736(20)30183-5"},
		{name: "octal escapes on the page", pdf: file("6 |BT " + prose + `(doi:10.1016/S0140-6736\05020\05130183-5) Tj ET`), want: "10.1016/S0140-6736(20)30183-5"},
		{name: "sici", pdf: file("6 |BT " + prose + `(doi:10.1002/\(SICI\)1097-0258\(19980815/30\)17:15/16<1661::AID-SIM968>3.0.CO;2-2) Tj ET`), want: "10.1002/(SICI)1097-0258(19980815/30)17:15/16<1661::AID-SIM968>3.0.CO;2-2"},
		{name: "sici with a hash check character", pdf: file("6 |BT " + prose + `(doi:10.1002/\(sici\)1097-0258\(19980815/30\)17:15/16<1661::aid-sim968>3.0.co;2-#) Tj ET`), want: "10.1002/(sici)1097-0258(19980815/30)17:15/16<1661::aid-sim968>3.0.co;2-#"},
		{name: "sici cut after its brackets", pdf: file("6 |BT " + prose + `(doi:10.1002/\(SICI\)1097-0258\(19980815/30\)17:15/16<1661::AID-SIM968>3.0.) Tj T* (CO;2-2) Tj ET`)},
		{name: "old ams doi with brackets", pdf: file("6 |BT " + prose + `(doi:10.1175/1520-0469\(1963\)020<0130:DNF>2.0.CO;2) Tj ET`)},
		{name: "old ams doi in xmp", pdf: "<prism:doi>10.1175/1520-0469(1963)020&lt;0130:DNF&gt;2.0.CO;2</prism:doi>"},
		{name: "old ams doi in a link", pdf: file("6 |BT <00> Tj ET", "10 << /A << /S /URI /URI (https://doi.org/10.1175/1520-0469(1963)020%3C0130:DNF%3E2.0.CO;2) >> >>")},
		{name: "sici cut at the line end", pdf: file("6 |BT " + prose + `(doi:10.1002/\(SICI\)1097-0258\(19980815/30\)17:15/16) Tj ET`)},
		{name: "page content redefined in an object stream", pdf: pagedPDF(t, append(tree, "6 null", "9 /Type /ObjStm /N 1 /First 4|6 0 "+strings.Repeat(" ", 100_000))...)},
		{name: "page tree that loops", pdf: pagedPDF(t, "1 << /Pages 2 0 R >>", "2 << /Kids [2 0 R] >>", "6 |BT (doi:10.5555/own.article) Tj ET"), want: "10.5555/own.article"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doi, _, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", tc.pdf))
			if err != nil || doi != tc.want {
				t.Fatalf("doi = %q, err = %v; want %q", doi, err, tc.want)
			}
		})
	}
}

// Small files built to expand: each must end quickly and find nothing.
func TestExtractPDFDOIBoundsHostileFiles(t *testing.T) {
	dir := t.TempDir()
	var overlap, chain strings.Builder
	for i := range 40_000 {
		fmt.Fprintf(&overlap, "%d %d ", i+100, i%2)
	}
	first := overlap.Len()
	overlap.WriteString(strings.Repeat("10.", 200_000))
	var chainHeader strings.Builder
	for i := range 60_000 {
		fmt.Fprintf(&chainHeader, "%d %d ", i+100, chain.Len())
		fmt.Fprintf(&chain, "<</Kids [%d 0 R]>> ", i+101)
	}
	var bare strings.Builder
	for i := range 60_000 {
		fmt.Fprintf(&bare, "%d 0 obj\n", i+100)
	}
	text := strings.Repeat("(some words here) Tj ", 40_000)
	var metadata, annotations, nodes, nodesHeader, annotationsHeader strings.Builder
	for i := range 60_000 {
		fmt.Fprintf(&metadata, "%d 0 obj <</Type/Metadata>>stream\n", i+1)
	}
	for i := range 10_000 {
		fmt.Fprintf(&nodesHeader, "%d %d ", i+100, nodes.Len())
		nodes.WriteString("<</Kids 50 0 R>> ")
	}
	var kidList strings.Builder
	for i := range 10_000 {
		fmt.Fprintf(&kidList, "%d 0 R ", i+100)
	}
	kids := "[" + kidList.String() + "]"
	for i := range 2_000 {
		fmt.Fprintf(&annotationsHeader, "%d %d ", i+100, annotations.Len())
		annotations.WriteString("<</A 50 0 R>> ")
	}
	var dois []string
	for i := range 8 {
		dois = append(dois, fmt.Sprintf("%d |%s", i+1, strings.Repeat("x 10.1234/( ", 100_000)))
	}
	annots := ""
	for i := range 2_000 {
		annots += fmt.Sprintf("%d 0 R ", i+100)
	}
	big := "50 << /S /URI /Note (" + strings.Repeat("x", 1<<20) + ") >>"
	for name, pdf := range map[string]string{
		"overlapping packed objects":     pagedPDF(t, fmt.Sprintf("9 /Type /ObjStm /N 40000 /First %d|%s", first, overlap.String())),
		"deep page tree":                 pagedPDF(t, "1 << /Pages 100 0 R >>", fmt.Sprintf("9 /Type /ObjStm /N 60000 /First %d|%s", chainHeader.Len(), chainHeader.String()+chain.String())),
		"objects without an end":         "%PDF-1.4\n" + bare.String(),
		"stream keywords in a row":       "%PDF-1.4\n" + strings.Repeat("stream", 200_000),
		"kids array without an end":      pagedPDF(t, "1 << /Pages 100 0 R >>", "9 /Type /ObjStm /N 1 /First 6|100 0 "+strings.Repeat("/Kids[", 300_000)),
		"metadata without an end":        "%PDF-1.4\n" + metadata.String(),
		"one kids array for many nodes":  pagedPDF(t, "1 << /Pages 100 0 R >>", "50 "+kids, fmt.Sprintf("9 /Type /ObjStm /N 10000 /First %d|%s", nodesHeader.Len(), nodesHeader.String()+nodes.String())),
		"one action for many links":      pagedPDF(t, "1 << /Pages 2 0 R >>", "2 << /Kids [3 0 R] >>", "3 << /Contents 6 0 R /Annots ["+annots+"] >>", "6 |BT <00> Tj ET", big, fmt.Sprintf("9 /Type /ObjStm /N 2000 /First %d|%s", annotationsHeader.Len(), annotationsHeader.String()+annotations.String())),
		"one long object for many links": pagedPDF(t, "1 << /Pages 2 0 R >>", "2 << /Kids [3 0 R] >>", "3 << /Contents 6 0 R /Annots ["+annots+"] >>", "6 |BT <00> Tj ET", "50 << /S /URI >> stream "+strings.Repeat("e", 1<<20), fmt.Sprintf("9 /Type /ObjStm /N 2000 /First %d|%s", annotationsHeader.Len(), annotationsHeader.String()+annotations.String())),
		"streams full of dois":           strings.Replace(pagedPDF(t, dois...), "/Root 1 0 R", "", 1),
		"one stream named often": pagedPDF(t, "1 << /Pages 2 0 R >>", "2 << /Kids [3 0 R] >>",
			"3 << /Contents ["+strings.Repeat("6 0 R ", 5_000)+"] >>", "6 |BT "+text+"ET"),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			doi, _, err := extractPDFDOI(writeScanFile(t, dir, "paper.pdf", pdf))
			if err != nil || doi != "" {
				t.Fatalf("doi = %q, err = %v; want none", doi, err)
			}
			if elapsed := time.Since(start); elapsed > 20*time.Second {
				t.Fatalf("scan took %s", elapsed)
			}
		})
	}
}

func TestListPDFsSkipsAppleDoubleFiles(t *testing.T) {
	dir := t.TempDir()
	writeScanFile(t, dir, "._paper.pdf", "\x00\x05\x16\x07")
	want := writeScanFile(t, dir, "paper.pdf", "%PDF-1.4")
	pdfs, _, err := listPDFsLimited(dir, 0)
	if err != nil || len(pdfs) != 1 || pdfs[0] != want {
		t.Fatalf("pdfs = %v (err %v), want only %s", pdfs, err, want)
	}
}

// A downloaded file chooses its own name, so the text report must not pass its
// control bytes to the terminal.
func TestPrintScanReportHidesControlBytes(t *testing.T) {
	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	name := "a\x1b]52;c;eA==\x07\n  [new] forged.pdf"
	err := finishScanReport(cmd, []scanResult{{File: name, Status: "new", DOI: "10.1/\x1b[2Kx"}}, 1, "/dir", []string{"reading PDF " + name}, &rootFlags{})
	if err == nil {
		t.Fatal("a warning must degrade the report")
	}
	for _, text := range []string{out.String(), errOut.String()} {
		if strings.ContainsAny(text, "\x1b\x07") || strings.Contains(text, "\n  [new] forged") {
			t.Fatalf("output passes control bytes: %q", text)
		}
	}
}

// The scan's work is bounded by what it does, not only by the size of the
// file: references that many objects share are parsed once and followed a
// limited number of times, and the DOIs examined are counted.
func TestPDFScanWorkIsBounded(t *testing.T) {
	const nodes = 3_000
	var kids, header, objects strings.Builder
	for i := range nodes {
		fmt.Fprintf(&kids, "%d 0 R ", i+100)
		fmt.Fprintf(&header, "%d %d ", i+100, objects.Len())
		objects.WriteString("<</Kids 50 0 R>> ")
	}
	file := indexPDF([]byte(pagedPDF(t, "1 << /Pages 100 0 R >>", "50 ["+kids.String()+"]",
		fmt.Sprintf("9 /Type /ObjStm /N %d /First %d|%s", nodes, header.Len(), header.String()+objects.String()))))
	file.allow()
	if pages := file.pages(2); len(pages) != 0 || file.links != 0 {
		t.Errorf("pages = %v with %d references left, want none of either", pages, file.links)
	}
	if spent := pdfMaxDecodedBytes - file.bytes; spent > 4<<20 {
		t.Errorf("spent %d bytes of work, want the shared array parsed once", spent)
	}

	var picker pdfDOIPicker
	for range 3 {
		picker.scanStream(nil, []byte(strings.Repeat("x 10.1234/( ", pdfMaxDOIs/2)))
	}
	if picker.seen != pdfMaxDOIs {
		t.Errorf("examined %d DOIs, want %d", picker.seen, pdfMaxDOIs)
	}
}

// A book has no DOI, so the next pass over its folder knows it by its content.
func TestScanFindsAStoredFileWithoutADOI(t *testing.T) {
	db, err := store.OpenWithContext(context.Background(), filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dir := t.TempDir()
	child, alone, other := writeScanFile(t, dir, "book.pdf", "a book"), writeScanFile(t, dir, "scan.pdf", "a scan"), writeScanFile(t, dir, "new.pdf", "another")
	sum := func(path string) string {
		md5, err := fileMD5(path)
		if err != nil {
			t.Fatal(err)
		}
		return md5
	}
	if _, _, err := db.UpsertBatch("items", []json.RawMessage{
		json.RawMessage(`{"key":"BOOK2345","data":{"key":"BOOK2345","itemType":"book","title":"The Book"}}`),
		json.RawMessage(`{"key":"ATTA2345","data":{"key":"ATTA2345","itemType":"attachment","parentItem":"BOOK2345","contentType":"application/pdf","md5":"` + sum(child) + `"}}`),
		json.RawMessage(`{"key":"ALNE2345","data":{"key":"ALNE2345","itemType":"attachment","title":"scan.pdf","contentType":"application/pdf","md5":"` + sum(alone) + `"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	idx, err := buildLibraryDOIIndex(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	renamed := writeScanFile(t, dir, "10.1234%2Fbook.pdf", "a book")
	idx.byDOI["10.1234/book"] = libItem{key: "BOOK2345", hasPDF: true}
	match, err := classifyPDFWithErr(context.Background(), renamed, idx, nil)
	if err != nil || !match.sameFile || match.ItemKey != "BOOK2345" || match.Status != "duplicate" {
		t.Fatalf("stored PDF with known DOI = %+v, %v; want exact duplicate", match, err)
	}
	// The bytes belong to BOOK2345, so they say nothing about whether another
	// item that owns the DOI has this file.
	for _, tc := range []struct {
		hasPDF bool
		status string
	}{{false, "attach_candidate"}, {true, "duplicate"}} {
		idx.byDOI["10.1234/book"] = libItem{key: "PAPR2345", title: "The Paper", hasPDF: tc.hasPDF}
		match, err := classifyPDFWithErr(context.Background(), renamed, idx, nil)
		if err != nil || match.sameFile || match.ItemKey != "PAPR2345" || match.Title != "The Paper" || match.Status != tc.status {
			t.Fatalf("DOI owner with hasPDF=%v = %+v, %v; want %s on PAPR2345", tc.hasPDF, match, err, tc.status)
		}
	}
	// A file whose digest cannot be read must not lose its known DOI.
	unreadable := filepath.Join(dir, "gone", "10.1234%2Fbook.pdf")
	if match, err := classifyPDFWithErr(context.Background(), unreadable, idx, nil); err != nil || match.Status != "duplicate" || match.ItemKey != "PAPR2345" || match.sameFile {
		t.Fatalf("unreadable file with a known DOI = %+v, %v; want a duplicate of PAPR2345", match, err)
	}
	// Both items store the same bytes; whichever owns the DOI has this file.
	shared, err := fileMD5(renamed)
	if err != nil {
		t.Fatal(err)
	}
	paper, stored := libItem{key: "PAPR2345", title: "The Paper", hasPDF: true}, idx.byMD5[shared]
	for _, owners := range [][]libItem{{paper, stored[0]}, {stored[0], paper}} {
		idx.byMD5[shared] = owners
		for _, key := range []string{"PAPR2345", "BOOK2345"} {
			idx.byDOI["10.1234/book"] = libItem{key: key, hasPDF: true}
			if match, err := classifyPDFWithErr(context.Background(), renamed, idx, nil); err != nil || !match.sameFile || match.ItemKey != key {
				t.Fatalf("bytes shared by two items, DOI on %s = %+v, %v; want an exact duplicate", key, match, err)
			}
		}
	}
	idx.byMD5[shared] = stored
	for path, want := range map[string]scanResult{
		child: {Status: "duplicate", ItemKey: "BOOK2345", Title: "The Book"},
		alone: {Status: "duplicate", ItemKey: "ALNE2345", Title: "scan.pdf"},
		other: {Status: "unidentified"},
	} {
		got, err := classifyPDFWithErr(context.Background(), path, idx, nil)
		if err != nil || got.Status != want.Status || got.ItemKey != want.ItemKey || got.Title != want.Title {
			t.Errorf("%s = %+v, err = %v; want %+v", filepath.Base(path), got, err, want)
		}
	}
}
