// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestResolveKeys(t *testing.T) {
	ptr := func(s string) *string { return &s }

	cases := []struct {
		name        string
		args        []string
		keysFrom    string
		stdin       *strings.Reader
		fileContent *string
		want        []string
		wantErr     string
	}{
		{
			name: "positional args",
			args: []string{"KEYAAAA2", "KEYAAAA3"},
			want: []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:        "line file",
			fileContent: ptr("KEYAAAA2\nKEYAAAA3\n"),
			want:        []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:        "line file with a byte order mark",
			fileContent: ptr("\ufeffKEYAAAA2\r\nKEYAAAA3\r\n"),
			want:        []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:     "stdin json with a byte order mark",
			keysFrom: "-",
			stdin:    strings.NewReader("\ufeff[\"KEYAAAA2\"]"),
			want:     []string{"KEYAAAA2"},
		},
		{
			name:     "stdin lines",
			keysFrom: "-",
			stdin:    strings.NewReader("KEYAAAA2\nKEYAAAA3\n"),
			want:     []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:        "json string array",
			fileContent: ptr(`["KEYAAAA2","KEYAAAA3"]`),
			want:        []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:        "json object array",
			fileContent: ptr(`[{"key":"KEYAAAA2"},{"key":"KEYAAAA3"}]`),
			want:        []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name: "dedupe order preserved",
			args: []string{"KEYAAAA2", "KEYAAAA3", "KEYAAAA2", "KEYAAAA4", "KEYAAAA3"},
			want: []string{"KEYAAAA2", "KEYAAAA3", "KEYAAAA4"},
		},
		{
			name:        "blank lines skipped",
			fileContent: ptr("\n  KEYAAAA2  \n\nKEYAAAA3\n  \n"),
			want:        []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:    "empty positional args error",
			wantErr: "no item keys provided",
		},
		{
			name:        "empty input errors",
			fileContent: ptr("\n\n  \n"),
			wantErr:     "no item keys provided",
		},
		{
			name:     "both sources error",
			args:     []string{"KEYAAAA2"},
			keysFrom: "-",
			stdin:    strings.NewReader("KEYAAAA3\n"),
			wantErr:  "--keys-from cannot be combined with positional keys",
		},
		{
			name:        "malformed json error",
			fileContent: ptr(`["KEYAAAA2",`),
			wantErr:     "malformed keys JSON:",
		},
		{
			name:    "bad positional key is a usage error",
			args:    []string{"KEYAAAA2", "notakey"},
			wantErr: `invalid Zotero item key "notakey"`,
		},
		{
			name:        "bad line names its line",
			fileContent: ptr("KEYAAAA2\nKEY0O1AB\n"),
			wantErr:     `--keys-from line 2 is not a Zotero item key`,
		},
		{
			name:        "bad json key is a usage error",
			fileContent: ptr(`[{"key":"KEYAAAA2"},{"key":"short"}]`),
			wantErr:     `--keys-from entry 2 is not a Zotero item key`,
		},
		{
			name:        "blank JSON key cannot silently narrow a selection",
			fileContent: ptr(`["KEYAAAA2","  "]`),
			wantErr:     `--keys-from entry 2 is not a Zotero item key`,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			keysFrom := tt.keysFrom
			if tt.fileContent != nil {
				path := filepath.Join(t.TempDir(), "keys.txt")
				if err := os.WriteFile(path, []byte(*tt.fileContent), 0o600); err != nil {
					t.Fatalf("write keys file: %v", err)
				}
				keysFrom = path
			}

			var stdin strings.Reader
			stdinPtr := &stdin
			if tt.stdin != nil {
				stdinPtr = tt.stdin
			}

			got, err := resolveKeys(context.Background(), tt.args, keysFrom, stdinPtr)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("resolveKeys error = nil, want %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveKeys error = %q, want containing %q", err.Error(), tt.wantErr)
				}
				if ExitCode(err) != 2 {
					t.Fatalf("ExitCode(resolveKeys error) = %d, want 2 (usage); err = %v", ExitCode(err), err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveKeys error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("resolveKeys = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestResolveKeysFromJSONContracts(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    []string
		wantErr string
	}{
		{
			name:  "findings envelope preserves first seen keys",
			input: `{"findings":[{"item_key":"KEYAAAA2"},{"item_key":"KEYAAAA3"},{"item_key":"KEYAAAA2"}]}`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "findings envelope skips grouped findings without keys",
			input: `{"findings":[{"kind":"library_warning"},{"item_key":""},{"item_key":"KEYAAAA2"},{"key":"KEYAAAA3"},{"key":"  "}]}`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "items envelope reads item keys",
			input: `{"items":[{"key":"KEYAAAA2"},{"key":"KEYAAAA3"}]}`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "bare item key object array",
			input: `[{"item_key":"KEYAAAA2"},{"item_key":"KEYAAAA3"}]`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "legacy line list",
			input: "KEYAAAA2\nKEYAAAA3\n",
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "legacy string array",
			input: `["KEYAAAA2","KEYAAAA3"]`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:  "legacy key object array",
			input: `[{"key":"KEYAAAA2"},{"key":"KEYAAAA3"}]`,
			want:  []string{"KEYAAAA2", "KEYAAAA3"},
		},
		{
			name:    "malformed top level object fails loudly",
			input:   `{"notes":[{"key":"KEYAAAA2"}]}`,
			wantErr: "malformed keys JSON: object must contain a findings or items array",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveKeys(context.Background(), nil, "-", strings.NewReader(tt.input))
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("resolveKeys error = nil, want %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveKeys error = %q, want containing %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveKeys error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("resolveKeys = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestResolveKeysFromFindingsReportPipe(t *testing.T) {
	report := FindingsReport{
		Findings: []Finding{
			{
				Kind:        "missing_citation",
				Severity:    "high",
				ItemKey:     "KEYAAAA2",
				Source:      FindingSource{Kind: "local"},
				Autofixable: true,
			},
			{
				Kind:     "grouped_library_warning",
				Severity: "medium",
				Evidence: map[string]any{"count": 2},
				Source:   FindingSource{Kind: "local"},
			},
			{
				Kind:     "preprint_published",
				Severity: "medium",
				ItemKey:  "KEYAAAA3",
				Source:   FindingSource{Kind: "web_api"},
			},
		},
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal FindingsReport: %v", err)
	}
	var decoded FindingsReport
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal FindingsReport: %v", err)
	}

	got, err := resolveKeys(context.Background(), nil, "-", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("resolveKeys error = %v", err)
	}
	want := []string{"KEYAAAA2", "KEYAAAA3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveKeys = %#v, want %#v", got, want)
	}
}

// --keys-from - typed without a pipe waits for input; Ctrl-C must end it.
func TestResolveKeysStopsReadingOnCancel(t *testing.T) {
	stdin, producer := io.Pipe()
	defer producer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := resolveKeys(ctx, nil, "-", stdin)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want the cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still reading stdin after the cancellation")
	}
}

// A mistyped path can name a file with credentials, and the error can reach an
// MCP result or a log.
func TestResolveKeysNeverQuotesItsInput(t *testing.T) {
	const value = "private words"
	for _, input := range []string{
		"api_key = '" + value + "'\n",
		"KEYAAAA2\n" + value + "\n",
		"[zotero]\napi_key = '" + value + "'\n",
		`{"api_key":"` + value + `"}`,
		`["KEYAAAA2","` + value + `"]`,
		`{"items":[{"key":"` + value + `"}]}`,
		`{"findings":"` + value + `"}`,
		`[1234567890123456789012]`,
		`[{"key":1234567890}]`,
	} {
		_, err := resolveKeys(context.Background(), nil, "-", strings.NewReader(input))
		if ExitCode(err) != 2 {
			t.Errorf("%q: %v (exit %d), want exit 2", input, err, ExitCode(err))
		}
		if err != nil && (strings.Contains(err.Error(), value) || strings.Contains(err.Error(), "api_key") || strings.Contains(err.Error(), "1234567890")) {
			t.Errorf("%q: the error quotes the input: %v", input, err)
		}
	}
	// A key typed on the command line is still named.
	if _, err := resolveKeys(context.Background(), []string{"badkey"}, "", nil); err == nil || !strings.Contains(err.Error(), "badkey") {
		t.Errorf("positional key: %v, want it named", err)
	}
}
