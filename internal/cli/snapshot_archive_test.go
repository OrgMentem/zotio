// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSnapshotManifestFixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot.jsonl.manifest.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A version 2 manifest has no source or resources block. It must keep
// decoding, with both blocks nil, so that snapshots written before version 3
// stay verifiable.
func TestReadExportLockfileAcceptsVersion2WithoutSnapshotBlocks(t *testing.T) {
	path := writeSnapshotManifestFixture(t, `{"schema_version":2,"generated_at":"2026-12-06T00:00:00Z","scope":"library","format":"jsonl","count":1,"content_sha256":"2bb79d06c0dc588877f159e46a44937bb2ffca2700d0214c5c5f9c7f6baa9ec5","items":[{"key":"ABCD2345","version":7,"content_sha256":"bb"}]}`)
	lf, err := readExportLockfile(path)
	if err != nil {
		t.Fatalf("version 2 manifest refused: %v", err)
	}
	if lf.Source != nil || lf.Resources != nil {
		t.Fatalf("version 2 manifest decoded snapshot blocks: source=%v resources=%v", lf.Source, lf.Resources)
	}
	if lf.Count != 1 || len(lf.Items) != 1 || lf.Items[0].Key != "ABCD2345" {
		t.Fatalf("version 2 items lost: %+v", lf)
	}
}

func TestReadExportLockfileValidatesSnapshotBlocks(t *testing.T) {
	const head = `{"schema_version":3,"generated_at":"2026-12-06T00:00:00Z","scope":"library","format":"jsonl","count":0,"content_sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","items":[],`
	cases := []struct {
		name    string
		blocks  string
		wantErr string // empty: the manifest must be accepted
	}{
		{
			name:   "complete sections with matching counts",
			blocks: `"source":{"plane":"web","library":"users/22893465","library_version":12},"resources":{"collections":{"coverage":"complete","count":1,"sha256":"cc","objects":[{"key":"ABCD2345","version":3,"data":{"key":"ABCD2345","name":"A"}}]},"searches":{"coverage":"complete","count":0}}}`,
		},
		{
			name:   "group source, out-of-scope and unavailable sections",
			blocks: `"source":{"plane":"mirror","library":"groups/123","synced_at":"2026-12-06T02:01:32Z"},"resources":{"collections":{"coverage":"out_of_scope","count":0},"searches":{"coverage":"unavailable","reason":"the mirror has not synced searches","count":0}}}`,
		},
		{
			name:   "unknown source library is allowed to be empty",
			blocks: `"source":{"plane":"desktop"}}`,
		},
		{
			name:    "unknown plane",
			blocks:  `"source":{"plane":"cloud","library":"users/5"}}`,
			wantErr: `source.plane "cloud"`,
		},
		{
			name:    "desktop alias is not a library identity",
			blocks:  `"source":{"plane":"desktop","library":"users/0"}}`,
			wantErr: `source.library "users/0"`,
		},
		{
			name:    "library with a trailing path",
			blocks:  `"source":{"plane":"web","library":"users/5/items"}}`,
			wantErr: `source.library "users/5/items"`,
		},
		{
			name:    "unknown coverage",
			blocks:  `"resources":{"collections":{"coverage":"partial","count":0}}}`,
			wantErr: `resources.collections.coverage "partial"`,
		},
		{
			name:    "count disagrees with objects: truncated section",
			blocks:  `"resources":{"searches":{"coverage":"complete","count":2,"objects":[{"key":"ABCD2345"}]}}}`,
			wantErr: "resources.searches records count 2 but lists 1 object(s)",
		},
		{
			name:    "objects under a coverage that owns none",
			blocks:  `"resources":{"collections":{"coverage":"unavailable","reason":"x","count":1,"objects":[{"key":"ABCD2345"}]}}}`,
			wantErr: `resources.collections has coverage "unavailable" but lists 1 object(s)`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readExportLockfile(writeSnapshotManifestFixture(t, head+tc.blocks))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("valid manifest refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("malformed manifest accepted; want an error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}
