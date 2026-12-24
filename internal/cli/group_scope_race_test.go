// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestActiveGroupIDIsRaceFreeAgainstConcurrentGroupScopeWrites drives writers
// and readers concurrently to expose torn composite reads. Writers cycle
// through the empty scope as well so torn values like data-group-.db,
// group:, journal-group-, groups/, and cross-scope hybrids are structurally
// observable. Every observed value must be exactly a complete personal or
// group form.
func TestActiveGroupIDIsRaceFreeAgainstConcurrentGroupScopeWrites(t *testing.T) {
	restore := SnapshotGlobals()
	defer restore()

	dataDir := t.TempDir()
	t.Setenv("ZOTERO_DATA_DIR", dataDir)
	t.Setenv("ZOTERO_GROUP", "")
	t.Setenv("ZOTIO_DEMO", "")
	t.Setenv("HOME", t.TempDir())

	allowed := map[string]bool{
		filepath.Join(dataDir, "data.db"):             true,
		filepath.Join(dataDir, "data-group-11111.db"): true,
		filepath.Join(dataDir, "data-group-22222.db"): true,
	}

	const iterations = 800

	var wg sync.WaitGroup
	errCh := make(chan string, 256)

	// Cycle through personal and group scopes while readers use the active group.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ids := []string{"", "11111", "22222"}
		for range iterations {
			for _, id := range ids {
				setActiveGroupID(id)
			}
		}
	}()

	isAllowed := func(s string, allowedSet map[string]bool) bool {
		return allowedSet[s]
	}

	isTorn := func(s string) bool {
		if s == "data-group-.db" || s == "group:" || s == "journal-group-" || s == "groups/" {
			return true
		}
		if strings.Contains(s, "data-group-.db") {
			return true
		}
		return false
	}

	const readers = 4
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				id := activeGroupIDLocked()
				if id != "" && id != "11111" && id != "22222" {
					select {
					case errCh <- "activeGroupIDLocked()=" + id + " not in allowed set":
					default:
					}
				}
				if isTorn(id) {
					select {
					case errCh <- "activeGroupIDLocked()=" + id + " is torn value":
					default:
					}
				}

				p, err := defaultDBPath("zotio")
				if err != nil {
					select {
					case errCh <- "DefaultDBPath error: " + err.Error():
					default:
					}
					continue
				}
				if isTorn(p) {
					select {
					case errCh <- "DefaultDBPath=" + p + " is torn value":
					default:
					}
				}
				if !isAllowed(p, allowed) {
					select {
					case errCh <- "DefaultDBPath=" + p + " not in allowed set":
					default:
					}
				}

				jd, err := journalDir()
				if err != nil {
					select {
					case errCh <- "journalDir error: " + err.Error():
					default:
					}
					continue
				}
				jBase := filepath.Base(jd)
				if jBase != "journal" && jBase != "journal-group-11111" && jBase != "journal-group-22222" {
					select {
					case errCh <- "journalDir base=" + jBase + " not in allowed set; full=" + jd:
					default:
					}
				}
				if isTorn(jBase) || jBase == "journal-group-" {
					select {
					case errCh <- "journalDir base=" + jBase + " is torn value":
					default:
					}
				}

				lib := currentJournalLibrary()
				if lib != "user" && lib != "group:11111" && lib != "group:22222" {
					select {
					case errCh <- "currentJournalLibrary()=" + lib + " not in allowed set":
					default:
					}
				}
				if lib == "group:" {
					select {
					case errCh <- "currentJournalLibrary()=group: is torn value":
					default:
					}
				}

				seg := zoteroLibrarySegmentFor(activeGroupIDLocked())
				if seg != "library" && seg != "groups/11111" && seg != "groups/22222" {
					select {
					case errCh <- "active library segment=" + seg + " not in allowed set":
					default:
					}
				}
				if seg == "groups/" {
					select {
					case errCh <- "active library segment=groups/ is torn value":
					default:
					}
				}

				vid := vaultLibraryIDFor(activeGroupIDLocked(), nil)
				if vid != "" && vid != "groups/11111" && vid != "groups/22222" {
					if !strings.HasPrefix(vid, "users/") {
						select {
						case errCh <- "vaultLibraryIDFor()=" + vid + " not in allowed set":
						default:
						}
					}
				}
				if vid == "groups/" {
					select {
					case errCh <- "vaultLibraryIDFor()=groups/ is torn value":
					default:
					}
				}

				uri, _, libScope, err := zoteroDeepLink("item", "ABC123")
				if err != nil {
					select {
					case errCh <- "zoteroDeepLink error: " + err.Error():
					default:
					}
					continue
				}
				if libScope != "personal" && libScope != "group:11111" && libScope != "group:22222" {
					select {
					case errCh <- "zoteroDeepLink libScope=" + libScope + " not in allowed set":
					default:
					}
				}
				if libScope == "group:" {
					select {
					case errCh <- "zoteroDeepLink libScope=group: is torn value":
					default:
					}
				}
				expectedSeg := "library"
				if strings.HasPrefix(libScope, "group:") {
					expectedSeg = "groups/" + strings.TrimPrefix(libScope, "group:")
				}
				if !strings.Contains(uri, expectedSeg) {
					select {
					case errCh <- "zoteroDeepLink mismatch: libScope=" + libScope + " uri=" + uri + " expected segment " + expectedSeg:
					default:
					}
				}
				if strings.Contains(uri, "groups/") && libScope == "personal" {
					select {
					case errCh <- "zoteroDeepLink mismatch: personal scope but uri has groups/: " + uri:
					default:
					}
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("race invariant violated: %s", msg)
	}
}
