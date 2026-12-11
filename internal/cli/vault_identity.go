// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// vaultPersonalLibrary is the library a "zotero://select/library/..." link
// names: the personal library, whose user ID the link does not carry.
const vaultPersonalLibrary = "users/"

// vaultNoteIdentity is what a managed vault note is bound to: an item key in one
// library. The key alone is not an identity, because a personal library and a
// group can hold items with the same key and both can sync into one vault.
type vaultNoteIdentity struct {
	key string
	// keyFromLink is true when the key came from the zotero://select link
	// because the note has no zotero_key (an older note shape).
	keyFromLink bool
	// library is the recorded zotero_library (Logseq zotero-library) value,
	// "" when the note was written before the field existed or while the
	// personal user ID was not cached.
	library string
	// linkLibrary is the library the zotero://select link names: groups/<id>,
	// or vaultPersonalLibrary for the personal library. Every zotio version
	// wrote this link, so it proves the library of most notes without a
	// zotero_library field.
	linkLibrary string
}

// parseVaultNoteIdentity reads the identity of an Obsidian or Logseq note. The
// key is "" for a note that is not managed. Libraries are canonical.
func parseVaultNoteIdentity(content string) vaultNoteIdentity {
	link := vaultNoteKeyValue(content, "zotero")
	id := vaultNoteIdentity{
		key:         vaultNoteKeyValue(content, "zotero_key"),
		library:     canonicalVaultLibrary(vaultNoteKeyValue(content, "zotero_library")),
		linkLibrary: libraryFromZoteroSelect(link),
	}
	if id.key == "" {
		id.key = keyFromZoteroSelect(link)
		id.keyFromLink = id.key != ""
	}
	return id
}

// canonicalVaultLibrary writes users/<id> and groups/<id> without leading
// zeros in the ID, so groups/077 and groups/77 compare as one library. Any
// other value, including vaultPersonalLibrary, is returned unchanged.
func canonicalVaultLibrary(lib string) string {
	kind, id, ok := strings.Cut(strings.TrimSpace(lib), "/")
	if !ok || (kind != "users" && kind != "groups") {
		return lib
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return lib
	}
	return kind + "/" + strconv.FormatUint(n, 10)
}

// libraryFromZoteroSelect returns the canonical library a
// zotero://select/<lib>/items/<KEY> link names, or "" when the link names none.
func libraryFromZoteroSelect(link string) string {
	rest, ok := strings.CutPrefix(link, "zotero://select/")
	if !ok {
		return ""
	}
	segment, _, ok := strings.Cut(rest, "/items/")
	if !ok {
		return ""
	}
	if segment == "library" {
		return vaultPersonalLibrary
	}
	kind, id, ok := strings.Cut(segment, "/")
	if !ok || (kind != "groups" && kind != "users") || id == "" || !isAllDigits(id) {
		return ""
	}
	return canonicalVaultLibrary(segment)
}

// recordedLibrary is the library the note itself names: zotero_library when
// present, else the library of its select link. "" when it names none.
func (id vaultNoteIdentity) recordedLibrary() string {
	if id.library != "" {
		return id.library
	}
	return id.linkLibrary
}

// vaultLibrariesDiffer reports whether recorded (non-empty) names a library
// other than active. Both sides are compared in canonical form. active "" is
// the personal library whose user ID is not cached. A personal library without
// a known user ID on either side matches any personal library: nothing proves
// the two differ.
func vaultLibrariesDiffer(recorded, active string) bool {
	recorded, active = canonicalVaultLibrary(recorded), canonicalVaultLibrary(active)
	if active == "" {
		active = vaultPersonalLibrary
	}
	if recorded == active {
		return false
	}
	if strings.HasPrefix(recorded, "users/") && strings.HasPrefix(active, "users/") {
		return recorded != vaultPersonalLibrary && active != vaultPersonalLibrary
	}
	return true
}

// vaultNoteOwner says how one run may use a managed note.
type vaultNoteOwner int

