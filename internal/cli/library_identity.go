// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"zotio/internal/client"
	"zotio/internal/config"
)

// libraryIdentityUnknownHint tells the user how to give zotio offline evidence
// of the library a command reads when the desktop alias users/0 is all it
// has. The API key's owner names the Web write account, not that library.
const libraryIdentityUnknownHint = "zotio cannot tell which library this is: the base URL is the desktop alias users/0 and the local mirror records no library ID; sync the mirror from Zotero desktop signed in to the account, or name the library with --group or a Web API base URL"

// canonicalGroupID is the group ID without leading zeros, so --group 042 and
// --group 42 name one library, one identity and one checkpoint. A value that
// is not a positive number returns "".
func canonicalGroupID(group string) string {
	id, err := strconv.ParseUint(strings.TrimSpace(group), 10, 64)
	if err != nil || id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 10)
}

// libraryIdentityFor returns the canonical identity of the library a command
// targets, users/<id> or groups/<id>, from evidence zotio already holds and
// without a network request: the numeric group selector, a library prefix in
// the configured base URL, then the user ID bound to the configured API key
// (config.Load drops an ID cached for another key) or resolved earlier in this
// process. It returns "" when none of them names the library, as for the
// desktop alias users/0 with no key binding.
func libraryIdentityFor(configPath, group string) (string, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return "", configErr(err)
	}
	identity, _ := configuredLibrary(cfg, group, true)
	return identity, nil
}

// explicitLibraryIdentityFor is the library an explicit selector names: the
// group selector, or a library prefix in the configured base URL (a group on
// the desktop base; a user or group on a Web base). It ignores the API key's
// owner and ZOTERO_USER_ID, which say which account the Web API writes to, not
// which library a desktop-plane command reads or a desktop save reaches. Only
// these identities can prove that a workflow checkpoint belongs elsewhere.
func explicitLibraryIdentityFor(configPath, group string) (string, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return "", configErr(err)
	}
	return explicitLibraryIdentity(cfg, group), nil
}

func explicitLibraryIdentity(cfg *config.Config, group string) string {
	if group != "" {
		identity, _ := configuredLibrary(cfg, group, false)
		return identity
	}
	return snapshotConfiguredLibrary(cfg.BaseURL, "")
}

// configuredLibrary is the library the configuration names for group, and
// whether that rests on the API key's owner (the Web write account) rather
// than on a selector or a base URL.
func configuredLibrary(cfg *config.Config, group string, processCache bool) (identity string, fromKey bool) {
	if group != "" {
		if id := canonicalGroupID(group); id != "" {
			return "groups/" + id, false
		}
		return "", false
	}
	if library := snapshotConfiguredLibrary(cfg.BaseURL, ""); library != "" {
		return library, false
	}
	id := cfg.UserID
	if id == "" && processCache && cfg.AuthHeader() != "" {
		if cached, ok := userIDCache.Load(userIDCacheKey(cfg)); ok {
			id, _ = cached.(string)
		}
	}
	if library := "users/" + id; snapshotLibraryPattern.MatchString(library) {
		return library, true
	}
	return "", false
}

// targetLibraryIdentityOrMirror is targetLibraryIdentityWithMirror for a
// caller that has not opened the selected library's mirror.
func (f *rootFlags) targetLibraryIdentityOrMirror(ctx context.Context) (identity, warning string, err error) {
	return f.libraryIdentityOrMirror(ctx, true)
}

// readLibraryIdentityOrMirror is readLibraryIdentityWithMirror for a caller
// that has not opened the selected library's mirror.
func (f *rootFlags) readLibraryIdentityOrMirror(ctx context.Context) (identity, warning string, err error) {
	return f.libraryIdentityOrMirror(ctx, false)
}

func (f *rootFlags) libraryIdentityOrMirror(ctx context.Context, keyOwner bool) (identity, warning string, err error) {
	db, err := openStoreForRead(ctx, "zotio")
	if err != nil || db == nil {
		// No mirror is no mirror evidence; the configuration still counts.
		return f.libraryIdentityWithMirror(localQueryStore{}, keyOwner)
	}
	defer db.Close()
	return f.libraryIdentityWithMirror(localQueryStore{db}, keyOwner)
}

// targetLibraryIdentityWithMirror is the identity of the library whose data a
// command reads from its mirror. The mirrored items name its library (desktop
// rows carry the signed-in account's ID even though the desktop base URL says
// users/0; rows synced before desktop signed in name ID 0 and are no
// evidence). Items of two libraries prove stale rows of a previous account and
// are refused (exit 9). A mirror library other than the configured one is the
// identity of the data, returned with a warning that says why they differ: a
// mirror of the previous account or library (fixed by a full resync), or
// desktop signed in to another account than the API key's (no sync fixes it).
// Without mirror evidence the configured identity stands.
func (f *rootFlags) targetLibraryIdentityWithMirror(db localQueryStore) (identity, warning string, err error) {
	return f.libraryIdentityWithMirror(db, true)
}

// readLibraryIdentityWithMirror is targetLibraryIdentityWithMirror for a
// check that compares the library a command reads: without mirror evidence,
// the API key's owner or ZOTERO_USER_ID (the Web write account) does not name
// the library desktop serves, so only an explicit selector stands and the
// library is otherwise unknown ("").
func (f *rootFlags) readLibraryIdentityWithMirror(db localQueryStore) (identity, warning string, err error) {
	return f.libraryIdentityWithMirror(db, false)
}

