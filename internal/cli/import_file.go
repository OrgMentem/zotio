// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"zotio/internal/connector"
	"zotio/internal/mutation"
)

const importFileBatchSize = 50

func importFileFailureIndexes(failures map[string]batchWriteFailure, offset int) map[string]batchWriteFailure {
	if offset == 0 || len(failures) == 0 {
		return failures
	}

	offsetFailures := make(map[string]batchWriteFailure, len(failures))
	for index, failure := range failures {
		itemIndex, err := strconv.Atoi(index)
		if err != nil {
			offsetFailures[index] = failure
			continue
		}
		offsetFailures[strconv.Itoa(itemIndex+offset)] = failure
	}
	return offsetFailures
}

var bibTeXEntryStartPattern = regexp.MustCompile(`(?is)@([a-zA-Z]+)\s*\{`)
var bibTeXAuthorSplitPattern = regexp.MustCompile(`(?i)\s+and\s+`)

func newImportFileCmd(flags *rootFlags) *cobra.Command {
	var flagFormat string
	var flagCollection string
	var flagReimport bool

	cmd := &cobra.Command{
		Use:   "file <path>",
		Short: "Import items from BibTeX, RIS, or CSL JSON",
		Long: `Import items from a BibTeX, RIS, or CSL JSON file.

The import previews by default and writes only under --yes; --dry-run always
wins over --yes. Every parsed record counts against --max-changes.

Records are posted in batches, so a record Zotero rejects cannot un-submit the
records sent alongside it. Every record therefore reports its own outcome
instead of the run stopping at the first rejection.

Connector imports keep a replay guard until the completed run is journaled and
rendered. An interrupted run refuses to import the same file again unless you
check the library and explicitly pass --reimport.`,
		Annotations: map[string]string{"zotio:method": "POST", "zotio:path": "/items"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			content, err := os.ReadFile(filePath)
			if err != nil {
				return usageErr(fmt.Errorf("reading import file: %w", err))
			}
			if err := validateImportDestination(flagCollection); err != nil {
				return err
			}

			format := strings.ToLower(strings.TrimSpace(flagFormat))
			if format == "" {
				format = detectImportFileFormat(filePath)
				if format == "" {
					extension := filepath.Ext(filePath)
					if extension == "" {
						extension = "no extension"
					}
					return usageErr(fmt.Errorf("cannot infer import format from %q (%s; recognized extensions: .bib, .ris, .json): use --format bibtex, ris, or csljson", filePath, extension))
				}
			}
			if flags.via != "connector" {
				switch format {
				case "bibtex", "ris":
				case "csljson":
					return usageErr(fmt.Errorf("CSL JSON import requires Zotero's translator; re-run with --via connector"))
				default:
					return usageErr(fmt.Errorf("unknown format %q: use --format bibtex, ris, or csljson", format))
				}
			}

			if flags.via == "connector" {
				return importFileViaConnector(cmd, flags, filePath, content, format, flagCollection, flagReimport)
			}
			items, err := parseImportFileItems(string(content), format, flagCollection)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return fmt.Errorf("no items found in %s", filePath)
			}

			batch := newImportFileBatch(flags, items)
			ops := make([]mutation.Op, 0, len(items))
			for i := range items {
				index := i
				ops = append(ops, mutation.Op{
					ID:      fmt.Sprintf("import.file:%03d", index+1),
					Key:     importFileRecordKey(items[index], index),
					Kind:    "item_create",
					Changes: []mutation.Change{{Field: "item", Add: items[index]}},
					Dispatched: func() bool {
						return batch.executed[index-index%importFileBatchSize]
					},
					Apply: func() (string, any, error) {
						return batch.apply(index)
					},
				})
			}

			// Records travel to Zotero in batches, so stopping at the first
			// rejection would report already-submitted records as unattempted
			// and invite a duplicating re-import. Every record reports instead.
			env, runErr := runMutation(cmd.Context(), flags, "import.file", ops, func(o *mutation.Options) {
				o.ContinueOnError = true
			})
			if runErr != nil && env.Result != nil && env.Result.Summary.Failed > 0 && !isJournalBarrier(runErr) {
				// Zotero answers a batched write with HTTP 200 even when it
				// rejected elements; that stays exit 13, not a hard failure.
				// The journal barrier keeps its exit 9.
				runErr = degradedErr(runErr)
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
	cmd.Flags().StringVar(&flagFormat, "format", "", "Input format (bibtex, ris, csljson; csljson requires --via connector)")
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add imported items to")
	cmd.Flags().BoolVar(&flagReimport, "reimport", false, "With --via connector, import again even though an earlier import of this exact file was never confirmed and may have committed")

	return cmd
}

// importFileRecordKey labels an operation with the record's title so a preview
// is readable; parsed records have no Zotero key yet.
func importFileRecordKey(item map[string]any, index int) string {
	if title, ok := item["title"].(string); ok && strings.TrimSpace(title) != "" {
		return strings.TrimSpace(title)
	}
	return fmt.Sprintf("record %d", index+1)
}

// importFileBatch posts parsed records in Zotero's batch size while the mutation
// engine still reports one result per record: the first record of a batch issues
// the request, and the rest read their outcome from the cached response. Zotero
// reports per-element rejections inside an HTTP 200, so a rejected record is
// mapped back onto exactly the record that produced it.
type importFileBatch struct {
	flags    *rootFlags
	items    []map[string]any
	client   importApplyPoster
	executed map[int]bool
	failed   map[int]batchWriteFailure
	fatal    map[int]error
	keys     map[int]string
	// ambiguous marks a batch window whose outcome Zotero may have committed:
	// the response was lost after dispatch, or the server rejected the batch's
	// replayed write token. Every Apply in that window reports the same
	// committed conflict instead of "applied". A rerun sends the same token,
	// which Zotero refuses only if it finished the earlier request.
	ambiguous map[int]error
	// envelope marks a batch window whose 2xx body was not the batch envelope:
	// no record in that window has a proven outcome, so every Apply there
	// reports the same unknown-outcome error instead of "applied".
	envelope map[int]error
}

func newImportFileBatch(flags *rootFlags, items []map[string]any) *importFileBatch {
	return &importFileBatch{
		flags:     flags,
		items:     items,
		executed:  make(map[int]bool),
		failed:    make(map[int]batchWriteFailure),
		fatal:     make(map[int]error),
		keys:      make(map[int]string),
		ambiguous: make(map[int]error),
		envelope:  make(map[int]error),
	}
}

func (b *importFileBatch) apply(index int) (string, any, error) {
	start := index - index%importFileBatchSize
	if !b.executed[start] {
		b.executed[start] = true
		b.runBatch(start)
	}
	if err := b.fatal[index]; err != nil {
		return "failed", nil, err
	}
	if err := b.ambiguous[index]; err != nil {
		return "conflict", map[string]any{"via": "web", "committed": true, "outcome": "unknown", "message": err.Error()}, err
	}
	if err := b.envelope[index]; err != nil {
		return "conflict", map[string]any{"via": "web", "committed": true, "outcome": "unknown", "message": err.Error()}, err
	}
	if failure, ok := b.failed[index]; ok {
		if failure.Malformed {
			err := ambiguousCreateRefusal("import file", "record", fmt.Errorf("%s", failure.detail(strconv.Itoa(index))))
			return "conflict", map[string]any{"via": "web", "committed": true, "outcome": "unknown", "message": err.Error()}, err
		}
		return "failed", failure.detail(strconv.Itoa(index)), nil
	}
	if b.keys[index] == "" {
		err := ambiguousCreateRefusal("import file", "record", fmt.Errorf("could not read created item key from /items response"))
		return "conflict", map[string]any{"via": "web", "committed": true, "outcome": "unknown", "message": err.Error()}, err
	}
	return "applied", itemCreateAppliedReason("web", b.keys[index]), nil
}

func (b *importFileBatch) runBatch(start int) {
	end := min(start+importFileBatchSize, len(b.items))
	if b.client == nil {
		c, err := b.flags.newClient()
		if err != nil {
			b.failRange(start, end, err)
			return
		}
		b.client = c
	}
	// The token is a pure function of the batch payload, so rerunning the
	// same file replays the same token: a batch request Zotero already finished
	// is answered 412 instead of duplicated, and the window below reports the
	// committed conflict instead of inviting another replay.
	token := createBatchWriteToken("zotio.import.file", strconv.Itoa(start), b.items[start:end])
	data, _, err := b.client.PostWithHeaders("/items", b.items[start:end], map[string]string{"Zotero-Write-Token": token})
	if err != nil {
		if isCommittedCreateConflict(err) {
			ambiguousErr := ambiguousCreateRefusal("import file", fmt.Sprintf("the %d record(s) starting at record %d", end-start, start+1), err)
			for i := start; i < end; i++ {
				b.ambiguous[i] = ambiguousErr
			}
			return
		}
		b.failRange(start, end, classifyAPIError(err, b.flags))
		return
	}
	// A 2xx without the batch envelope proves nothing: it may be a proxy
	// error page, a singleton object, or truncated JSON. Decoding only Failed
	// would read all of those as zero failures and report every record
	// applied, so the envelope must be verified first.
	if envErr := checkBatchEnvelope(data, end-start); envErr != nil {
		envelopeErr := fmt.Errorf("import file: %w; the outcome of the %d record(s) in that request is unknown", envErr, end-start)
		for i := start; i < end; i++ {
			b.envelope[i] = envelopeErr
		}
		return
	}
	for position, key := range itemsCreateKeysByIndex(data) {
		if index, err := strconv.Atoi(position); err == nil {
			b.keys[start+index] = key
		}
	}
	for key, failure := range importFileFailureIndexes(decodeBatchWriteResponse(data).Failed, start) {
		index, convErr := strconv.Atoi(key)
		if convErr != nil {
			// Zotero returned a non-numeric element index; charge it to the
			// batch's first record rather than dropping the rejection.
			failure.Message = fmt.Sprintf("index %s: %s", key, failure.Message)
			b.failed[start] = failure
			continue
		}
		b.failed[index] = failure
	}
}

func (b *importFileBatch) failRange(start, end int, err error) {
	for i := start; i < end; i++ {
		b.fatal[i] = err
	}
}

// importFileViaConnector routes the file through the Zotero desktop translator.
// The connector translates the whole file in one session, so every locally
// counted record becomes an operation for previewing and --max-changes, and the
// first applied operation runs the session the rest report against.
func importFileViaConnector(cmd *cobra.Command, flags *rootFlags, filePath string, content []byte, format, collectionKey string, reimport bool) error {
	if format == "csljson" && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(string(content), utf8BOM)), "{") {
		return usageErr(fmt.Errorf("%s holds a single CSL JSON object: CSL JSON import needs a top-level array of items, so wrap it in [ ]", filePath))
	}
	records := countImportFileRecords(string(content), format)
	if records == 0 {
		return fmt.Errorf("no items found in %s", filePath)
	}
	session := &importFileConnectorSession{
		flags:         flags,
		content:       content,
		format:        format,
		collectionKey: collectionKey,
		records:       records,
		reimport:      reimport,
	}
	ops := make([]mutation.Op, 0, records)
	for index := range records {
		ops = append(ops, mutation.Op{
			ID:   fmt.Sprintf("import.file:connector:%03d", index+1),
			Key:  fmt.Sprintf("record %d", index+1),
			Kind: "item_create",
			Changes: []mutation.Change{{Field: "item", Add: map[string]any{
				"file":   filePath,
				"via":    "connector",
				"record": index + 1,
			}}},
			Dispatched: func() bool { return session.done },
			Apply: func() (string, any, error) {
				return session.apply(cmd, index)
			},
		})
	}

	// Every record shares the one desktop session, so an early conflict cannot
	// un-send the records behind it and they must not read as not_attempted.
	env, runErr := runMutation(cmd.Context(), flags, "import.file", ops, func(o *mutation.Options) {
		o.ContinueOnError = true
	})
	if session.sessionID != "" || session.ambiguousSession != "" {
		// Journal every dispatched record before a slow mirror refresh.
		refreshItemsFromLocalAPI(cmd.Context(), flags)
	}
	renderErr := renderMutationResult(cmd, flags, env, runErr, nil)
	journal, _ := env.Journal.(map[string]any)
	runID, _ := journal["run_id"].(string)
	// A canceled run or failed journal publication must retain the replay
	// guard, even when Zotero returned every key.
	if renderErr == nil && cmd.Context().Err() == nil && session.err == nil && runID != "" && session.pendingPath != "" {
		if err := retireImportIntent(session.pendingPath); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: cannot remove import replay guard %s: %v\n", session.pendingPath, err)
		}
	}
	return renderErr
}

