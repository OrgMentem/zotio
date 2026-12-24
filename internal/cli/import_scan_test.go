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
		json.RawMessage(`{"key":"ATT","data":{"key":"ATT","itemType":"attachment","parentItem":"I1","contentType":"application/pdf"}}`),
	}
	if _, _, err := db.UpsertBatch("items", items); err != nil {
		t.Fatalf("seed: %v", err)
	}

	idx, err := buildLibraryDOIIndex(context.Background(), db)
	if err != nil {
		t.Fatalf("buildLibraryDOIIndex: %v", err)
	}
	if len(idx.byDOI) != 3 {
		t.Errorf("indexed %d DOIs, want 3 (%v)", len(idx.byDOI), idx.byDOI)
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

	withPDF, err := itemsWithPDFSet(context.Background(), db)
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
	if _, err := itemsWithPDFSet(context.Background(), db); err == nil {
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