func (f *rootFlags) libraryIdentityWithMirror(db localQueryStore, keyOwner bool) (identity, warning string, err error) {
	cfg, err := f.loadConfig()
	if err != nil {
		return "", "", err
	}
	configured, fromKey := configuredLibrary(cfg, f.group, true)
	unconfirmed := configured
	if fromKey && !keyOwner {
		unconfirmed = ""
	}
	if db.Store == nil {
		return unconfirmed, "", nil
	}
	mirrored, err := mirrorLibraryIdentities(db)
	if err != nil {
		return "", "", err
	}
	fullSync := libraryScopedCommand(f, "zotio sync --full")
	switch {
	case len(mirrored) > 1:
		return "", "", preconditionErr(fmt.Errorf("the local mirror holds items of more than one library (%s): rows of a previous account or library remain, and a plain sync does not remove them; run '%s'", strings.Join(mirrored, ", "), fullSync))
	case len(mirrored) == 0:
		return unconfirmed, "", nil
	case configured == "" || mirrored[0] == configured:
		return mirrored[0], "", nil
	case fromKey:
		return mirrored[0], fmt.Sprintf("Zotero desktop, which the local mirror is read from, is signed in to library %s, but the Web API key belongs to library %s: reads come from one account and writes go to the other, and no sync can reconcile them; sign desktop in to the key's account, or configure that account's key", mirrored[0], configured), nil
	default:
		return mirrored[0], fmt.Sprintf("the local mirror holds items of library %s, but this command targets library %s: they are rows of a previous account or library, and a plain sync does not remove them; run '%s'", mirrored[0], configured, fullSync), nil
	}
}

// mirrorLibraryIdentities lists the distinct libraries the mirrored items
// name, sorted. Two are enough to prove a mixed mirror. Rows without a user or
// group library type, or with ID 0, prove nothing and are ignored.
func mirrorLibraryIdentities(db localQueryStore) ([]string, error) {
	rows, err := db.QueryRaw(`SELECT DISTINCT json_extract(data, '$.library.type') AS kind, CAST(json_extract(data, '$.library.id') AS INTEGER) AS id
FROM resources WHERE resource_type = 'items' AND json_extract(data, '$.library.type') IN ('user', 'group')
  AND CAST(json_extract(data, '$.library.id') AS INTEGER) > 0
ORDER BY kind, id LIMIT 2`)
	if err != nil {
		return nil, fmt.Errorf("reading the mirror's library: %w", err)
	}
	libraries := make([]string, 0, len(rows))
	for _, row := range rows {
		libraries = append(libraries, sqlStringValue(row["kind"])+"s/"+sqlStringValue(row["id"]))
	}
	return libraries, nil
}

// explicitWebWriteLibrary is the library the Web API writes reach when an
// explicit selector names it before any write client exists: the group
// selector, or the library path of a Web base. The desktop base routes writes
// to the API key's owner, which only the write client resolves, so it is ""
// here.
func (f *rootFlags) explicitWebWriteLibrary() (string, error) {
	cfg, err := f.loadConfig()
	if err != nil {
		return "", err
	}
	if f.group == "" && isLocalZoteroAPI(cfg.BaseURL) {
		return "", nil
	}
	return explicitLibraryIdentity(cfg, f.group), nil
}

// writeClientLibrary is the library a resolved write client writes to: its
// base URL's library. A client whose route is still pending (no API key) has
// none; its first write reports that, as it always has.
func writeClientLibrary(c *client.Client) string {
	if c == nil || c.ResolveWriteBase != nil {
		return ""
	}
	kind, id, ok := baseURLLibraryPrefix(c.BaseURL)
	if !ok {
		return ""
	}
	if kind == "groups" {
		id = canonicalGroupID(id)
	}
	if library := kind + "/" + id; snapshotLibraryPattern.MatchString(library) {
		return library
	}
	return ""
}

// commandPart is one word of a copyable zotio command: zotio's own command
// path or flag text, emitted as is, or a value taken from the library or the
// user, quoted when the command is rendered.
type commandPart struct {
	text   string
	quoted bool
}

func commandText(text string) commandPart  { return commandPart{text: text} }
func commandValue(text string) commandPart { return commandPart{text: text, quoted: true} }

// renderFollowUpCommand renders "zotio <parts>" for the library a run targets.
// Whether the group selector is added depends on group alone, never on the
// text: a quoted value that happens to contain "--group" changes nothing.
// Values pass through quote after that decision.
func renderFollowUpCommand(group string, quote func(string) string, parts ...commandPart) string {
	words := make([]string, 0, len(parts)+3)
	words = append(words, "zotio")
	for _, part := range parts {
		if part.quoted {
			words = append(words, quote(part.text))
		} else {
			words = append(words, part.text)
		}
	}
	// The selector is repeated as the user typed it: --group 042 opens
	// data-group-042.db, which --group 42 would not.
	if group = strings.TrimSpace(group); group != "" {
		words = append(words, "--group", group)
	}
	return strings.Join(words, " ")
}

// libraryScopedCommand renders one of zotio's own literal commands, which
// carry no library or user values, for the library the running command
// targets: a group-scoped run appends its group selector, a personal run gets
// the command unchanged.
func libraryScopedCommand(flags *rootFlags, command string) string {
	rest, ok := strings.CutPrefix(command, "zotio ")
	if flags == nil || flags.group == "" || !ok {
		return command
	}
	return renderFollowUpCommand(flags.group, nil, commandText(rest))
}

// librarySyncRemediation is the remediation for a missing or partial mirror.
// A personal run keeps the shared advice; a group-scoped run gets one step
// that syncs that group, since the generic hint about passing --group is
// already satisfied.
func librarySyncRemediation(flags *rootFlags, personal []string, command string) []string {
	if flags == nil || flags.group == "" {
		return personal
	}
	return []string{fmt.Sprintf("Run '%s' to mirror this group library, then retry.", libraryScopedCommand(flags, command))}
}
