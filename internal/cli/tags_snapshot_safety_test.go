// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"slices"
	"strings"
	"testing"
)

func TestEmptyWebTagSnapshotNeedsLiveItemEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		startRows int
		genuine   bool
		failProbe bool
		wantProbe []string
		wantError string
	}{
		{"tag still in use", 5, false, false, []string{"tag-000"}, "live items carry mirrored tag"},
		{"failed witness", 5, true, true, []string{"tag-000"}, "cannot read item evidence"},
		{"tags gone", 5, true, false, []string{"tag-000", "tag-001", "tag-002"}, ""},
		{"mirror already empty", 0, true, false, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plane, base := newWebTagPlane(t, tc.startRows)
			setupWebTagCLI(t, base)
			if tc.startRows > 0 {
				mustSyncWebTags(t)
			}
			before := slices.Clone(plane.rows)
			plane.mu.Lock()
			plane.version++
			plane.requests = nil
			plane.emptyHead = 2
			plane.failProbe = tc.failProbe
			if tc.genuine {
				plane.rows = nil
			}
			plane.mu.Unlock()

			out, err := syncWebTags(t, "--full")
			if tc.wantError != "" {
				if ExitCode(err) != 13 || !strings.Contains(out, tc.wantError) {
					t.Fatalf("empty listing: code=%d err=%v\n%s", ExitCode(err), err, out)
				}
				assertWebTagSyncState(t, webTagVersion, false)
				assertWebTagMirror(t, before)
			} else {
				if err != nil {
					t.Fatalf("confirmed empty listing: %v\n%s", err, out)
				}
				assertWebTagSyncState(t, webTagVersion+1, true)
				assertWebTagMirror(t, nil)
			}
			plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0})
			plane.mu.Lock()
			defer plane.mu.Unlock()
			if !slices.Equal(plane.probes, tc.wantProbe) {
				t.Fatalf("item tag probes = %q, want %q", plane.probes, tc.wantProbe)
			}
		})
	}
}

func TestCachedWebTagReadCannotRecreateReapedTag(t *testing.T) {
	plane, base := newWebTagPlane(t, 2)
	setupWebTagCLI(t, base)
	mustSyncWebTags(t)
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{2, 100, 0})
	before := slices.Clone(plane.rows)
	args := []string{"tags", "list", "--limit", "5", "--data-source", "auto", "--no-cache=false"}
	out, err := runWebTagCLI(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, before, "live")
	plane.assertRequests(t, webTagRequest{0, 5, 0})

	plane.replaceFirst("tag-renamed", webTagVersion+1, 2)
	mustSyncWebTags(t)
	assertWebTagMirror(t, plane.rows)
	plane.assertRequests(t, webTagRequest{0, 1, 0}, webTagRequest{0, 100, 0}, webTagRequest{2, 100, 0})
	out, err = runWebTagCLI(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, before, "live") // The response cache still holds the old answer.
	plane.assertRequests(t)                     // No HTTP request supplied that old answer.
	assertWebTagMirror(t, plane.rows)

	mustSyncWebTags(t)
	plane.assertRequests(t, webTagRequest{0, 1, 0})
	assertWebTagMirror(t, plane.rows)
}

func TestWebTagProxyUsesWebListingRules(t *testing.T) {
	plane, base := newWebTagPlane(t, 217)
	setupWebTagCLI(t, strings.TrimSuffix(base, "/users/902")+"/proxy/users/902")
	out, err := runWebTagCLI(t, "collections", "tags", "CLCTAB23", "--data-source", "live")
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, plane.rows, "live")
	const collection = "/proxy/users/902/collections/CLCTAB23"
	const projection = collection + "/items/tags"
	plane.assertPaths(t, collection, projection, projection, projection, projection)
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{100, 100, 0}, webTagRequest{200, 100, 0}, webTagRequest{217, 100, 0})

	plane.mu.Lock()
	plane.emptyHead = 1
	plane.mu.Unlock()
	out, err = runWebTagCLI(t, "tail", "tags", "--follow=false")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ndjsonEvents(t, out)); got != len(plane.rows) {
		t.Fatalf("proxy tag events = %d, want %d", got, len(plane.rows))
	}
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{0, 100, 0}, webTagRequest{100, 100, 0}, webTagRequest{200, 100, 0}, webTagRequest{217, 100, 0})
}

func TestLatestOnlyWebTagSyncWarnsWhenSnapshotDoesNotFit(t *testing.T) {
	plane, base := newWebTagPlane(t, 101)
	setupWebTagCLI(t, base)
	mustSyncWebTags(t)
	before := slices.Clone(plane.rows)
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{100, 100, 0}, webTagRequest{101, 100, 0})
	plane.replaceFirst("tag-renamed", webTagVersion+1, 2)
	out, err := syncWebTags(t, "--latest-only")
	if err != nil || !strings.Contains(out, `"event":"sync_warning"`) ||
		!strings.Contains(out, "does not fit a head-only pass") || !strings.Contains(out, "zotio sync --resources tags") {
		t.Fatalf("head-only pass: %v\n%s", err, out)
	}
	plane.assertRequests(t, webTagRequest{0, 100, 0}, webTagRequest{100, 100, 0})
	assertWebTagSyncState(t, webTagVersion, true)
	assertWebTagMirror(t, before)
}

func TestWebTagListConfirmsEmptyFirstPageAtNonzeroStart(t *testing.T) {
	plane, base := newWebTagPlane(t, 3)
	plane.mu.Lock()
	plane.emptyHead = 1
	plane.mu.Unlock()
	setupWebTagCLI(t, base)
	out, err := runWebTagCLI(t, "tags", "list", "--data-source", "live", "--start", "1")
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, plane.rows[1:], "live")
	plane.assertRequests(t, webTagRequest{1, 100, 0}, webTagRequest{1, 100, 0}, webTagRequest{3, 100, 0})
}

func TestDesktopTagListUsesNormalizedQueryMode(t *testing.T) {
	plane := newTagPlaneFixture(3)
	plane.rows[1].Name = "not-tag-001"
	setupDesktopTagCLI(t, plane)
	out, err := runWebTagCLI(t, "tags", "list", "--data-source", "live", "--query", "tag-", "--query-mode", "startsWith ")
	if err != nil {
		t.Fatal(err)
	}
	assertWebTagListing(t, out, []webPagingTag{plane.rows[0], plane.rows[2]}, "live")
}
