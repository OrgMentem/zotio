// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type pathencCaptureGetter struct {
	paths []string
}

func (g *pathencCaptureGetter) Get(path string, params map[string]string) (json.RawMessage, error) {
	g.paths = append(g.paths, path)
	if path == "/collections/..%2FROOT%2FA/collections" {
		return json.RawMessage(`[{"key":"../CHILD/X"}]`), nil
	}
	return json.RawMessage(`[]`), nil
}

func (g *pathencCaptureGetter) GetWithResponseHeadersContext(_ context.Context, path string, params map[string]string) (json.RawMessage, http.Header, error) {
	data, err := g.Get(path, params)
	return data, nil, err
}

func TestCollectionsExportEscapesCollectionPathSegments(t *testing.T) {
	getter := &pathencCaptureGetter{}
	var out bytes.Buffer

	if err := exportCollection(context.Background(), getter, &out, "../ROOT/A", "bibtex", false, 50); err != nil {
		t.Fatalf("exportCollection returned error: %v", err)
	}

	// This stub sends no Total-Results, so each collection's item walk also
	// issues the format=keys probe that decides whether another page follows.
	// The probe must escape the key exactly like the page request does.
	want := []string{
		"/collections/..%2FROOT%2FA/items",
		"/collections/..%2FROOT%2FA/items",
		"/collections/..%2FROOT%2FA/collections",
		"/collections/..%2FCHILD%2FX/items",
		"/collections/..%2FCHILD%2FX/items",
		"/collections/..%2FCHILD%2FX/collections",
	}
	if !reflect.DeepEqual(getter.paths, want) {
		t.Fatalf("paths = %#v, want %#v", getter.paths, want)
	}
}

// A collection key that is not a Zotero key never reaches a request path: it
// is a usage error before any read.
func TestAnnotationsExportRejectsHostileCollectionKey(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.RequestURI)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	cmd := newAnnotationsExportCmd(&rootFlags{asJSON: true, noCache: true})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	outputFile := filepath.Join(t.TempDir(), "annotations.json")
	cmd.SetArgs([]string{"--collection", "../COLL/A", "--format", "json", "--refresh", "--limit", "1", "--output", outputFile})

	err := cmd.Execute()
	if err == nil || ExitCode(err) != 2 {
		t.Fatalf("hostile collection key: err = %v (exit %d), want a usage error", err, ExitCode(err))
	}
	if len(requests) != 0 {
		t.Fatalf("requests = %v, want none", requests)
	}
	if _, statErr := os.Stat(outputFile); !os.IsNotExist(statErr) {
		t.Fatalf("output file created despite the refusal: %v", statErr)
	}
}

func TestReplacePathParamEscapesPathMetacharacters(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "slash stays inside one segment", value: "ABC/items", want: "/items/ABC%2Fitems/tags"},
		{name: "query delimiter is escaped", value: "K?format=bib", want: "/items/K%3Fformat=bib/tags"},
		{name: "fragment delimiter is escaped", value: "K#children", want: "/items/K%23children/tags"},
		{name: "valid zotero key unchanged", value: "ABCD1234", want: "/items/ABCD1234/tags"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := replacePathParam("/items/{itemKey}/tags", "itemKey", tc.value); got != tc.want {
				t.Fatalf("replacePathParam escaped path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestItemsGetAndFileEscapePathSegmentsOnce(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The escaped path, not RequestURI: paged reads add query parameters.
		requests = append(requests, r.URL.EscapedPath())
		switch r.URL.EscapedPath() {
		case "/users/0/items/A%2FB":
			_, _ = w.Write([]byte(`{"key":"A/B"}`))
		case "/users/0/items/PARENT%2FKEY/file/view/url":
			http.NotFound(w, r)
		case "/users/0/items/PARENT%2FKEY":
			_, _ = w.Write([]byte(`{"key":"PARENT/KEY"}`))
		case "/users/0/items/PARENT%2FKEY/children":
			_, _ = w.Write([]byte(`[{"key":"ATTACH/KEY","itemType":"attachment","parentItem":"PARENT/KEY","contentType":"application/pdf"}]`))
		case "/users/0/items/ATTACH%2FKEY/file/view/url":
			_, _ = w.Write([]byte(`file:///tmp/attachment.pdf`))
		default:
			http.Error(w, "unexpected request", http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))

	get := newItemsGetCmd(&rootFlags{asJSON: true, dataSource: "live", noCache: true})
	get.SilenceErrors, get.SilenceUsage = true, true
	get.SetOut(&bytes.Buffer{})
	get.SetArgs([]string{"A/B"})
	if err := get.Execute(); err != nil {
		t.Fatalf("items get: %v", err)
	}

	c, err := (&rootFlags{}).newClient()
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	attachmentKey, fileURL, err := resolveAttachmentFileURL(c, "PARENT/KEY")
	if err != nil {
		t.Fatalf("resolve attachment file URL: %v", err)
	}
	if attachmentKey != "ATTACH/KEY" || fileURL != "file:///tmp/attachment.pdf" {
		t.Fatalf("attachment = (%q, %q), want (ATTACH/KEY, file:///tmp/attachment.pdf)", attachmentKey, fileURL)
	}

	want := []string{
		"/users/0/items/A%2FB",
		"/users/0/items/PARENT%2FKEY/file/view/url",
		"/users/0/items/PARENT%2FKEY",
		"/users/0/items/PARENT%2FKEY/children",
		"/users/0/items/ATTACH%2FKEY/file/view/url",
	}
	if !reflect.DeepEqual(requests, want) {
		t.Fatalf("request paths = %#v, want %#v", requests, want)
	}
}
