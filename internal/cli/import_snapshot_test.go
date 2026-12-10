// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"zotio/internal/mutation"
)

type snapshotTestResponse struct {
	mutation.Envelope
	Snapshot snapshotImportSummary `json:"snapshot"`
}

func runSnapshotTestCLI(t *testing.T, args ...string) (snapshotTestResponse, error) {
	t.Helper()
	root := RootCmd()
	root.SilenceErrors, root.SilenceUsage = true, true
	root.SetArgs(append(args, "--json"))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := ExecuteRootInProcess(t.Context(), root)
	var out snapshotTestResponse
	if stdout.Len() > 0 {
		if jsonErr := json.Unmarshal(stdout.Bytes(), &out); jsonErr != nil {
			t.Fatalf("decode CLI output: %v (run error %v); stdout=%s stderr=%s", jsonErr, err, stdout.String(), stderr.String())
		}
	}
	if err != nil {
		err = fmt.Errorf("%w; stderr=%s", err, stderr.String())
	}
	return out, err
}

type snapshotTestRequest struct {
	method, library, resource string
	body                      []map[string]any
}

type snapshotTestServer struct {
	mu            sync.Mutex
	log           []snapshotTestRequest
	objects       map[string]map[string]map[string]map[string]any // library -> resource -> key -> data
	rejections    map[string]int
	itemPost      int
	failAt        int
	commitError   bool
	shortItemPage bool
	missingTotal  string
	version       int
	failureStatus int
	racingItems   map[string]map[string]any
	listVersion   func(string, *http.Request) string
}

func newSnapshotTestServer(t *testing.T) *snapshotTestServer {
	t.Helper()
	s := &snapshotTestServer{objects: make(map[string]map[string]map[string]map[string]any), rejections: make(map[string]int), version: 100}
	server := httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	t.Cleanup(server.Close)
	setMutationCLIEndpoint(t, server.URL+"/users/61")
	t.Setenv("ZOTERO_HOME", t.TempDir())
	t.Setenv("ZOTERO_DATA_DIR", "")
	t.Setenv("ZOTIO_VERIFY", "")
	return s
}

func (s *snapshotTestServer) resource(library, resource string) map[string]map[string]any {
	if s.objects[library] == nil {
		s.objects[library] = make(map[string]map[string]map[string]any)
	}
	if s.objects[library][resource] == nil {
		s.objects[library][resource] = make(map[string]map[string]any)
	}
	return s.objects[library][resource]
}

func (s *snapshotTestServer) seed(library, resource string, records ...map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		s.resource(library, resource)[record["key"].(string)] = maps.Clone(record)
	}
}

func (s *snapshotTestServer) records(library, resource string) map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.resource(library, resource))
}

func (s *snapshotTestServer) requests() []snapshotTestRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

func (s *snapshotTestServer) clearLog() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = nil
}

func (s *snapshotTestServer) setFailure(failAt int, commitError bool, rejections map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failAt, s.commitError, s.rejections = failAt, commitError, rejections
}

func (s *snapshotTestServer) posts() []snapshotTestRequest {
	log := s.requests()
	return slices.DeleteFunc(log, func(req snapshotTestRequest) bool { return req.method != http.MethodPost })
}

func (s *snapshotTestServer) serveHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.TrimPrefix(req.URL.Path, "/"), "/")
	children := len(parts) == 5 && parts[2] == "items" && parts[4] == "children"
	if len(parts) < 3 || len(parts) > 4 && !children || (parts[0] != "users" && parts[0] != "groups") ||
		!slices.Contains(snapshotImportResources[:], parts[2]) {
		http.Error(w, "unknown endpoint", http.StatusNotFound)
		return
	}
	library, resource := strings.Join(parts[:2], "/"), parts[2]
	objects := s.resource(library, resource)
	s.log = append(s.log, snapshotTestRequest{method: req.Method, library: library, resource: resource})
	var key string
	if len(parts) == 4 {
		key = parts[3]
	}
	switch req.Method {
	case http.MethodGet:
		if children {
			rows := make([]map[string]any, 0)
			for _, obj := range objects {
				if obj["parentItem"] == parts[3] && snapshotFieldEqual("deleted", obj["deleted"], 0) {
					rows = append(rows, snapshotTestWire(library, obj))
				}
			}
			w.Header().Set("Total-Results", strconv.Itoa(len(rows)))
			w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
			_ = json.NewEncoder(w).Encode(rows)
			return
		}
		if key != "" {
			if obj := objects[key]; obj != nil {
				w.Header().Set("Last-Modified-Version", fmt.Sprint(obj["version"]))
				_ = json.NewEncoder(w).Encode(snapshotTestWire(library, obj))
			} else {
				http.Error(w, "missing key", http.StatusNotFound)
			}
			return
		}
		s.list(w, req, library, resource, objects)
	case http.MethodPost:
		var body []map[string]any
		if key != "" || json.NewDecoder(req.Body).Decode(&body) != nil || len(body) == 0 || len(body) > 50 {
			http.Error(w, "invalid object batch", http.StatusBadRequest)
			return
		}
		s.log[len(s.log)-1].body = body
		s.post(w, library, resource, objects, body)
	case http.MethodPatch:
		obj := objects[key]
		if obj == nil || fmt.Sprint(obj["version"]) != req.Header.Get("If-Unmodified-Since-Version") {
			http.Error(w, "stale version", http.StatusPreconditionFailed)
			return
		}
		var patch map[string]any
		if json.NewDecoder(req.Body).Decode(&patch) != nil {
			http.Error(w, "invalid patch", http.StatusBadRequest)
			return
		}
		updated := maps.Clone(obj)
		maps.Copy(updated, patch)
		s.version++
		updated["version"] = s.version
		objects[key] = updated
		w.Header().Set("Last-Modified-Version", strconv.Itoa(s.version))
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
	}
}

