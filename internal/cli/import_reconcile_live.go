// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"zotio/internal/client"
)

// Recovery can run days later. Bound both creations relative to dispatch,
// never relative to when the operator asks for reconciliation.
const reconcileDispatchWindow = 2 * time.Minute

func reconcilePendingPair(c *client.Client, entry *importApplyStoredEntry, p *importApplyPending) (storedImportReceipt, error) {
	var empty, match storedImportReceipt
	started, err := time.Parse(time.RFC3339, p.StartedAt)
	if err != nil || started.IsZero() || started.After(time.Now()) || p.CreatedAfter.IsZero() ||
		p.CreatedAfter.After(started) || started.Sub(p.CreatedAfter) > recentItemClockSkew+reconcileDispatchWindow {
		return empty, fmt.Errorf("invalid stored import dispatch time or creation bound")
	}
	if !strings.HasPrefix(p.Library, "users/") || !snapshotLibraryPattern.MatchString(p.Library) || p.PriorParents == nil {
		return empty, fmt.Errorf("missing or invalid stored import library or before-save snapshot")
	}
	for key, present := range p.PriorParents {
		if !present || !isZoteroObjectKey(key) {
			return empty, fmt.Errorf("invalid key in stored import before-save snapshot")
		}
	}
	source, err := connectorAttachmentURL(p.SourceURL)
	if err != nil || source != p.SourceURL || len(p.FileMD5) != 32 || strings.Trim(p.FileMD5, "0123456789abcdefABCDEF") != "" {
		return empty, fmt.Errorf("invalid stored import source URL or file MD5")
	}
	title, _ := entry.item["title"].(string)
	kind, _ := entry.item["itemType"].(string)
	if storedFieldText(title) == "" || strings.TrimSpace(kind) == "" || kind == "attachment" || kind == "annotation" || kind == "note" {
		return empty, fmt.Errorf("missing title or invalid stored import parent type")
	}
	// The desktop records dateAdded to the second. The wider pre-save
	// snapshot includes older items, but none can be this dispatch.
	floor := started.Truncate(time.Second)
	end := started.Add(reconcileDispatchWindow)
	if now := time.Now(); now.Before(end) {
		end = now
	}
	c.NoCache = true
	err = reconcileRows(c, "/items/top", p.Library, floor, end, func(parent reconcileRow) error {
		if p.PriorParents[parent.Key] || parent.Data["itemType"] != kind || !reconcileMetadata(entry.item, parent.Data) {
			return nil
		}
		if _, nested := parent.Data["parentItem"]; nested {
			return fmt.Errorf("unexpected parent reference on top-level item %s", parent.Key)
		}
		return reconcileRows(c, "/items/"+parent.Key+"/children", p.Library, parent.added, end, func(child reconcileRow) error {
			d := child.Data
			if d["itemType"] != "attachment" || d["parentItem"] != parent.Key || child.Key == parent.Key {
				return fmt.Errorf("cannot confirm attachment ownership under %s", parent.Key)
			}
			url, _ := d["url"].(string)
			if !attachmentURLMatches(url, source) {
				return nil
			}
			md5, _ := d["md5"].(string)
			if (d["linkMode"] != "imported_url" && d["linkMode"] != "imported_file") || !strings.EqualFold(md5, p.FileMD5) {
				return fmt.Errorf("cannot confirm stored file and MD5 for attachment %s", child.Key)
			}
			if match.ParentKey != "" {
				return fmt.Errorf("multiple stored attachments match the pending import; refusing to guess")
			}
			match = storedImportReceipt{Library: p.Library, ParentKey: parent.Key, AttachmentKey: child.Key, FileMD5: p.FileMD5}
			return nil
		})
	})
	if err != nil {
		return empty, err
	}
	if match.ParentKey == "" {
		return empty, fmt.Errorf("no matching parent and stored attachment in the dispatch window")
	}
	return match, nil
}

// Compare the supplied bibliographic fields, not filing or tags: the
// connector sets collections separately and converts tags to automatic tags.
func reconcileMetadata(want, got map[string]any) bool {
	for field, value := range want {
		switch field {
		case "collections", "tags", "relations":
			continue
		}
		if text, ok := value.(string); ok {
			actual, _ := got[field].(string)
			if storedFieldText(text) != storedFieldText(actual) {
				return false
			}
		} else if !reflect.DeepEqual(value, got[field]) {
			return false
		}
	}
	return true
}