// importFileConnectorSession performs the one-shot desktop translator import on
// the first applied operation and replays its outcome to the remaining ones.
// s.imported is the actual translator count (len of Import response), which may
// be smaller than the locally counted record count when the translator rejects
// or merges records. s.records is that local count.
type importFileConnectorSession struct {
	flags         *rootFlags
	content       []byte
	format        string
	collectionKey string

	// reimport lets a run replay content whose earlier import was left
	// unconfirmed (--reimport).
	reimport bool
	// ambiguousSession is the session of an import that was dispatched with no
	// usable answer; its items may exist but are unaddressable.
	ambiguousSession string
	pendingPath      string

	done      bool
	err       error
	sessionID string
	target    string
	keys      []string
	imported  int
	records   int
}

func (s *importFileConnectorSession) apply(cmd *cobra.Command, index int) (string, any, error) {
	if !s.done {
		s.done = true
		s.err = s.run(cmd)
	}
	if s.err != nil {
		if s.ambiguousSession != "" {
			// Every record shares the one unconfirmed import and reports its
			// own committed conflict.
			return "conflict", connectorAmbiguousImportDetail(s, index), nil
		}
		if s.sessionID != "" {
			// Import committed but UpdateSession/filing failed. The items are
			// already in Zotero — report per-op applied with a singular key so
			// the engine journals ResultItem.Key, plus a human message so a
			// retry can target filing only.
			if index >= s.imported {
				reason := fmt.Sprintf("translator returned %d item(s) for %d parsed record(s); record %d was not imported", s.imported, s.records, index+1)
				return "skipped", reason, nil
			}
			webKey := ""
			if index < len(s.keys) {
				webKey = s.keys[index]
			}
			if webKey == "" {
				// The translator returned this record without a Zotero key. The
				// item is already committed in Zotero, so this is a committed
				// conflict, never success and never a clean failure: success
				// would journal a wrong or empty identity, and a clean failure
				// would invite a retry that duplicates the item.
				return "conflict", connectorUnidentifiedDetail(s, index), nil
			}
			reason := map[string]any{
				"via":     "connector",
				"session": s.sessionID,
				"target":  s.target,
				"key":     webKey,
			}
			if s.imported != 0 {
				reason["imported"] = s.imported
			}
			reason["message"] = fmt.Sprintf("created item %s; target filing failed: %v; retry filing only, do not re-create the item", webKey, s.err)
			return "applied", reason, nil
		}
		return "failed", nil, s.err
	}
	// Reconcile the per-op status against the actual imported count: the
	// translator may return fewer items than were parsed, so only the first
	// s.imported ops are truly applied. s.keys is positional (one slot per
	// translator response entry, empty when the entry carried no key), so
	// indexing it by the response position can never attribute one record's
	// key to another record.
	if index >= s.imported {
		reason := fmt.Sprintf("translator returned %d item(s) for %d parsed record(s); record %d was not imported", s.imported, s.records, index+1)
		return "skipped", reason, nil
	}
	webKey := ""
	if index < len(s.keys) {
		webKey = s.keys[index]
	}
	if webKey == "" {
		// The translator returned this record without a Zotero key. The item
		// is already committed in Zotero, so this is a committed conflict,
		// never success and never a clean failure: success would journal a
		// wrong or empty identity, and a clean failure would invite a retry
		// that duplicates the item.
		return "conflict", connectorUnidentifiedDetail(s, index), nil
	}
	reason := map[string]any{
		"via":     "connector",
		"session": s.sessionID,
		"key":     webKey,
	}
	if index == 0 {
		reason["imported"] = s.imported
		reason["keys"] = s.keys
		reason["target"] = s.target
	} else if s.target != "" {
		reason["target"] = s.target
	}
	return "applied", reason, nil
}

