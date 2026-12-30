// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Zotero desktop connector write client for local-first creates and stored attachments.

package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const defaultAPIVersion = "3"

const connectorSuccessBodyLimit = 32 << 20 // Connector success payloads are JSON metadata; 32 MiB leaves headroom for large imports while bounding spoofed local endpoints.

// ErrCommitted marks an error returned after Zotero answered with its success
// status: the write exists on the desktop even though the response body could
// not be read or decoded. Callers match it with errors.Is and must report the
// write as committed, never as a clean failure that invites a second write.
var ErrCommitted = errors.New("connector write committed")

// ErrOutcomeUnknown marks an error after the request was dispatched whose
// outcome the desktop never confirmed: the connection dropped, the caller was
// canceled, or Zotero answered with an unexpected 2xx or a 5xx. The write
// may or may not exist, so a replay can duplicate it.
var ErrOutcomeUnknown = errors.New("connector write outcome unknown")

// markedError keeps the original message and wraps it, and also answers
// errors.Is for one of the sentinels above.
type markedError struct {
	err  error
	kind error
}

func (e markedError) Error() string        { return e.err.Error() }
func (e markedError) Unwrap() error        { return e.err }
func (e markedError) Is(target error) bool { return target == e.kind }

func committed(err error) error { return markedError{err: err, kind: ErrCommitted} }

func outcomeUnknown(err error) error { return markedError{err: err, kind: ErrOutcomeUnknown} }

// Client speaks Zotero's desktop Connector API at /connector/*.
type Client struct {
	BaseURL    string
	HTTP       *http.Client
	APIVersion string
}

// New returns a Connector API client rooted at baseURL, usually
// http://localhost:23119/connector.
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		HTTP: &http.Client{
			Timeout:       timeout,
			CheckRedirect: refuseConnectorRedirect,
		},
		APIVersion: defaultAPIVersion,
	}
}

