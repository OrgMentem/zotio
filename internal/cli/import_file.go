// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

			// Zotero desktop and a JSON encoder both turn other bytes into
			// replacement characters without a word.
			if !utf8.Valid(content) {
				return usageErr(fmt.Errorf("%s is not valid UTF-8; convert it to UTF-8 and import it again", filePath))
			}
			if flags.via == "connector" {
				return importFileViaConnector(cmd, flags, filePath, content, format, flagCollection, flagReimport)
			}
			if strings.TrimSpace(flags.connectorTarget) != "" {
				return usageErr(fmt.Errorf("--connector-target needs --via connector: import file writes through the Web API otherwise; add --via connector, or use --to KEY"))
			}
			items, err := parseImportFileItems(string(content), format, flagCollection, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return fmt.Errorf("no items found in %s", filePath)
			}

			if !flagReimport && resolveMutationMode(flags).Apply {
				if err := refuseUnconfirmedImportFile(content, format); err != nil {
					return err
				}
			}
			if resolveMutationMode(flags).Apply && strings.TrimSpace(flagCollection) != "" {
				if err := refuseTrashedTargets(flags, true, strings.TrimSpace(flagCollection)); err != nil {
					return err
				}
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
			if runErr != nil && env.Result != nil && env.Result.Summary.Failed > 0 && env.Result.Summary.Applied > 0 && !isJournalBarrier(runErr) && !errors.Is(runErr, errMissingWriteKey) {
				// Zotero answers a batched write with HTTP 200 even when it
				// rejected some elements.
				env.Warnings = append(env.Warnings, fmt.Sprintf("%d record(s) were created; import a file with only the corrected records next, because importing this one again after an edit creates them a second time", env.Result.Summary.Applied))
			}
			return renderMutationResult(cmd, flags, env, runErr, nil)
		},
	}
	cmd.Flags().StringVar(&flagFormat, "format", "", "Input format (bibtex, ris, csljson; csljson requires --via connector)")
	cmd.Flags().StringVar(&flagCollection, "to", "", "Destination collection key to add imported items to")
	cmd.Flags().BoolVar(&flagReimport, "reimport", false, "Import again even though an earlier --via connector import of this exact file was never confirmed and may have committed")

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
		detail := failure.detail(strconv.Itoa(index))
		return "failed", detail, batchRefusal("import file: "+detail, failure.Code)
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
	data, _, err := postCreateBatch(b.client, "/items", b.items[start:end], token)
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

// refuseUnconfirmedImportFile refuses the Web route for a file that an earlier
// connector run sent to Zotero desktop without a confirmed outcome: the user
// who turns to the Web API because desktop failed may have every record already.
func refuseUnconfirmedImportFile(content []byte, format string) error {
	path, _, err := importFilePendingPath(content, format)
	if err != nil {
		return err
	}
	prior, err := readImportFilePending(path)
	if err != nil || prior == nil {
		return err
	}
	return unconfirmedImportFileErr(prior, path)
}

func unconfirmedImportFileErr(prior *importFilePending, path string) error {
	return preconditionErr(fmt.Errorf("an earlier import of this exact file (session %s, started %s) was sent to Zotero desktop and its outcome was never confirmed, so it may already have created every record; importing again can duplicate them: check the library, then rerun with --reimport (or delete %s)", prior.Session, prior.StartedAt, path))
}