func (s *importFileConnectorSession) run(cmd *cobra.Command) error {
	flags := s.flags
	via, err := flags.resolveCreateVia(cmd.Context(), s.collectionKey != "" || strings.TrimSpace(flags.connectorTarget) != "")
	if err != nil {
		return preconditionErr(err)
	}
	if via != "connector" {
		return preconditionErr(fmt.Errorf("import file --via connector requires the desktop connector (local base URL + Zotero running)"))
	}
	conn, err := flags.newConnector()
	if err != nil {
		return err
	}
	target := strings.TrimSpace(flags.connectorTarget)
	if target == "" && strings.TrimSpace(s.collectionKey) != "" {
		target, err = resolveConnectorTarget(cmd.Context(), flags, conn, s.collectionKey)
		if err != nil {
			return err
		}
	}
	return s.dispatch(cmd, conn, target)
}

// dispatch sends the file to Zotero desktop under a fresh session, guarded by
// the durable intent record, and files the result into target.
func (s *importFileConnectorSession) dispatch(cmd *cobra.Command, conn *connector.Client, target string) error {
	flags := s.flags
	sessionID, err := connector.NewID()
	if err != nil {
		return err
	}
	// Zotero's /connector/import cannot be asked whether a session committed, so
	// the intent is recorded durably BEFORE dispatch and removed only after
	// the completed run is journaled and rendered. A lost response or a crash
	// leaves the record, and the next run of the same bytes refuses to replay
	// until the operator has looked at the library.
	pendingPath, identity, err := importFilePendingPath(s.content, s.format)
	if err != nil {
		return err
	}
	if prior, err := readImportFilePending(pendingPath); err != nil {
		return err
	} else if prior != nil && !s.reimport {
		return preconditionErr(fmt.Errorf("an earlier import of this exact file (session %s, started %s) was sent to Zotero desktop and its outcome was never confirmed, so it may already have created every record; importing again can duplicate them: check the library, then rerun with --reimport (or delete %s)", prior.Session, prior.StartedAt, pendingPath))
	}
	if err := writeImportFilePending(pendingPath, newImportFilePending(sessionID, identity, s.format, s.records, target)); err != nil {
		return fmt.Errorf("recording import intent before dispatch: %w", err)
	}
	s.pendingPath = pendingPath
	defer invalidateAfterConnectorWrite(flags)
	items, err := conn.Import(cmd.Context(), sessionID, s.content, connectorImportContentType(s.format))
	if err != nil {
		if errors.Is(err, connector.ErrCommitted) || errors.Is(err, connector.ErrOutcomeUnknown) {
			// Dispatched with no usable answer: keep the intent record and
			// report a committed conflict instead of a clean failure.
			s.ambiguousSession = sessionID
			s.target = target
			return err
		}
		_ = os.Remove(pendingPath)
		return err
	}
	// Populate partial-result fields BEFORE the filing step: if UpdateSession
	// fails after the items are already committed, the caller must receive the
	// populated result (session, keys, count) alongside the error so it can
	// journal the create and avoid a duplicating blind retry.
	s.sessionID = sessionID
	s.keys = connectorImportKeys(items)
	s.imported = len(items)
	s.target = target
	if target != "" {
		if err := conn.UpdateSession(cmd.Context(), sessionID, target, nil, ""); err != nil {
			// The caller journals all committed records before refreshing.
			return err
		}
	}

	return nil
}

