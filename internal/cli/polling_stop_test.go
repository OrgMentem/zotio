// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// pollingStopAPI is an empty Zotero library whose item listing can be made to
// answer garbage, or to hang until the client gives up.
type pollingStopAPI struct {
	// block is the number of the /items request that starts hanging; broken is
	// the number of the one that answers garbage. Zero means never.
	block, broken int32
	requests      atomic.Int32
	blocked       chan struct{}
}

func newPollingStopAPI(t *testing.T, block, broken int32) *pollingStopAPI {
	t.Helper()
	api := &pollingStopAPI{block: block, broken: broken, blocked: make(chan struct{}, 1)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Last-Modified-Version", "10")
		w.Header().Set("Total-Results", "0")
		if strings.HasSuffix(r.URL.Path, "/deleted") {
			_, _ = io.WriteString(w, `{"items":[],"collections":[],"searches":[],"tags":[]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/items") {
			switch api.requests.Add(1) {
			case api.broken:
				_, _ = io.WriteString(w, `not-json`)
				return
			case api.block:
				api.blocked <- struct{}{}
				<-r.Context().Done()
				return
			}
		}
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ZOTERO_HOME", "")
	t.Setenv("ZOTERO_DATA_DIR", t.TempDir())
	t.Setenv("ZOTERO_CONFIG", filepath.Join(t.TempDir(), "missing.toml"))
	t.Setenv("ZOTERO_BASE_URL", srv.URL+"/users/0")
	t.Setenv("ZOTIO_DEMO", "")
	syncTestWithHumanFriendly(t, false)
	return api
}

// runUntilBlocked runs zotio and cancels its context, as a stop signal does,
// once the API holds a request open.
func (api *pollingStopAPI) runUntilBlocked(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	log := &watchtailLog{lines: make(chan string, 100)}
	root.SetOut(io.Discard)
	root.SetErr(log)
	root.SetArgs(args)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	select {
	case <-api.blocked:
	case err := <-done:
		t.Fatalf("%v returned before the blocked request: %v; stderr=%s", args, err, log.text())
	case <-time.After(30 * time.Second):
		t.Fatalf("%v never reached the blocked request: %s", args, log.text())
	}
	cancel()
	select {
	case err := <-done:
		return log.text(), err
	case <-time.After(30 * time.Second):
		t.Fatalf("%v did not stop: %s", args, log.text())
		return "", nil
	}
}

func TestPollingStopDuringFirstPollIsClean(t *testing.T) {
	for _, command := range []string{"tail", "watch"} {
		t.Run(command, func(t *testing.T) {
			api := newPollingStopAPI(t, 1, 0)
			stderr, err := api.runUntilBlocked(t, command, "items", "--interval", "10s")
			if err != nil {
				t.Errorf("err = %v, want a clean stop", err)
			}
			if !strings.Contains(stderr, "Shutting down gracefully") {
				t.Errorf("stderr lacks the graceful line: %s", stderr)
			}
			for _, unwanted := range []string{"poll error", "cycle error"} {
				if strings.Contains(stderr, unwanted) {
					t.Errorf("stderr reports the stop as a %s: %s", unwanted, stderr)
				}
			}
		})
	}
}

func TestPollingStopOfSingleRunFails(t *testing.T) {
	for _, args := range [][]string{{"tail", "items", "--follow=false"}, {"watch", "items", "--once"}} {
		t.Run(args[0], func(t *testing.T) {
			api := newPollingStopAPI(t, 1, 0)
			if _, err := api.runUntilBlocked(t, args...); err == nil {
				t.Errorf("%v interrupted before doing its work returned nil", args)
			}
		})
	}
}

func TestWatchStopKeepsEarlierCycleFailure(t *testing.T) {
	api := newPollingStopAPI(t, 2, 1)
	_, err := api.runUntilBlocked(t, "watch", "items", "--interval", "10s")
	if err == nil || !strings.Contains(err.Error(), "watch stopped after a failed sync cycle") {
		t.Fatalf("err = %v, want the first cycle's failure", err)
	}
	if strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("err = %v, want the earlier failure, not the stop", err)
	}
}

func TestWatchStopKeepsInterruptedAppliedWorkflow(t *testing.T) {
	// Request 1 is the cycle's sync, request 2 the workflow step's.
	api := newPollingStopAPI(t, 2, 0)
	spec := writeWorkflowRunTestSpec(t, workflowRunSpec{Steps: []workflowRunStepSpec{{Args: []string{"sync", "--resources", "items"}}}})
	_, err := api.runUntilBlocked(t, "watch", "items", "--interval", "10s", "--yes", "--workflow", spec)
	if err == nil || !strings.Contains(err.Error(), "triggered workflow failed") {
		t.Fatalf("err = %v, want the interrupted applied run reported", err)
	}
}
