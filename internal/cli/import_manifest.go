// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The reviewable-import manifest — the
// editable contract between `import resolve` (scan -> resolved proposals) and
// `import apply` (create items / attach files through the mutation engine).

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"zotio/internal/client"
)

const importManifestSchemaVersion = 2

// importManifestCollectionSchemaVersion marks a manifest that names a
// destination collection. Readers before it accept only 1 and 2 and would drop
// "collection" silently, creating unfiled items; stamping 3 makes them refuse
// the manifest instead. A manifest without a destination keeps version 2, so
// those readers still apply it.
const importManifestCollectionSchemaVersion = 3

type importDiscovery struct {
	Direction       string   `json:"direction,omitempty"`
	Provider        string   `json:"provider,omitempty"`
	CitedByKeys     []string `json:"cited_by_keys,omitempty"`
	Count           int      `json:"count,omitempty"`
	Mode            string   `json:"mode,omitempty"`
	Authors         []string `json:"authors,omitempty"`
	Query           string   `json:"query,omitempty"`
	Since           string   `json:"since,omitempty"`
	Until           string   `json:"until,omitempty"`
	OpenAlexWorkID  string   `json:"openalex_work_id,omitempty"`
	PublicationDate string   `json:"publication_date,omitempty"`
}

// importManifestEntry is one proposed import action a user can review and edit
// before applying.
type importManifestEntry struct {
	Path           string           `json:"path"`                      // absolute PDF path (for attach)
	Classification string           `json:"classification"`            // new|duplicate|attach_candidate|unidentified|unreadable
	Action         string           `json:"action"`                    // create|attach|recognize|skip
	IdentifierType string           `json:"identifier_type,omitempty"` // e.g. doi
	Identifier     string           `json:"identifier,omitempty"`
	MatchedKey     string           `json:"matched_key,omitempty"` // existing item key for attach
	Title          string           `json:"title,omitempty"`
	Item           map[string]any   `json:"item,omitempty"` // resolved item to create
	Status         string           `json:"status"`         // resolved|unresolved
	Note           string           `json:"note,omitempty"`
	Discovery      *importDiscovery `json:"discovery,omitempty"`
	// Collection overrides the manifest's default destination for this entry;
	// empty means the manifest (or `import apply --to`) default.
	Collection string `json:"collection,omitempty"`
	// LibraryMatch names why a skip was decided against the library the
	// manifest was resolved for when no item key records it ("title": the
	// library holds a work of that title). Such a skip is library-relative;
	// a skip of a duplicate within the manifest is not.
	LibraryMatch string `json:"library_match,omitempty"`
}

// importManifest is the full reviewable plan.
type importManifest struct {
	SchemaVersion int `json:"schema_version"`
	// Library is the users/<id> or groups/<id> library the manifest was
	// resolved against: matched keys, duplicate decisions and collection keys
	// are true only there. Optional, so a manifest without it keeps the schema
	// version older readers accept; they ignore it and apply as before.
	Library string                `json:"library,omitempty"`
	Dir     string                `json:"dir,omitempty"`
	Entries []importManifestEntry `json:"entries"`
	// Collection is the default destination collection key for created items.
	Collection string `json:"collection,omitempty"`
	// Truncated is set by `import resolve --limit` when more PDFs existed than
	// the limit allowed.
	Truncated bool `json:"truncated,omitempty"`
}

// importManifestLibraryUse is the library-relative content of a manifest that
// zotio checks, grouped by what decides the library it must match. Only the
// operations the run will perform count: an attach that --attach-mode none
// turns into a no-op adds nothing, and a skip writes nothing. Saves of the
// desktop connector (recognize, --fetch-pdf, stored creates it takes) are not
// checked: nothing zotio holds proves which account desktop is signed in to.
type importManifestLibraryUse struct {
	// decisions: skips decided against the library (by item key, as a
	// duplicate, or by title). They write nothing, so they are checked
	// offline against the library the command reads.
	decisions bool
	// web: Web API writes, attaches to matched items and Web creates filed
	// into collections, checked against the library the write client writes
	// to.
	web bool
}

func (u importManifestLibraryUse) any() bool { return u.decisions || u.web }