func (s *snapshotTestServer) list(w http.ResponseWriter, req *http.Request, library, resource string, objects map[string]map[string]any) {
	q := req.URL.Query()
	keys := slices.Sorted(maps.Keys(objects))
	if terms := q.Get("itemKey"); terms != "" {
		wanted := strings.Split(terms, ",")
		if resource != "items" || len(wanted) > 50 {
			http.Error(w, "only item lists accept at most 50 keys", http.StatusBadRequest)
			return
		}
		keys = slices.DeleteFunc(keys, func(key string) bool { return !slices.Contains(wanted, key) })
	}
	if resource == "items" && q.Get("includeTrashed") != "1" {
		keys = slices.DeleteFunc(keys, func(key string) bool { return !snapshotFieldEqual("deleted", objects[key]["deleted"], 0) })
	}
	start, _ := strconv.Atoi(q.Get("start"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	start = min(start, len(keys))
	if resource != "items" {
		limit = min(limit, 17)
	} else if s.shortItemPage && start == 0 {
		limit = 1
	}
	end := min(start+limit, len(keys))
	rows := make([]map[string]any, 0, end-start)
	for _, key := range keys[start:end] {
		rows = append(rows, snapshotTestWire(library, objects[key]))
	}
	if s.missingTotal != resource {
		w.Header().Set("Total-Results", strconv.Itoa(len(keys)))
	}
	version := strconv.Itoa(s.version)
	if s.listVersion != nil {
		version = s.listVersion(resource, req)
	}
	if version != "" {
		w.Header().Set("Last-Modified-Version", version)
	}
	_ = json.NewEncoder(w).Encode(rows)
}

func (s *snapshotTestServer) post(w http.ResponseWriter, library, resource string, objects map[string]map[string]any, body []map[string]any) {
	fail := false
	if resource == "items" {
		s.itemPost++
		fail = s.itemPost == s.failAt
	}
	if fail && !s.commitError {
		status := s.failureStatus
		if status == 0 {
			status = http.StatusInternalServerError
		}
		http.Error(w, "failed before commit", status)
		return
	}
	if resource == "items" {
		for _, patch := range body {
			key, _ := patch["key"].(string)
			if concurrent := s.racingItems[key]; concurrent != nil {
				objects[key] = concurrent
				delete(s.racingItems, key)
			}
		}
	}
	presentBefore := maps.Clone(objects)
	result := map[string]map[string]any{"successful": {}, "failed": {}}
	for i, patch := range body {
		index := strconv.Itoa(i)
		key, _ := patch["key"].(string)
		version, supplied := intFromJSONValue(patch["version"])
		current := presentBefore[key]
		currentVersion, _ := intFromJSONValue(current["version"])
		reject := s.rejections[key]
		if !supplied || !validSnapshotKey(key) || version != currentVersion {
			reject = http.StatusPreconditionFailed
		}
		for _, field := range []string{"parentCollection", "parentItem"} {
			if parent := stringFromMap(patch, field); parent != "" && presentBefore[parent] == nil {
				reject = http.StatusConflict
			}
		}
		if memberships, _ := patch["collections"].([]any); len(memberships) > 0 {
			for _, membership := range memberships {
				if s.resource(library, "collections")[membership.(string)] == nil {
					reject = http.StatusConflict
				}
			}
		}
		if reject != 0 {
			result["failed"][index] = map[string]any{"key": key, "code": reject, "message": "fake rejected " + key}
			continue
		}
		updated := maps.Clone(patch)
		if current != nil {
			updated = maps.Clone(current)
			maps.Copy(updated, patch)
		}
		s.version++
		updated["version"] = s.version
		objects[key] = updated
		result["successful"][index] = snapshotTestWire(library, updated)
	}
	if fail {
		http.Error(w, "failed after commit", http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(result)
}