const (
	// vaultNoteOwn: the note names the active library.
	vaultNoteOwn vaultNoteOwner = iota
	// vaultNoteAdopted: the note names no library, and the whole vault was
	// read and holds no other library's notes, so it belongs to the only
	// library the vault holds.
	vaultNoteAdopted
	// vaultNoteForeign: the note names another library. The run never reads,
	// rewrites, or binds it.
	vaultNoteForeign
	// vaultNoteUnscoped: the note's library cannot be proven: it names none,
	// or only "a personal library", while the vault holds notes of other
	// libraries or could not be read in full. The run reports it and never
	// binds it.
	vaultNoteUnscoped
)

// vaultNoteScope decides note ownership for one run over one vault: every
// managed note under the vault root, nested folders included, which is the
// boundary vault audit reads too.
type vaultNoteScope struct {
	// active is the library of the run: users/<id>, groups/<id>, or "" for the
	// personal library whose user ID is unknown.
	active string
	// shared is true when the vault holds notes of a library other than
	// active, or of two personal libraries.
	shared bool
	// personalIDs are the personal libraries (users/<id>) notes record.
	personalIDs map[string]bool
	// incomplete is true when part of the vault could not be read, so it is
	// not proven to hold one library.
	incomplete bool
}

func newVaultNoteScope(active string, ids []vaultNoteIdentity, incomplete bool) vaultNoteScope {
	active = canonicalVaultLibrary(active)
	s := vaultNoteScope{active: active, personalIDs: map[string]bool{}, incomplete: incomplete}
	for _, id := range ids {
		if id.key == "" {
			continue
		}
		lib := id.recordedLibrary()
		if lib == "" {
			continue
		}
		if strings.HasPrefix(lib, "users/") && lib != vaultPersonalLibrary {
			s.personalIDs[lib] = true
		}
		if vaultLibrariesDiffer(lib, active) {
			s.shared = true
		}
	}
	// Two known personal IDs prove two accounts even when the active ID is
	// unknown and matches each of them alone.
	if len(s.personalIDs) > 1 {
		s.shared = true
	}
	return s
}

// otherPersonalID reports whether a note records a personal library that is
// not provably the active one, so a note that names only "a personal library"
// cannot be attributed.
func (s vaultNoteScope) otherPersonalID() bool {
	if s.active == "" || s.active == vaultPersonalLibrary {
		return len(s.personalIDs) > 1
	}
	for lib := range s.personalIDs {
		if lib != s.active {
			return true
		}
	}
	return false
}

func (s vaultNoteScope) owner(id vaultNoteIdentity) vaultNoteOwner {
	lib := id.recordedLibrary()
	activeUnknown := s.active == "" || s.active == vaultPersonalLibrary
	switch {
	case lib == "" && (s.shared || s.incomplete):
		return vaultNoteUnscoped
	case lib == "":
		return vaultNoteAdopted
	case vaultLibrariesDiffer(lib, s.active):
		return vaultNoteForeign
	case lib == vaultPersonalLibrary && s.otherPersonalID():
		// The link names a personal library without its ID, and the vault
		// holds another personal account's notes.
		return vaultNoteUnscoped
	case strings.HasPrefix(lib, "users/") && activeUnknown && len(s.personalIDs) > 1:
		// The active ID is unknown and two accounts' notes are present: either
		// could be this one.
		return vaultNoteUnscoped
	default:
		return vaultNoteOwn
	}
}

// refusal returns why this run must not use the note, or "" when it may. A note
// without a key is not managed; the caller reports it on its own terms.
func (s vaultNoteScope) refusal(id vaultNoteIdentity) string {
	if id.key == "" {
		return ""
	}
	switch s.owner(id) {
	case vaultNoteForeign:
		return fmt.Sprintf("note belongs to library %s, not %s", vaultLibraryLabel(id.recordedLibrary()), vaultLibraryLabel(s.active))
	case vaultNoteUnscoped:
		hint := "add 'zotero_library: " + vaultLibraryHint(s.active) + "' to the note if it belongs to " + vaultLibraryLabel(s.active)
		switch {
		case id.recordedLibrary() != "":
			return "note names a personal library without proving which, and this vault holds notes of more than one personal library; " + hint
		case s.shared:
			return "note records no zotero_library and this vault also holds notes of another library; " + hint
		default:
			return "note records no zotero_library and part of this vault could not be read, so it is not proven to hold one library; " + hint
		}
	}
	return ""
}

