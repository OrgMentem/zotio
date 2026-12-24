// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// Only a base that does not serve the template asks for an API key; other
// answers keep their exit codes.
func TestItemsNewTemplateErrorExitCodes(t *testing.T) {
	fastRetryBackoff(t)
	for status, want := range map[int]int{
		http.StatusForbidden:          4,
		http.StatusTooManyRequests:    7,
		http.StatusServiceUnavailable: 5,
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "refused", status)
			}))
			t.Cleanup(srv.Close)
			_, err := runItemsNewTestCmd(t, srv, "--no-cache", "--dry-run", "items", "new", "--item-type", "book")
			if got := ExitCode(err); got != want {
				t.Fatalf("exit code = %d (%v), want %d", got, err, want)
			}
		})
	}
}
