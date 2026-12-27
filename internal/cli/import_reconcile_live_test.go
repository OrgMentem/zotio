// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zotio/internal/client"
	"zotio/internal/config"
)

func TestReconcilePendingPair(t *testing.T) {
	started := time.Date(2025, 4, 2, 11, 30, 0, 0, time.UTC)
	const source = "https://example.org/paper.pdf"
	const digest = "abcdef0123456789abcdef0123456789"
	for _, scenario := range []string{
		"only dispatch pair", "prior", "before dispatch", "later parent", "later child", "bad timestamp",
		"different DOI", "different title", "different type", "different URL", "different MD5", "linked",
		"wrong owner", "wrong parent library", "wrong child library", "missing snapshot", "bad digest",
		"ambiguous children", "ambiguous parents", "truncated children", "malformed trailing row",
	} {
		t.Run(scenario, func(t *testing.T) {
			p := &importApplyPending{
				importFilePending: importFilePending{StartedAt: started.Format(time.RFC3339)},
				Library:           "users/42",
				PriorParents:      map[string]bool{"PRIRKEY2": true},
				CreatedAfter:      started.Add(-recentItemClockSkew),
				SourceURL:         source,
				FileMD5:           digest,
			}
			entry := &importApplyStoredEntry{item: map[string]any{"title": "Paper", "itemType": "journalArticle", "DOI": "10.1234/a"}}
			parent := maps.Clone(entry.item)
			parent["dateAdded"] = started
			child := map[string]any{
				"itemType": "attachment", "dateAdded": started.Add(time.Second), "parentItem": "PARENT22",
				"url": source, "md5": digest, "linkMode": "imported_url",
			}
			row := func(key string, data map[string]any) map[string]any {
				return map[string]any{"key": key, "data": data, "library": map[string]any{"type": "user", "id": 42}}
			}
			top := []any{row("PARENT22", parent)}
			children := []any{row("ATTACH22", child)}
			later := started.Add(time.Hour)
			switch scenario {
			case "only dispatch pair":
				copyData := maps.Clone(parent)
				copyData["dateAdded"] = later
				top = []any{row("LATER222", copyData), row("PRIRKEY2", parent), top[0]}
			case "prior":
				p.PriorParents["PARENT22"] = true
			case "before dispatch":
				parent["dateAdded"] = started.Add(-time.Second)
			case "later parent":
				parent["dateAdded"], child["dateAdded"] = later, later
			case "later child":
				child["dateAdded"] = later
			case "bad timestamp":
				p.StartedAt = "invalid"
			case "different DOI":
				parent["DOI"] = "10.1234/b"
			case "different title":
				parent["title"] = "Other"
			case "different type":
				parent["itemType"] = "book"
			case "different URL":
				child["url"] = source + "?other"
			case "different MD5":
				child["md5"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			case "linked":
				child["linkMode"] = "linked_url"
			case "wrong owner":
				child["parentItem"] = "PARENT33"
			case "wrong parent library":
				top[0].(map[string]any)["library"] = map[string]any{"type": "user", "id": 43}
			case "wrong child library":
				children[0].(map[string]any)["library"] = map[string]any{"type": "group", "id": 42}
			case "missing snapshot":
				p.PriorParents = nil
			case "bad digest":
				p.FileMD5, child["md5"] = "bad", "bad"
			case "ambiguous children":
				children = append(children, row("ATTACH33", child))
			case "ambiguous parents":
				top = append(top, row("PARENT33", parent))
			case "malformed trailing row":
				top = append(top, row("PARENT33", map[string]any{"dateAdded": "unknown"}))
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected method %s", r.Method)
				}
				switch r.URL.Path {
				case "/users/0/items/top":
					_ = json.NewEncoder(w).Encode(top)
				case "/users/0/items/PARENT22/children":
					if scenario == "truncated children" {
						w.Header().Set("Total-Results", "2")
					}
					_ = json.NewEncoder(w).Encode(children)
				case "/users/0/items/PARENT33/children":
					other := maps.Clone(child)
					other["parentItem"] = "PARENT33"
					_ = json.NewEncoder(w).Encode([]any{row("ATTACH33", other)})
				default:
					t.Errorf("unexpected read %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			c := client.New(&config.Config{BaseURL: srv.URL + "/users/0"}, 5*time.Second, 0)
			got, err := reconcilePendingPair(c, entry, p)
			if scenario == "only dispatch pair" {
				want := storedImportReceipt{ParentKey: "PARENT22", AttachmentKey: "ATTACH22", FileMD5: digest, Library: "users/42"}
				if err != nil || got != want {
					t.Fatalf("got %+v, %v; want %+v", got, err, want)
				}
			} else if err == nil || got != (storedImportReceipt{}) {
				t.Fatalf("inconclusive evidence returned %+v, %v", got, err)
			}
		})
	}
}