// importManifestLibraryContent finds the checked library-relative content of
// a manifest for one run: a skip decided against the library; an attach to an
// existing item (unless --attach-mode none makes it a no-op); a destination
// collection key (the entry's own, the item's item.collections, or the
// manifest default unless --to replaces it) of a create the Web API saves.
// Stored creates count only once the probed route is the Web API. A manifest
// of create entries without collection keys is portable.
func importManifestLibraryContent(m importManifest, run importApplyLibraryCheck) importManifestLibraryUse {
	defaultKey := ""
	if !run.defaultReplaced {
		defaultKey = strings.TrimSpace(m.Collection)
	}
	var use importManifestLibraryUse
	for _, entry := range m.Entries {
		switch entry.Action {
		case "attach":
			if entry.MatchedKey != "" && run.attachMode != "none" {
				use.web = true
			}
		case "skip":
			if entry.MatchedKey != "" || entry.Classification == "duplicate" || entry.LibraryMatch != "" {
				use.decisions = true
			}
		case "create":
			if !importApplyCreates(entry) || run.fetchPDF || (run.attachMode == "stored" && run.storedCreateVia != "web") {
				continue
			}
			if strings.TrimSpace(entry.Collection) != "" || defaultKey != "" || len(importItemCollectionKeys(entry.Item)) > 0 {
				use.web = true
			}
		}
	}
	return use
}

// manifestLibraryRelative reports whether the manifest holds any content that
// is true only of the library it was resolved against, whatever a later run
// does with it.
func manifestLibraryRelative(m importManifest) bool {
	return importManifestLibraryContent(m, importApplyLibraryCheck{attachMode: "linked-file"}).any()
}

const importManifestUnboundWarning = "the manifest is not bound to a library, and its matched items, duplicate decisions or collection keys are true only of the library it was resolved against; run import resolve again against this library to bind it"

// checkImportManifestLibrary refuses a bound manifest when current, the
// library that what (one part of its content) goes to, is known and differs.
// An unknown current library ("") proceeds as before.
func checkImportManifestLibrary(m importManifest, current, what string) error {
	if m.Library == "" || current == "" || current == m.Library {
		return nil
	}
	return usageErr(fmt.Errorf("the manifest was resolved against library %s, but %s go to library %s; its matched items, duplicate decisions and collection keys name objects of %s, so run import resolve on the PDFs again against %s", m.Library, what, current, m.Library, current))
}

// importApplyLibraryCheck is what the manifest check needs to know about the
// run: whether --to replaces the manifest default, the flags and probed route
// that choose where each create is saved, and whether it applies (an apply
// checks its Web writes against the write client, once that exists).
type importApplyLibraryCheck struct {
	defaultReplaced bool
	attachMode      string
	fetchPDF        bool
	storedCreateVia string
	apply           bool
}

// unidentifiedImportManifestLibrary is the warning for a bound manifest whose
// content goes to a library zotio cannot identify: it proceeds unchecked.
func unidentifiedImportManifestLibrary(m importManifest, what string) string {
	return fmt.Sprintf("the manifest is bound to library %s, but zotio cannot identify the library %s, so they proceed unchecked", m.Library, what)
}

// validateImportManifestLibrary checks a bound manifest before anything of it
// is resolved, with no network: skips against the library the command reads
// (--group or the base URL's library, else the local mirror's), Web writes
// against an explicit Web target (--group, or a Web base URL's library). The
// write target of the desktop base is the API key's owner, which
// checkImportManifestWriteClient compares once the write client exists. It
// returns a warning for an unbound manifest with such content, and for each
// part of a bound one whose library cannot be identified.
func validateImportManifestLibrary(ctx context.Context, flags *rootFlags, m importManifest, run importApplyLibraryCheck) ([]string, error) {
	use := importManifestLibraryContent(m, run)
	if !use.any() {
		return nil, nil
	}
	if m.Library == "" {
		return []string{importManifestUnboundWarning}, nil
	}
	var warnings []string
	if use.decisions {
		const what = "the duplicate decisions are checked against (the library this command reads)"
		current, err := explicitLibraryIdentityFor(flags.configPath, flags.group)
		if err != nil {
			return nil, err
		}
		if current == "" {
			var mirrorWarning string
			if current, mirrorWarning, err = flags.readLibraryIdentityOrMirror(ctx); err != nil {
				return nil, err
			}
			if mirrorWarning != "" {
				warnings = append(warnings, mirrorWarning)
			}
		}
		if err := checkImportManifestLibrary(m, current, "the duplicate decisions (checked against the library this command reads)"); err != nil {
			return nil, err
		}
		if current == "" {
			warnings = append(warnings, unidentifiedImportManifestLibrary(m, what))
		}
	}
	if use.web {
		current, err := flags.explicitWebWriteLibrary()
		if err != nil {
			return nil, err
		}
		if err := checkImportManifestLibrary(m, current, "the Web API writes"); err != nil {
			return nil, err
		}
		if current == "" && !run.apply {
			warnings = append(warnings, unidentifiedImportManifestLibrary(m, "the Web API writes go to (the API key's owner, resolved only when they run)"))
		}
	}
	return warnings, nil
}

