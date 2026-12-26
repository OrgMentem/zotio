// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachmentsRestore(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("ZOTIO_DEMO", "0")
	t.Setenv("ZOTERO_BASE_URL", "http://localhost:23119/api/users/0")
	t.Setenv("ZOTERO_CONFIG", filepath.Join(base, "missing.toml"))
	dir := filepath.Join(base, "storage", "ABCD2345")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path, source := filepath.Join(dir, "a b.pdf"), filepath.Join(base, "backup")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(source, "abc")
	const original = `{"key":"ABCD2345","data":{"itemType":"attachment","linkMode":"imported_file","filename":"a b.pdf","md5":"900150983cd24fb0d6963f7d28e17f72"}}`
	metadata := original
	location := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(path), "/")}).String()
	var onRecheck func()
	var reads int
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Host != "localhost:23119" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		var body string
		switch r.URL.Path {
		case "/api/users/0/items/ABCD2345":
			reads++
			if reads == 2 && onRecheck != nil {
				onRecheck()
			}
			body = metadata
		case "/api/users/0/items/ABCD2345/file/view/url":
			body = location
		default:
			t.Fatalf("unexpected request %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	run := func(yes, dry, wantError bool) {
		t.Helper()
		reads = 0
		cmd := newAttachmentsRestoreCmd(&rootFlags{asJSON: true, yes: yes, dryRun: dry, maxChanges: -1})
		cmd.SetArgs([]string{"ABCD2345", source})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		if err := cmd.Execute(); (err != nil) != wantError {
			t.Fatalf("yes=%v dry=%v: %v, %s", yes, dry, err, &out)
		}
		if !wantError && !strings.Contains(out.String(), "a b.pdf") {
			t.Fatalf("missing destination in %s", &out)
		}
	}
	empty := func() {
		t.Helper()
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("unexpected files: %v, %v", entries, err)
		}
	}
	run(false, false, false)
	empty()
	run(true, true, false)
	empty()
	write(source, "wrong")
	run(false, false, true)
	run(true, false, true)
	empty()
	write(source, "abc")
	metadata = strings.Replace(original, "imported_file", "linked_file", 1)
	run(true, false, true)
	metadata = original
	onRecheck = func() { metadata = strings.Replace(original, "90015", "10015", 1) }
	run(true, false, true)
	empty()
	metadata = original
	onRecheck = func() { write(path, "another process") }
	run(true, false, true)
	onRecheck = nil
	run(true, false, true)
	if got, err := os.ReadFile(path); err != nil || string(got) != "another process" {
		t.Fatalf("clobbered existing bytes: %q, %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run(true, false, false)
	write(source, "changed")
	if got, err := os.ReadFile(path); err != nil || string(got) != "abc" {
		t.Fatalf("not an independent verified copy: %q, %v", got, err)
	}
}

func TestAttachmentsRestoreRejectsLinks(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "storage")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	source, missing := filepath.Join(base, "source"), filepath.Join(base, "missing")
	if err := os.WriteFile(source, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(missing, filepath.Join(dir, "file")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(dir, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(dir, "file"), filepath.Join(base, "alias", "new")} {
		target := restoreTarget{path, "900150983cd24fb0d6963f7d28e17f72"}
		if err := target.restore(source, false, nil); err == nil {
			t.Fatalf("offered a restore through %s", path)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling link target: %v", err)
	}
}