// countImportFileRecords counts records without invoking the translator so the
// connector preview stays offline.
func countImportFileRecords(content, format string) int {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "bibtex":
		// A malformed entry stops the walk; the translator reports it.
		entries, _ := scanBibTeXEntries(content)
		return len(entries)
	case "ris":
		count := 0
		scanner := bufio.NewScanner(strings.NewReader(content))
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			if tag, _, ok := parseRISLine(scanner.Text()); ok && tag == "TY" {
				count++
			}
		}
		return count
	case "csljson":
		var records []json.RawMessage
		if err := json.Unmarshal([]byte(strings.TrimPrefix(content, utf8BOM)), &records); err != nil {
			return 0
		}
		return len(records)
	default:
		return 0
	}
}

func connectorImportContentType(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "bibtex", "ris":
		return "text/plain"
	case "csljson":
		return "application/json"
	default:
		return "text/plain"
	}
}

// connectorImportKeys extracts one key slot per translator response entry. The
// slice is positional: a keyless or malformed entry keeps its position as an
// empty string so later entries are never attributed to the wrong record.
func connectorImportKeys(items []json.RawMessage) []string {
	keys := make([]string, len(items))
	for i, raw := range items {
		var item struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(raw, &item); err == nil {
			keys[i] = strings.TrimSpace(item.Key)
		}
	}
	return keys
}