// checkImportManifestWriteClient compares a bound manifest's Web writes with
// the library of the write client that performs them, after that client
// resolved its route and before the first write. The client is the one the
// run uses, so the library checked is the library written. A client whose
// library is unknown proceeds with the returned warning.
func checkImportManifestWriteClient(m importManifest, run importApplyLibraryCheck, writeClient *client.Client) (string, error) {
	if m.Library == "" || !importManifestLibraryContent(m, run).web {
		return "", nil
	}
	current := writeClientLibrary(writeClient)
	if current == "" {
		return unidentifiedImportManifestLibrary(m, "the Web API writes go to"), nil
	}
	return "", checkImportManifestLibrary(m, current, "the Web API writes")
}

// manifestActionForStatus maps a scan classification to its default action:
// new -> create, attach_candidate -> attach, unidentified -> recognize, duplicate -> skip.
func manifestActionForStatus(status string) string {
	switch status {
	case "new":
		return "create"
	case "attach_candidate":
		return "attach"
	case "unidentified":
		return "recognize"
	default:
		return "skip"
	}
}

// readImportManifest reads a manifest from a file path, or from stdin when path
// is "-". stdin is the command's reader rather than os.Stdin: under a stdio MCP
// server the process's stdin is the JSON-RPC transport, and consuming it would
// corrupt the session. It validates the schema version.
func readImportManifest(path string, stdin io.Reader) (importManifest, error) {
	var r io.Reader
	if path == "-" {
		if stdin == nil {
			return importManifest{}, fmt.Errorf("reading manifest from stdin: no input stream available")
		}
		r = stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return importManifest{}, usageErr(fmt.Errorf("opening manifest: %w", err))
		}
		defer f.Close()
		r = f
	}
	data, err := readCappedExternalBody(r, 64<<20)
	if err != nil {
		return importManifest{}, fmt.Errorf("reading manifest: %w", err)
	}
	// The decoder would turn every other byte into a replacement character.
	if !utf8.Valid(data) {
		return importManifest{}, usageErr(fmt.Errorf("the manifest is not valid UTF-8; save it as UTF-8 and try again"))
	}
	data = bytes.TrimPrefix(data, []byte(utf8BOM))
	var m importManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return importManifest{}, usageErr(fmt.Errorf("parsing manifest: %w", err))
	}
	if m.SchemaVersion != 1 && m.SchemaVersion != importManifestSchemaVersion && m.SchemaVersion != importManifestCollectionSchemaVersion {
		return importManifest{}, usageErr(fmt.Errorf("unsupported manifest schema_version %d (want 1, %d, or %d)", m.SchemaVersion, importManifestSchemaVersion, importManifestCollectionSchemaVersion))
	}
	for i, entry := range m.Entries {
		switch entry.Action {
		case "create", "attach", "recognize", "skip":
		default:
			return importManifest{}, usageErr(fmt.Errorf("manifest entry %d has action %q; want create, attach, recognize, or skip", i+1, entry.Action))
		}
	}
	return m, nil
}

// writeImportManifest writes the manifest as indented JSON. A manifest that
// names a destination collection is stamped with the version older readers
// refuse.
func writeImportManifest(w io.Writer, m importManifest) error {
	if manifestNamesCollection(m) {
		m.SchemaVersion = importManifestCollectionSchemaVersion
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(m)
}

// manifestNamesCollection reports whether the manifest or any entry sets a
// destination collection.
func manifestNamesCollection(m importManifest) bool {
	if strings.TrimSpace(m.Collection) != "" {
		return true
	}
	for _, entry := range m.Entries {
		if strings.TrimSpace(entry.Collection) != "" {
			return true
		}
	}
	return false
}