// Bounds of every walk over a vault: a vault is the user's own folder, but an
// agent can point a command at any directory.
const (
	vaultMaxWalkEntries   = 50000
	vaultMaxMarkdownFiles = 10000
)

// vaultWalkFile is one Markdown file a vault walk read. data is valid only
// during the visit; the walk keeps no file bodies.
type vaultWalkFile struct {
	path string
	// top is true for a file directly in the vault root, where sync, push,
	// pull and resolve keep their notes.
	top  bool
	data []byte
	id   vaultNoteIdentity
	// err is the read error; data is nil then.
	err error
}

// vaultWalk is what a walk keeps: the identity of every managed note read,
// nested folders included, and whether part of the vault was missed.
type vaultWalk struct {
	ids        []vaultNoteIdentity
	truncated  bool
	unreadable []error
}

// scope decides note ownership for a run in library active over the walked
// vault.
func (w vaultWalk) scope(active string) vaultNoteScope {
	return newVaultNoteScope(active, w.ids, w.truncated || len(w.unreadable) > 0)
}

// walkVaultNotes reads every Markdown file under outDir, nested folders
// included, in lexical order, within the vault bounds, and calls visit for
// each; an error from visit stops the walk. With boundTop false, the bounds
// apply below the root only: every note directly in the root is read, because
// sync and push keep their notes there and must never miss one. A file that
// vanished since it was listed is skipped. A nested folder that cannot be
// listed, or a file that cannot be read, is recorded in unreadable; an error
// for outDir itself is returned. A vault root that is a symlink to a folder is
// walked as that folder.
func walkVaultNotes(outDir string, boundTop bool, visit func(vaultWalkFile) error) (vaultWalk, error) {
	var w vaultWalk
	clean := filepath.Clean(outDir)
	// The trailing separator makes the walk resolve a symlinked root instead
	// of reporting the link itself.
	root := clean + string(filepath.Separator)
	walked, read := 0, 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			w.unreadable = append(w.unreadable, walkErr)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if path == root {
			if !d.IsDir() {
				return fmt.Errorf("%s is not a directory", clean)
			}
			return nil
		}
		top := filepath.Dir(path) == clean
		bounded := boundTop || !top
		over := func() error {
			w.truncated = true
			if boundTop {
				return filepath.SkipAll
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if bounded {
			walked++
			if walked > vaultMaxWalkEntries {
				return over()
			}
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		if bounded {
			if read >= vaultMaxMarkdownFiles {
				return over()
			}
			read++
		}
		data, rerr := os.ReadFile(path) //nolint:gosec // G122: reads the user's own local vault; not a security boundary.
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil
		}
		f := vaultWalkFile{path: path, top: top, data: data, err: rerr}
		if rerr != nil {
			w.unreadable = append(w.unreadable, rerr)
		} else {
			f.id = parseVaultNoteIdentity(string(data))
			if f.id.key != "" {
				w.ids = append(w.ids, f.id)
			}
		}
		return visit(f)
	})
	return w, err
}

// vaultLibraryLabel names a library in a message.
func vaultLibraryLabel(lib string) string {
	if lib == "" || lib == vaultPersonalLibrary {
		return "the personal library"
	}
	return lib
}

// vaultLibraryHint is the zotero_library value a user writes to bind a note.
func vaultLibraryHint(lib string) string {
	if lib == "" || lib == vaultPersonalLibrary {
		return "users/<your user ID>"
	}
	return lib
}