// connectorUnidentifiedDetail reports a translator response entry that carried
// no Zotero key. The item is already committed in Zotero (Import returns only
// committed items), so the outcome is a committed conflict: "committed" keeps
// this evidence in the journal, and the message names the session and record
// so the operator can find the item without a key to address it by.
func connectorUnidentifiedDetail(s *importFileConnectorSession, index int) map[string]any {
	detail := map[string]any{
		"via":       "connector",
		"committed": true,
		"session":   s.sessionID,
		"record":    index + 1,
		"imported":  s.imported,
		"message":   fmt.Sprintf("translator returned record %d without a Zotero key in session %s; the item was created but cannot be addressed by key — find it in Zotero by its metadata, then either file it by hand or delete it and re-import; do not re-import blindly", index+1, s.sessionID),
	}
	if s.target != "" {
		detail["target"] = s.target
	}
	return detail
}

func connectorAmbiguousImportDetail(s *importFileConnectorSession, index int) map[string]any {
	detail := map[string]any{
		"via":       "connector",
		"committed": true,
		"session":   s.ambiguousSession,
		"record":    index + 1,
		"message":   fmt.Sprintf("the import (session %s) was sent to Zotero desktop but its outcome was never confirmed (%v); the records may already exist, so check the library before importing this file again — a rerun is refused until then (--reimport overrides)", s.ambiguousSession, s.err),
	}
	if s.target != "" {
		detail["target"] = s.target
	}
	return detail
}

func detectImportFileFormat(path string) string {
	lower := strings.ToLower(path)
	switch {
	case strings.HasSuffix(lower, ".bib"):
		return "bibtex"
	case strings.HasSuffix(lower, ".ris"):
		return "ris"
	case strings.HasSuffix(lower, ".json"):
		return "csljson"
	default:
		return ""
	}
}

// utf8BOM is the byte order mark some Windows exporters put first.
const utf8BOM = "\ufeff"

func parseImportFileItems(content, format, collection string) ([]map[string]any, error) {
	// Decoding another charset as UTF-8 would post replacement characters.
	if (format == "bibtex" || format == "ris") && !utf8.ValidString(content) {
		return nil, usageErr(fmt.Errorf("the file is not valid UTF-8; convert it to UTF-8 and import it again"))
	}
	switch format {
	case "bibtex":
		return parseBibTeXItems(content, collection)
	case "ris":
		return parseRISItems(content, collection)
	case "csljson":
		return nil, fmt.Errorf("CSL JSON import requires Zotero's translator; re-run with --via connector")
	default:
		return nil, fmt.Errorf("unknown format: use --format bibtex, ris, or csljson")
	}
}