// NewID returns a random 16-byte hex identifier suitable for a connector session
// ID or item connector key.
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating connector id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Ping returns nil iff the desktop connector endpoint is reachable.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/ping"), nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("connector ping: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if readErr != nil {
			return fmt.Errorf("connector ping: HTTP %d: reading response body: %w", resp.StatusCode, readErr)
		}
		return fmt.Errorf("connector ping: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// SaveItems creates one or more items in the running Zotero desktop session.
// Each item must carry a unique connector-local "id" field.
func (c *Client) SaveItems(ctx context.Context, sessionID, uri string, items []map[string]any) error {
	// Zotero's SaveSession passes data.uri to ItemSaver as its referrer. A
	// schema-backed bare create has no source page, but the connector still
	// expects a valid URI in this field; an empty string makes Zotero reject
	// the save with HTTP 500 before it can create the item.
	uri = strings.TrimSpace(uri)
	if uri == "" {
		uri = "https://zotero.org/"
	}
	// Zotero's ItemSaver rejects a creator whose name fields are ALL empty with
	// HTTP 500, before creating anything. schema new-item-template emits exactly
	// that as its placeholder ([{"creatorType":"author","firstName":"","lastName":""}]),
	// and `items new` sends the template verbatim, so every bare create with no
	// --field creators=... failed on the default connector route. Bisected against
	// /connector/saveItems: creators omitted -> 201, [] -> 201, both names empty
	// -> 500, lastName only -> 201. Stripped here so every caller is covered.
	items = WithoutPlaceholderCreators(items)
	payload := map[string]any{
		"sessionID": sessionID,
		"uri":       uri,
		"items":     items,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding connector saveItems request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/saveItems"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	return c.expectCreated(req, "saveItems")
}

// WithoutPlaceholderCreators removes creator entries whose name fields are all
// empty, which Zotero desktop also refuses on its local write API, dropping the "creators" key entirely when none survive.
//
// Zotero's ItemSaver 500s on such an entry. An empty list and an absent key are
// both accepted, so removing them is safe for every item type; a creator with
// any name content is left untouched.
func WithoutPlaceholderCreators(items []map[string]any) []map[string]any {
	cleaned := make([]map[string]any, 0, len(items))
	for _, item := range items {
		raw, ok := item["creators"].([]any)
		if !ok {
			cleaned = append(cleaned, item)
			continue
		}
		kept := make([]any, 0, len(raw))
		for _, entry := range raw {
			if creator, ok := entry.(map[string]any); ok && creatorHasNoName(creator) {
				continue
			}
			kept = append(kept, entry)
		}
		if len(kept) == len(raw) {
			cleaned = append(cleaned, item)
			continue
		}
		// Copy-on-write: the caller's map must not be mutated.
		copied := make(map[string]any, len(item))
		for k, v := range item {
			copied[k] = v
		}
		if len(kept) == 0 {
			delete(copied, "creators")
		} else {
			copied["creators"] = kept
		}
		cleaned = append(cleaned, copied)
	}
	return cleaned
}

// creatorHasNoName reports whether a creator carries no name content in any of
// the fields Zotero accepts (firstName/lastName, or the single-field "name").
func creatorHasNoName(creator map[string]any) bool {
	for _, field := range []string{"firstName", "lastName", "name"} {
		if value, ok := creator[field].(string); ok && strings.TrimSpace(value) != "" {
			return false
		}
	}
	return true
}

// SaveAttachment streams a stored child into a connector save session.
//
// parentConnectorKey must be the "id" a same-session SaveItems call assigned to
// the parent, NOT a Zotero item key. Zotero resolves it through
// SaveSession.getItemByConnectorKey, an in-memory per-session map, so an item
// that already exists in the library is not addressable here: Zotero answers
// HTTP 500 for a live session and 400 SESSION_NOT_FOUND otherwise. Verified
// against Zotero 7 on 2026-08-17.
//
// SaveAttachment takes ownership of body and closes it on every return path.
// contentLength must name the exact byte count because the connector must not
// receive an unbounded, chunked local-file request.
func (c *Client) SaveAttachment(ctx context.Context, sessionID, parentConnectorKey, title, sourceURL, contentType string, body io.ReadCloser, contentLength int64) error {
	if body == nil {
		body = io.NopCloser(bytes.NewReader(nil))
	}
	defer func() { _ = body.Close() }()
	if contentLength < 0 {
		return fmt.Errorf("connector saveAttachment requires a non-negative content length")
	}
	// Zotero's Attachments.importFromNetworkStream throws "'url' not provided"
	// on an empty url and the connector reports that as a bare HTTP 500 —
	// after the parent item has already been created, so the caller is left
	// with a parentless item and no reason. Name it here instead.
	if strings.TrimSpace(sourceURL) == "" {
		return fmt.Errorf("connector saveAttachment requires a source URL; Zotero rejects an empty one")
	}
	metadata := map[string]any{
		"sessionID":    sessionID,
		"parentItemID": parentConnectorKey,
		"title":        title,
		"url":          sourceURL,
	}
	meta, err := metadataHeaderJSON(metadata)
	if err != nil {
		return fmt.Errorf("encoding connector attachment metadata: %w", err)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/saveAttachment"), body)
	if err != nil {
		return err
	}
	req.ContentLength = contentLength
	c.setVersion(req)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Metadata", meta)
	return c.expectCreated(req, "saveAttachment")
}

// SaveStandaloneAttachment imports raw attachment bytes and asks Zotero to recognize
// the file into a parent item when possible.
func (c *Client) SaveStandaloneAttachment(ctx context.Context, sessionID, title, sourceURL, contentType string, data []byte) (bool, error) {
	metadata := map[string]any{
		"sessionID": sessionID,
		"title":     title,
		"url":       sourceURL,
	}
	meta, err := metadataHeaderJSON(metadata)
	if err != nil {
		return false, fmt.Errorf("encoding connector standalone attachment metadata: %w", err)
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/saveStandaloneAttachment"), bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Metadata", meta)
	body, err := c.expectStatus(req, "saveStandaloneAttachment", http.StatusCreated, true)
	if err != nil {
		return false, err
	}
	var payload struct {
		CanRecognize bool `json:"canRecognize"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			return false, committed(fmt.Errorf("decoding connector saveStandaloneAttachment response: %w", err))
		}
	}
	return payload.CanRecognize, nil
}

// RecognizedItem is the metadata Zotero returns after standalone-PDF recognition.
type RecognizedItem struct {
	Title    string `json:"title"`
	ItemType string `json:"itemType"`
}

// GetRecognizedItem waits for Zotero's recognizer to finish. A 204 response means
// Zotero saved the standalone attachment but could not create a parent item.
func (c *Client) GetRecognizedItem(ctx context.Context, sessionID string) (RecognizedItem, bool, error) {
	payload := map[string]any{"sessionID": sessionID}
	body, err := json.Marshal(payload)
	if err != nil {
		return RecognizedItem{}, false, fmt.Errorf("encoding connector recognized item request: %w", err)
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/getRecognizedItem"), bytes.NewReader(body))
	if err != nil {
		return RecognizedItem{}, false, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	hc := c.httpClient()
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return RecognizedItem{}, false, fmt.Errorf("connector getRecognizedItem: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		// A decoder can accept the first object before a broken transfer or
		// trailing data. Only a complete reply proves recognition finished.
		data, err := readConnectorSuccessBody(resp.Body, 8192)
		if err != nil {
			return RecognizedItem{}, false, fmt.Errorf("connector getRecognizedItem: %w", err)
		}
		var item RecognizedItem
		if err := json.Unmarshal(data, &item); err != nil {
			return RecognizedItem{}, false, fmt.Errorf("decoding connector getRecognizedItem response: %w", err)
		}
		if strings.TrimSpace(item.ItemType) == "" {
			return RecognizedItem{}, false, errors.New("decoding connector getRecognizedItem response: missing itemType")
		}
		return item, true, nil
	case http.StatusNoContent:
		return RecognizedItem{}, false, nil
	default:
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8192))
		if readErr != nil {
			return RecognizedItem{}, false, fmt.Errorf("connector getRecognizedItem: HTTP %d (reading response body: %w)", resp.StatusCode, readErr)
		}
		return RecognizedItem{}, false, fmt.Errorf("connector getRecognizedItem: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// HasAttachmentResolvers reports whether Zotero can fetch an attachment for a
// same-session connector-created item through its configured resolvers.
func (c *Client) HasAttachmentResolvers(ctx context.Context, sessionID, itemID string) (bool, error) {
	payload := map[string]any{"sessionID": sessionID, "itemID": itemID}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("encoding connector hasAttachmentResolvers request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/hasAttachmentResolvers"), bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	respBody, err := c.expectStatus(req, "hasAttachmentResolvers", http.StatusOK, false)
	if err != nil {
		return false, err
	}
	switch string(bytes.TrimSpace(respBody)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("decoding connector hasAttachmentResolvers response: expected a boolean")
	}
}

// SaveAttachmentFromResolver asks Zotero to download and attach a resolver-found
// file (for example an open-access PDF) to a same-session connector-created item.
func (c *Client) SaveAttachmentFromResolver(ctx context.Context, sessionID, itemID string) (string, error) {
	payload := map[string]any{"sessionID": sessionID, "itemID": itemID}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encoding connector saveAttachmentFromResolver request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/saveAttachmentFromResolver"), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	respBody, err := c.expectStatus(req, "saveAttachmentFromResolver", http.StatusCreated, true)
	if err != nil {
		return "", err
	}
	var title string
	if err := json.Unmarshal(respBody, &title); err == nil {
		return title, nil
	}
	return strings.TrimSpace(string(respBody)), nil
}

// Import sends raw bibliographic content (RIS/BibTeX/RDF/etc.) to Zotero's
// desktop import translators. Zotero returns the created items, including real
// item keys, when the import succeeds.
func (c *Client) Import(ctx context.Context, sessionID string, data []byte, contentType string) ([]json.RawMessage, error) {
	if contentType == "" {
		contentType = "text/plain"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/import")+"?session="+url.QueryEscape(sessionID), bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", contentType)
	body, err := c.expectStatus(req, "import", http.StatusCreated, true)
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, committed(fmt.Errorf("decoding connector import response: %w", err))
	}
	if items == nil {
		return nil, committed(errors.New("decoding connector import response: expected an array, got null"))
	}
	return items, nil
}

// SelectedTarget is one desktop save destination returned by getSelectedCollection.
type SelectedTarget struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Level         int    `json:"level"`
	FilesEditable bool   `json:"filesEditable"`
}

// SelectedCollection describes Zotero desktop's current save target and target tree.
type SelectedCollection struct {
	LibraryID      int              `json:"libraryID"`
	LibraryName    string           `json:"libraryName"`
	Editable       bool             `json:"editable"`
	FilesEditable  bool             `json:"filesEditable"`
	SelectedID     any              `json:"id"`
	SelectedName   string           `json:"name"`
	Targets        []SelectedTarget `json:"targets"`
	TranslatorMode bool             `json:"translatorMode"`
}

// SelectedCollection returns Zotero desktop's editable save target tree.
func (c *Client) SelectedCollection(ctx context.Context) (SelectedCollection, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/getSelectedCollection"), bytes.NewReader([]byte("{}")))
	if err != nil {
		return SelectedCollection{}, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	body, err := c.expectStatus(req, "getSelectedCollection", http.StatusOK, false)
	if err != nil {
		return SelectedCollection{}, err
	}
	var selected SelectedCollection
	if err := json.Unmarshal(body, &selected); err != nil {
		return SelectedCollection{}, fmt.Errorf("decoding connector getSelectedCollection response: %w", err)
	}
	if selected.Targets == nil {
		return SelectedCollection{}, errors.New("decoding connector getSelectedCollection response: missing targets array")
	}
	// Library rows delimit each library's collections. Skipping a malformed
	// row could make a group collection look like a personal one.
	for i := range selected.Targets {
		id := selected.Targets[i].ID
		if len(id) < 2 || (id[0] != 'L' && id[0] != 'C') || strings.Trim(id[1:], "0123456789") != "" {
			return SelectedCollection{}, fmt.Errorf("decoding connector getSelectedCollection response: target %d has an invalid id", i)
		}
	}
	return selected, nil
}

// UpdateSession changes the target/tags/note for all items created in a connector
// session. Empty target, tags, and note fields are omitted. The reply carries
// nothing the caller needs, so a success status is success even when its body
// cannot be read. ErrOutcomeUnknown means the change may have landed.
func (c *Client) UpdateSession(ctx context.Context, sessionID, target string, tags []string, note string) error {
	payload := map[string]any{"sessionID": sessionID}
	if target != "" {
		payload["target"] = target
	}
	if len(tags) > 0 {
		payload["tags"] = tags
	}
	if note != "" {
		payload["note"] = note
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding connector updateSession request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/updateSession"), bytes.NewReader(body))
	if err != nil {
		return err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	if _, err = c.expectStatus(req, "updateSession", http.StatusOK, true); errors.Is(err, ErrCommitted) {
		return nil
	}
	return err
}

type Translator struct {
	TranslatorID   string `json:"translatorID,omitempty"`
	Label          string `json:"label,omitempty"`
	Creator        string `json:"creator,omitempty"`
	Target         string `json:"target,omitempty"`
	TranslatorType int    `json:"translatorType,omitempty"`
	Priority       int    `json:"priority,omitempty"`
	InRepository   bool   `json:"inRepository,omitempty"`
	LastUpdated    string `json:"lastUpdated,omitempty"`
}

// DetectTranslators asks Zotero which web translators match the provided page
// URL + HTML. It does not run the translators; browser-side translation is out of
// scope for the desktop connector server.
func (c *Client) DetectTranslators(ctx context.Context, pageURL, html string) ([]Translator, error) {
	payload := map[string]any{"uri": pageURL, "html": html}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encoding connector detect request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("/detect"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.setVersion(req)
	req.Header.Set("Content-Type", "application/json")
	respBody, err := c.expectStatus(req, "detect", http.StatusOK, false)
	if err != nil {
		return nil, err
	}
	var translators []Translator
	if err := json.Unmarshal(respBody, &translators); err != nil {
		return nil, fmt.Errorf("decoding connector detect response: %w", err)
	}
	if translators == nil {
		return nil, errors.New("decoding connector detect response: expected an array, got null")
	}
	for i := range translators {
		if strings.TrimSpace(translators[i].TranslatorID) == "" {
			return nil, fmt.Errorf("decoding connector detect response: translator %d has no translatorID", i)
		}
	}
	return translators, nil
}

func refuseConnectorRedirect(_ *http.Request, _ []*http.Request) error {
	return fmt.Errorf("connector redirects are disabled")
}

func (c *Client) endpoint(path string) string {
	return strings.TrimRight(c.BaseURL, "/") + path
}

func (c *Client) httpClient() *http.Client {
	selected := c.HTTP
	if selected == nil {
		selected = http.DefaultClient
	}
	client := *selected
	client.CheckRedirect = refuseConnectorRedirect
	return &client
}

func (c *Client) setVersion(req *http.Request) {
	version := c.APIVersion
	if version == "" {
		version = defaultAPIVersion
	}
	req.Header.Set("X-Zotero-Connector-API-Version", version)
}

func (c *Client) expectCreated(req *http.Request, endpoint string) error {
	_, err := c.expectStatus(req, endpoint, http.StatusCreated, true)
	return err
}

func metadataHeaderJSON(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(len(data))
	for _, r := range string(data) {
		if r < utf8.RuneSelf-1 { // DEL is valid JSON but invalid in an HTTP header.
			b.WriteByte(byte(r)) //nolint:gosec // G115: guarded by r < utf8.RuneSelf, so r fits in a byte.
			continue
		}
		if r <= 0xffff {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		hi, lo := utf16.EncodeRune(r)
		fmt.Fprintf(&b, "\\u%04x\\u%04x", hi, lo)
	}
	return b.String(), nil
}

// Connector reads are POSTs too. Only a write may carry a commit marker.
func (c *Client) expectStatus(req *http.Request, endpoint string, want int, write bool) ([]byte, error) {
	// Cancellation before Do cannot represent a committed write.
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		wrapped := fmt.Errorf("connector %s: %w", endpoint, err)
		// A refused dial never reached Zotero, so nothing was written.
		var opErr *net.OpError
		if !write || errors.As(err, &opErr) && opErr.Op == "dial" {
			return nil, wrapped
		}
		return nil, outcomeUnknown(wrapped)
	}
	defer resp.Body.Close()
	var body []byte
	if resp.StatusCode == want {
		body, err = readConnectorSuccessBody(resp.Body, connectorSuccessBodyLimit)
		if err != nil {
			readErr := fmt.Errorf("connector %s: %w", endpoint, err)
			if write {
				return nil, committed(readErr)
			}
			return nil, readErr
		}
	} else {
		body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			readErr := fmt.Errorf("connector %s: HTTP %d: reading response body: %w", endpoint, resp.StatusCode, err)
			if write && uncertainConnectorStatus(resp.StatusCode) {
				return nil, outcomeUnknown(readErr)
			}
			return nil, readErr
		}
	}
	if resp.StatusCode != want {
		statusErr := fmt.Errorf("connector %s: HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
		if write && uncertainConnectorStatus(resp.StatusCode) {
			return nil, outcomeUnknown(statusErr)
		}
		return nil, statusErr
	}
	return body, nil
}

// A 5xx can follow a commit, and a different 2xx (e.g. 202 instead of
// 201) is not a rejection either. Neither permits a blind replay.
func uncertainConnectorStatus(status int) bool {
	return status >= 500 || status >= 200 && status < 300
}

func readConnectorSuccessBody(r io.Reader, limit int) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return body, nil
}
