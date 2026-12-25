// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestValidateAnnotationColor(t *testing.T) {
	for _, value := range []string{
		"", "  ", "yellow", "red", "green", "blue", "purple", "magenta", "orange", "gray",
		" YELLOW ", "#ffd400", "#FFD400", " #123abc ",
	} {
		if err := validateAnnotationColor(value); err != nil {
			t.Errorf("validateAnnotationColor(%q) = %v, want nil", value, err)
		}
	}
	for _, value := range []string{"pink", "yelow", "ffd400", "#ff0", "#ffd4000", "#ggd400", "yellow,red"} {
		err := validateAnnotationColor(value)
		if err == nil || ExitCode(err) != 2 {
			t.Errorf("validateAnnotationColor(%q) = %v (exit %d), want usage exit 2", value, err, ExitCode(err))
			continue
		}
		for _, name := range []string{"yellow", "red", "green", "blue", "purple", "magenta", "orange", "gray"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("error %q does not list %s", err, name)
			}
		}
	}
}

// An unknown color is refused before any read, whichever source would serve it.
func TestAnnotationCommandsRefuseUnknownColor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
		http.Error(w, "unexpected request", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")

	for _, tc := range []struct {
		name string
		cmd  func(*rootFlags) *cobra.Command
		arg  string
	}{
		{"annotations search", newAnnotationsSearchCmd, "trust"},
		{"items annotations", newItemsAnnotationsCmd, "ABCD2345"},
	} {
		for _, source := range []string{"auto", "local", "live"} {
			t.Run(tc.name+"/"+source, func(t *testing.T) {
				cmd := tc.cmd(&rootFlags{asJSON: true, dataSource: source, noCache: true})
				cmd.SetArgs([]string{tc.arg, "--color", "pink"})
				cmd.SilenceUsage = true
				var out bytes.Buffer
				cmd.SetOut(&out)
				cmd.SetErr(&bytes.Buffer{})
				err := cmd.Execute()
				if err == nil || ExitCode(err) != 2 || !strings.Contains(err.Error(), `invalid --color value "pink"`) {
					t.Fatalf("error = %v (exit %d), want --color usage exit 2", err, ExitCode(err))
				}
				if out.Len() != 0 {
					t.Fatalf("stdout = %q, want nothing", out.String())
				}
			})
		}
	}
}