// bibTeXEntry is one real bibliographic record found by scanBibTeXEntries.
type bibTeXEntry struct {
	entryType string
	body      string
}

// scanBibTeXEntries walks the file at top level only. It steps over each
// block's matching brace, so an `@word{` written inside a field value is never
// a record, and it drops the reserved @comment, @string and @preamble blocks
// that are not bibliographic records. It returns the entries read before any
// malformed block together with that block's error.
func scanBibTeXEntries(content string) ([]bibTeXEntry, error) {
	entries := make([]bibTeXEntry, 0)
	for offset := 0; offset < len(content); {
		loc := bibTeXEntryStartPattern.FindStringSubmatchIndex(content[offset:])
		if loc == nil {
			break
		}

		entryType := strings.ToLower(content[offset+loc[2] : offset+loc[3]])
		openBrace := offset + loc[1] - 1
		closeBrace, err := findMatchingBrace(content, openBrace)
		if err != nil {
			return entries, err
		}
		offset = closeBrace + 1
		switch entryType {
		case "comment", "string", "preamble":
			continue
		}
		entries = append(entries, bibTeXEntry{entryType: entryType, body: content[openBrace+1 : closeBrace]})
	}
	return entries, nil
}

func parseBibTeXItems(content, collection string) ([]map[string]any, error) {
	entries, err := scanBibTeXEntries(content)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		item := bibTeXItemFromFields(entry.entryType, parseBibTeXFields(entry.body))
		addImportCollection(item, collection)
		items = append(items, item)
	}
	return items, nil
}

// findMatchingBrace returns the index of the brace that closes the one at
// open. Braces always nest; a double quote is not a delimiter here because
// BibTeX gives it meaning only at the top of a field value, and inside braces
// it is a literal (an inch mark, a quoted word).
func findMatchingBrace(s string, open int) (int, error) {
	if open < 0 || open >= len(s) || s[open] != '{' {
		return -1, fmt.Errorf("invalid BibTeX entry")
	}
	depth := 0
	escaped := false
	for i := open; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i, nil
			}
		}
	}
	return -1, fmt.Errorf("unterminated BibTeX entry")
}

func parseBibTeXFields(body string) map[string]string {
	parts := splitTopLevel(body, ',')
	fields := make(map[string]string)
	for _, part := range parts[1:] {
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if name == "author" {
			// Keep one brace layer: a doubly braced name is a protected
			// corporate author that parseImportCreators must not split.
			fields[name] = cleanBibTeXValueDepth(value, 1)
			continue
		}
		fields[name] = cleanBibTeXValue(value)
	}
	return fields
}