// importFileViaConnector routes the file through the Zotero desktop translator.
// The connector translates the whole file in one session, so every locally
// counted record becomes an operation for previewing and --max-changes, and the
// first applied operation runs the session the rest report against.
func importFileViaConnector(cmd *cobra.Command, flags *rootFlags, filePath string, content []byte, format, collectionKey string, reimport bool) error {
	if format == "csljson" && strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(string(content), utf8BOM)), "{") {
		return usageErr(fmt.Errorf("%s holds a single CSL JSON object: CSL JSON import needs a top-level array of items, so wrap it in [ ]", filePath))
	}
	if format == "bibtex" {
		// Zotero's translator reads past a broken entry and merges it with the
		// next, so it would create items this run neither planned nor named.
		if _, err := scanBibTeXBlocks(string(content)); err != nil {
			return usageErr(err)
		}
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
	if session.imported > records {
		env.Warnings = append(env.Warnings, fmt.Sprintf("Zotero created %d items from %d counted records; the journal names only the first %d, so undo leaves the others: %s", session.imported, records, records, strings.Join(session.keys[records:], ", ")))
	}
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
				reason := fmt.Sprintf("translator returned %d item(s) for %d parsed record(s), and Zotero does not say which record(s) it left out; compare the created items with the file", s.imported, s.records)
				return "skipped", reason, nil
			}
			webKey := ""
			if index < len(s.keys) {
				webKey = s.keys[index]
			}
			collection := ""
			if strings.TrimSpace(s.flags.connectorTarget) == "" {
				collection = strings.TrimSpace(s.collectionKey)
			}
			if webKey == "" {
				// The translator returned this record without a Zotero key. The
				// item is already committed in Zotero, so this is a committed
				// conflict, never success and never a clean failure: success
				// would journal a wrong or empty identity, and a clean failure
				// would invite a retry that duplicates the item.
				detail := connectorUnidentifiedDetail(s, index)
				addFilingEvidence(detail, s.target, collection, s.err)
				detail["message"] = fmt.Sprintf("%v; target filing %s", detail["message"], filingProblem(s.err))
				return "conflict", detail, nil
			}
			reason := filingFailedReason(webKey, s.sessionID, s.target, collection, s.err)
			if s.imported != 0 {
				reason["imported"] = s.imported
			}
			reason["message"] = fmt.Sprintf("created item %s; target filing %s; retry filing only, do not re-create the item", webKey, filingProblem(s.err))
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
		reason := fmt.Sprintf("translator returned %d item(s) for %d parsed record(s), and Zotero does not say which record(s) it left out; compare the created items with the file", s.imported, s.records)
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
	switch {
	case target != "":
	case strings.TrimSpace(s.collectionKey) != "":
		target, err = resolveConnectorTarget(cmd.Context(), flags, conn, s.collectionKey)
	default:
		target, err = connectorUnfiledTarget(cmd.Context(), flags, conn)
	}
	if err != nil {
		return err
	}
	if err := refuseMoveBetweenLibraries(cmd.Context(), conn, target); err != nil {
		return err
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
		return unconfirmedImportFileErr(prior, pendingPath)
	}
	if err := writeImportFilePending(pendingPath, newImportFilePending(sessionID, identity, s.format, s.records, target)); err != nil {
		return fmt.Errorf("recording import intent before dispatch: %w", err)
	}
	s.pendingPath = pendingPath
	defer invalidateAfterConnectorWrite(flags)
	flags.allowConnectorTime(conn, s.records)
	if s.records >= slowImportRecords && !flags.quiet {
		fmt.Fprintf(cmd.ErrOrStderr(), "Zotero is importing %d records; this can take some minutes\n", s.records)
	}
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
		// The import itself refuses a file with a malformed entry.
		blocks, _ := scanBibTeXBlocks(content)
		count := 0
		for _, block := range blocks {
			if block.isRecord() {
				count++
			}
		}
		return count
	case "ris":
		count := 0
		for line := range risLines(content) {
			if tag, _, ok := parseRISLine(line); ok && tag == "TY" {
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

// parseImportFileItems parses a BibTeX or RIS file locally. What the parser
// cannot map is named in warnings on warn.
func parseImportFileItems(content, format, collection string, warn io.Writer) ([]map[string]any, error) {
	if format == "csljson" {
		return nil, fmt.Errorf("CSL JSON import requires Zotero's translator; re-run with --via connector")
	}
	if format != "bibtex" && format != "ris" {
		return nil, fmt.Errorf("unknown format: use --format bibtex, ris, or csljson")
	}
	// Decoding another charset as UTF-8 would post replacement characters.
	if !utf8.ValidString(content) {
		return nil, usageErr(fmt.Errorf("the file is not valid UTF-8; convert it to UTF-8 and import it again"))
	}
	if format == "bibtex" {
		return parseBibTeXItems(content, collection, warn)
	}
	return parseRISItems(content, collection, warn)
}
