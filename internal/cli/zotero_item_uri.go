// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
)

// zoteroItemRef is the item a Zotero item URI names: the library that holds
// it and its key. Relations and citation fields name items this way, and the
// library is part of the identity: KEY in groups/1 and KEY in users/2 are
// different items.
type zoteroItemRef struct {
	// Library is the canonical library path: users/<id> or groups/<id> with
	// the ID's leading zeros dropped, or users/local/<id> for a personal
	// library that has never synced. users/0 is the desktop alias of the
	// personal library.
	Library string
	// Key is the percent-decoded item key. Its shape is not checked.
	Key string
}

// zoteroURIForms widens parseZoteroItemURIForms for a caller that has always
// accepted a URI form the others refuse.
type zoteroURIForms uint8

const (
	// zoteroURIWWWHost accepts www.zotero.org as well as zotero.org, as
	// citation fields always have.
	zoteroURIWWWHost zoteroURIForms = 1 << iota
	// zoteroURIPublications accepts users/<id>/publications/items/<KEY> as
	// an item of users/<id>, as duplicate merge always has.
	zoteroURIPublications
)

// parseZoteroItemURI reads the item URIs Zotero writes:
// http(s)://zotero.org/users/<id>/items/<KEY>, .../groups/<id>/items/<KEY>,
// and .../users/local/<id>/items/<KEY>. Any other URI returns false.
func parseZoteroItemURI(raw string) (zoteroItemRef, bool) {
	return parseZoteroItemURIForms(raw, 0)
}

// parseZoteroItemURIForms is parseZoteroItemURI plus the extra forms. The key
// is percent-decoded and otherwise kept as written: a caller that needs a key
// shape checks it, so "ABCD2345%20" never passes as ABCD2345.
func parseZoteroItemURIForms(raw string, forms zoteroURIForms) (zoteroItemRef, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return zoteroItemRef{}, false
	}
	if host := strings.ToLower(u.Hostname()); host != "zotero.org" && (host != "www.zotero.org" || forms&zoteroURIWWWHost == 0) {
		return zoteroItemRef{}, false
	}
	segs := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	var library string
	switch {
	case len(segs) == 5 && segs[0] == "users" && segs[1] == "local" && isZoteroLocalLibraryID(segs[2]):
		library, segs = "users/local/"+segs[2], segs[3:]
	case len(segs) >= 4 && (segs[0] == "users" || segs[0] == "groups"):
		id, err := strconv.ParseUint(segs[1], 10, 64)
		if err != nil || (id == 0 && segs[0] == "groups") {
			return zoteroItemRef{}, false
		}
		library, segs = segs[0]+"/"+strconv.FormatUint(id, 10), segs[2:]
		if forms&zoteroURIPublications != 0 && library[0] == 'u' && len(segs) == 3 && segs[0] == "publications" {
			segs = segs[1:]
		}
	default:
		return zoteroItemRef{}, false
	}
	if len(segs) != 2 || segs[0] != "items" {
		return zoteroItemRef{}, false
	}
	key, err := url.PathUnescape(segs[1])
	if err != nil || key == "" {
		return zoteroItemRef{}, false
	}
	return zoteroItemRef{Library: library, Key: key}, true
}

func isZoteroLocalLibraryID(id string) bool {
	return id != "" && strings.Trim(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz") == ""
}

// In reports whether the item is in current, the library a command works in
// (users/<id> or groups/<id>). current users/0 is a personal library whose
// numeric ID is unknown: every users/<id> URI matches it. Once the ID is
// known, only that library matches; users/<other> is another person's
// library. A users/local/<id> URI matches only itself, and an empty current
// matches nothing.
func (r zoteroItemRef) In(current string) bool {
	switch {
	case r.Library == "" || current == "":
		return false
	case r.Library == current:
		return true
	default:
		return current == "users/0" && strings.HasPrefix(r.Library, "users/") && !strings.HasPrefix(r.Library, "users/local/")
	}
}

// itemRelationLibrary is the library whose items a relation of the mirrored
// item raw names as local: the item's own library (its "library" member), else
// the selected group, else the personal library with an unknown ID (users/0).
// A row without a library member or with ID 0 (a desktop that never signed
// in) proves nothing, so the selector decides. A group selector that names no
// group returns "", which no URI matches.
func itemRelationLibrary(raw json.RawMessage, group string) string {
	var item struct {
		Library struct {
			Type string      `json:"type"`
			ID   json.Number `json:"id"`
		} `json:"library"`
	}
	if json.Unmarshal(raw, &item) == nil && (item.Library.Type == "user" || item.Library.Type == "group") {
		if id, err := strconv.ParseUint(item.Library.ID.String(), 10, 64); err == nil && id > 0 {
			return item.Library.Type + "s/" + strconv.FormatUint(id, 10)
		}
	}
	if group != "" {
		if id := canonicalGroupID(group); id != "" {
			return "groups/" + id
		}
		return ""
	}
	return "users/0"
}