// splitTopLevel splits s on sep outside brackets and quoted strings. A double
// quote opens a quoted string only at depth 0; inside braces it is a literal.
// Within a quoted string only braces nest, and the quote closes at brace depth
// 0.
func splitTopLevel(s string, sep byte) []string {
	parts := make([]string, 0)
	start := 0
	depth := 0
	quoteDepth := 0
	inQuote := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if inQuote {
			switch ch {
			case '{':
				quoteDepth++
			case '}':
				if quoteDepth > 0 {
					quoteDepth--
				}
			case '"':
				if quoteDepth == 0 {
					inQuote = false
				}
			}
			continue
		}
		switch ch {
		case '"':
			if depth == 0 {
				inQuote = true
				quoteDepth = 0
			}
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			if depth > 0 {
				depth--
			}
		}
		if ch == sep && depth == 0 {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func cleanBibTeXValue(value string) string {
	return cleanBibTeXValueDepth(value, -1)
}

// cleanBibTeXValueDepth strips at most maxLayers outer delimiter layers
// (all of them when maxLayers is negative) and unescapes the rest.
func cleanBibTeXValueDepth(value string, maxLayers int) string {
	value = strings.TrimSpace(value)
	for layers := 0; len(value) >= 2 && (maxLayers < 0 || layers < maxLayers); layers++ {
		if value[0] == '{' && value[len(value)-1] == '}' {
			if close, err := findMatchingBrace(value, 0); err == nil && close == len(value)-1 {
				value = strings.TrimSpace(value[1 : len(value)-1])
				continue
			}
		}
		if value[0] == '"' && value[len(value)-1] == '"' {
			value = strings.TrimSpace(value[1 : len(value)-1])
			continue
		}
		break
	}
	value = strings.ReplaceAll(value, `\"`, `"`)
	value = strings.ReplaceAll(value, `\{`, `{`)
	value = strings.ReplaceAll(value, `\}`, `}`)
	return value
}

func bibTeXItemFromFields(entryType string, fields map[string]string) map[string]any {
	item := map[string]any{"itemType": bibTeXItemType(entryType)}
	setImportString(item, "title", fields["title"])
	if creators := parseImportCreators(fields["author"]); len(creators) > 0 {
		item["creators"] = creators
	}
	setImportString(item, "date", fields["year"])
	container := fields["journal"]
	if strings.TrimSpace(container) == "" {
		container = fields["booktitle"]
	}
	setImportContainerTitle(item, container)
	setImportString(item, "DOI", fields["doi"])
	setImportString(item, "ISBN", fields["isbn"])
	setImportString(item, "abstractNote", fields["abstract"])
	setImportString(item, "publisher", fields["publisher"])
	setImportCitationFields(item, fields["volume"], fields["number"], fields["pages"])
	setImportString(item, "url", fields["url"])
	return item
}

// setImportContainerTitle places a source's container title (journal, book,
// proceedings or site) in the field the item's type defines. A type with no
// container field keeps it in Extra rather than sending a field Zotero rejects.
func setImportContainerTitle(item map[string]any, container string) {
	container = strings.TrimSpace(container)
	if container == "" {
		return
	}
	switch itemType, _ := item["itemType"].(string); itemType {
	case "journalArticle", "magazineArticle", "newspaperArticle":
		item["publicationTitle"] = container
	case "conferencePaper":
		item["proceedingsTitle"] = container
	case "bookSection":
		item["bookTitle"] = container
	case "webpage":
		item["websiteTitle"] = container
	default:
		item["extra"] = "Container: " + container
	}
}

// setImportCitationFields emits volume, issue and pages only where the item's
// type defines them.
func setImportCitationFields(item map[string]any, volume, issue, pages string) {
	itemType, _ := item["itemType"].(string)
	wantVolume, wantIssue, wantPages := itemTypeCitationFields(itemType)
	if wantVolume {
		setImportString(item, "volume", volume)
	}
	if wantIssue {
		setImportString(item, "issue", issue)
	}
	if wantPages {
		setImportString(item, "pages", pages)
	}
}

func bibTeXItemType(entryType string) string {
	switch entryType {
	case "article":
		return "journalArticle"
	case "book":
		return "book"
	case "incollection", "inbook":
		return "bookSection"
	case "inproceedings", "conference":
		return "conferencePaper"
	case "phdthesis", "mastersthesis":
		return "thesis"
	default:
		return "document"
	}
}

// risContainerKey holds a RIS container title (JO/JF/T2) until the record's
// type is final, since TY decides which field it belongs in.
const risContainerKey = "\x00container"

func parseRISItems(content, collection string) ([]map[string]any, error) {
	items := make([]map[string]any, 0)
	var current map[string]any
	var creators []map[string]any

	flush := func() {
		if current == nil {
			return
		}
		if len(creators) > 0 {
			current["creators"] = creators
		}
		if container, ok := current[risContainerKey].(string); ok {
			delete(current, risContainerKey)
			setImportContainerTitle(current, container)
		}
		addImportCollection(current, collection)
		items = append(items, current)
		current = nil
		creators = nil
	}

	scanner := bufio.NewScanner(strings.NewReader(content))
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	// lastField is the text field the preceding tag line set, so an untagged
	// continuation line extends that value instead of being dropped.
	lastField := ""
	for scanner.Scan() {
		line := scanner.Text()
		tag, value, ok := parseRISLine(line)
		if !ok {
			if text := strings.TrimSpace(line); text != "" && current != nil && lastField != "" {
				prev, _ := current[lastField].(string)
				setImportString(current, lastField, prev+" "+text)
			}
			continue
		}
		lastField = ""
		if tag == "TY" {
			flush()
			current = map[string]any{"itemType": risItemType(value)}
			continue
		}
		if tag == "ER" {
			flush()
			continue
		}
		// A tagged line outside a TY..ER record is not a record: only TY
		// starts one, matching countImportFileRecords.
		if current == nil {
			continue
		}
		switch tag {
		case "TI", "T1":
			lastField = "title"
		case "AU", "A1":
			creator := parseImportCreator(value)
			if len(creator) > 1 {
				creators = append(creators, creator)
			}
		case "PY", "Y1":
			setImportString(current, "date", risDate(value))
		case "JO", "JF", "T2":
			lastField = risContainerKey
		case "DO":
			setImportString(current, "DOI", value)
		case "AB", "N2":
			lastField = "abstractNote"
		case "UR":
			setImportString(current, "url", value)
		}
		if lastField != "" {
			setImportString(current, lastField, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading RIS content: %w", err)
	}
	flush()
	return items, nil
}

// parseRISLine splits a RIS tag line ("TI  - value") into tag and value. A
// line whose first two characters are not a tag followed by the "-" (or ":")
// separator is not a tag line: it is a wrapped continuation of the previous
// value, and reading its first two letters as a tag would let prose such as
// "type ..." or "error ..." start or end a record.
func parseRISLine(line string) (string, string, bool) {
	line = strings.TrimPrefix(line, "\ufeff")
	line = strings.TrimSpace(strings.TrimPrefix(line, "@"))
	if len(line) < 2 {
		return "", "", false
	}
	tag := strings.ToUpper(line[:2])
	first, second := tag[0], tag[1]
	if first < 'A' || first > 'Z' || (second < 'A' || second > 'Z') && (second < '0' || second > '9') {
		return "", "", false
	}
	value := strings.TrimSpace(line[2:])
	if value != "" && value[0] != '-' && value[0] != ':' {
		return "", "", false
	}
	value = strings.TrimSpace(strings.TrimPrefix(value, "-"))
	value = strings.TrimSpace(strings.TrimPrefix(value, ":"))
	return tag, value, true
}

func risItemType(value string) string {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "JOUR", "JFULL", "EJOUR":
		return "journalArticle"
	case "BOOK":
		return "book"
	case "CHAP":
		return "bookSection"
	case "CONF", "CPAPER":
		return "conferencePaper"
	case "THES":
		return "thesis"
	case "RPRT":
		return "report"
	case "ELEC", "WEB":
		return "webpage"
	default:
		return "document"
	}
}

func risDate(value string) string {
	value = strings.TrimSpace(value)
	if before, _, ok := strings.Cut(value, "/"); ok {
		return strings.TrimSpace(before)
	}
	return value
}

// parseImportCreators reads a BibTeX author list. Names split on a top-level
// "and" only; a name wrapped whole in braces is an institution, kept as one
// single-field creator.
func parseImportCreators(raw string) []map[string]any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := splitBibTeXNames(raw)
	creators := make([]map[string]any, 0, len(parts))
	for _, part := range parts {
		if name, ok := protectedBibTeXName(part); ok {
			creators = append(creators, map[string]any{"creatorType": "author", "name": name})
			continue
		}
		creator := parseImportCreator(part)
		if len(creator) > 1 {
			creators = append(creators, creator)
		}
	}
	return creators
}

// splitBibTeXNames splits on the word "and" at brace depth 0.
func splitBibTeXNames(raw string) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 || !unicode.IsSpace(rune(raw[i])) {
				continue
			}
			if loc := bibTeXAuthorSplitPattern.FindStringIndex(raw[i:]); loc != nil && loc[0] == 0 {
				parts = append(parts, raw[start:i])
				i += loc[1] - 1
				start = i + 1
			}
		}
	}
	return append(parts, raw[start:])
}

