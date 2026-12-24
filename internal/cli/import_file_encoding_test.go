// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImportFileEncoding(t *testing.T) {
	for _, format := range []string{"bibtex", "ris"} {
		if _, err := parseImportFileItems("@book{a, title={M\xfcller}}\nTY  - BOOK\n", format, "", io.Discard); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
			t.Fatalf("%s latin-1 err = %v", format, err)
		}
	}
	if got := countImportFileRecords("\ufeff[{\"id\":1}]", "csljson"); got != 1 {
		t.Fatalf("BOM CSL JSON count = %d, want 1", got)
	}
}

func TestImportFileRefusesCSLJSONObject(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "items.json")
	if err := os.WriteFile(filePath, []byte("\ufeff{\"id\":1}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newImportFileCmd(&rootFlags{asJSON: true, via: "connector"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{filePath})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "top-level array") {
		t.Fatalf("err = %v", err)
	}
}