// Keys identify the saved child, not its siblings. Check the current set
// without a dispatch window: a later copy can have a different source URL.
func reconcileUniqueAttachment(c *client.Client, pair storedImportReceipt) error {
	found := false
	err := reconcileRows(c, "/items/"+pair.ParentKey+"/children", pair.Library, time.Time{}, time.Time{}, func(row reconcileRow) error {
		d := row.Data
		if d["itemType"] != "attachment" || d["parentItem"] != pair.ParentKey || row.Key == pair.ParentKey {
			return fmt.Errorf("cannot confirm attachment ownership under %s", pair.ParentKey)
		}
		switch d["linkMode"] {
		case "linked_url", "linked_file":
			return nil
		case "imported_url", "imported_file":
		default:
			return fmt.Errorf("unknown attachment mode on %s", row.Key)
		}
		digest, _ := d["md5"].(string)
		if !intentHexID(strings.ToLower(digest)) {
			return fmt.Errorf("cannot verify stored attachment %s", row.Key)
		}
		if strings.EqualFold(digest, pair.FileMD5) {
			if row.Key != pair.AttachmentKey {
				return fmt.Errorf("another stored attachment under %s matches this file", pair.ParentKey)
			}
			found = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("cannot confirm attachment %s in the current children", pair.AttachmentKey)
	}
	return nil
}

type reconcileRow struct {
	Key     string `json:"key"`
	Library struct {
		Type string `json:"type"`
		ID   *int64 `json:"id"`
	} `json:"library"`
	Data  map[string]any `json:"data"`
	added time.Time
}

// Unlike recentTopItemsSince, a malformed date must not end the search
// successfully: a second possible pair may follow it. Stop at a fixed page
// budget rather than walking a whole library for an old pending record.
func reconcileRows(c *client.Client, path, library string, floor, end time.Time, visit func(reconcileRow) error) error {
	params := map[string]string{"sort": "dateAdded", "direction": "desc", "limit": strconv.Itoa(recentItemLookupLimit)}
	if path != "/items/top" {
		params["itemType"] = "attachment"
	}
	var totals pageTotals
	var previous time.Time
	seen := make(map[string]bool)
	for page := range 20 {
		start := page * recentItemLookupLimit
		params["start"] = strconv.Itoa(start)
		body, total, err := c.GetWithHeader(path, params, "Total-Results")
		if err != nil {
			return err
		}
		var rows []reconcileRow
		if err := json.Unmarshal(body, &rows); err != nil || rows == nil || len(rows) > recentItemLookupLimit {
			return fmt.Errorf("invalid stored import listing at %s", path)
		}
		if err := totals.observe(total, start, len(rows)); err != nil {
			return err
		}
		for _, row := range rows {
			lib := row.Library
			if !isZoteroObjectKey(row.Key) || seen[row.Key] || lib.Type != "user" || lib.ID == nil ||
				(*lib.ID == 0 && library != "") || (*lib.ID != 0 && "users/"+strconv.FormatInt(*lib.ID, 10) != library) {
				return fmt.Errorf("invalid, repeated or wrong-library item at %s", path)
			}
			seen[row.Key] = true
			date, _ := row.Data["dateAdded"].(string)
			row.added, err = time.Parse(time.RFC3339, date)
			if err != nil || row.added.IsZero() || (!previous.IsZero() && row.added.After(previous)) {
				return fmt.Errorf("invalid or out-of-order dateAdded on %s", row.Key)
			}
			previous = row.added
			if row.added.Before(floor) || (!end.IsZero() && row.added.After(end)) {
				continue
			}
			if key, ok := row.Data["key"]; ok && key != row.Key {
				return fmt.Errorf("inconsistent item key on %s", row.Key)
			}
			if kind, _ := row.Data["itemType"].(string); strings.TrimSpace(kind) == "" {
				return fmt.Errorf("missing item type on %s", row.Key)
			}
			deleted, present := row.Data["deleted"]
			if !present {
				deleted = false
			}
			switch deleted {
			case false, float64(0), "0":
			case true, float64(1), "1":
				continue
			default:
				return fmt.Errorf("invalid trash state on %s", row.Key)
			}
			if err := visit(row); err != nil {
				return err
			}
		}
		if len(rows) < recentItemLookupLimit || (totals.known && start+len(rows) == totals.total) {
			return totals.finish(start + len(rows))
		}
		if previous.Before(floor) {
			return nil
		}
	}
	return fmt.Errorf("stored import search exceeded the page limit at %s", path)
}