// protectedBibTeXName returns the inner text when raw is one braced group.
func protectedBibTeXName(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '{' {
		return "", false
	}
	if closeIdx, err := findMatchingBrace(raw, 0); err != nil || closeIdx != len(raw)-1 {
		return "", false
	}
	name := strings.TrimSpace(cleanBibTeXValue(raw))
	return name, name != ""
}

func parseImportCreator(raw string) map[string]any {
	raw = strings.TrimSpace(cleanBibTeXValue(raw))
	creator := map[string]any{"creatorType": "author"}
	if raw == "" {
		return creator
	}
	if strings.Contains(raw, ",") {
		parts := strings.SplitN(raw, ",", 2)
		setImportString(creator, "lastName", parts[0])
		setImportString(creator, "firstName", parts[1])
		return creator
	}
	parts := strings.Fields(raw)
	if len(parts) == 1 {
		creator["lastName"] = parts[0]
		return creator
	}
	creator["firstName"] = strings.Join(parts[:len(parts)-1], " ")
	creator["lastName"] = parts[len(parts)-1]
	return creator
}

func setImportString(item map[string]any, field, value string) {
	value = strings.TrimSpace(value)
	if value != "" {
		item[field] = value
	}
}

func addImportCollection(item map[string]any, collection string) {
	collection = strings.TrimSpace(collection)
	if collection == "" {
		return
	}
	switch rawCollections := item["collections"].(type) {
	case []any:
		for _, rawCollection := range rawCollections {
			if existing, ok := rawCollection.(string); ok && existing == collection {
				return
			}
		}
		item["collections"] = append(rawCollections, collection)
	case []string:
		for _, existing := range rawCollections {
			if existing == collection {
				return
			}
		}
		item["collections"] = append(rawCollections, collection)
	default:
		item["collections"] = []string{collection}
	}
}
