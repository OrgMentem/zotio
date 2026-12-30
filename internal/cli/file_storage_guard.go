// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Guard for stored attachment uploads that would reach the wrong file store.
//
// A "stored" attachment uploaded through the Zotero Web API file-upload
// protocol always lands in Zotero's own cloud storage and is billed against
// the account's storage plan. That is wrong for an operator whose Zotero
// desktop keeps attachment files on a personal WebDAV server: the bytes end up
// in a plan they do not use, and never reach the server they configured.
//
// Direct connector saves cannot address an item which already exists in the
// library: Zotero's desktop connector resolves /connector/saveAttachment's
// parentItemID exclusively through the save session that created it
// (SaveSession.getItemByConnectorKey, a lookup in an in-memory per-session
// map), so a real library item key is not addressable that way: it answers
// 500 for a live session and 400 SESSION_NOT_FOUND otherwise. Verified
// against Zotero 7 on 2026-08-17. The opt-in `attachments add --via
// connector` route still reaches such an item by creating a temporary parent
// plus the file in one connector session and re-parenting the attachment
// onto the real item (see attachments_reparent.go).
//
// So the honest behaviour is a refusal that names the mismatch, not a silent
// upload into the wrong store. `import apply --attach-mode stored --via
// connector` remains the working local route, because there zotio creates the
// parent and the file inside one connector session.
//
// # Strength of the guarantee
//
// This is a best-effort guard, not a proof. It reads Zotero desktop's prefs.js,
// which Zotero flushes lazily, so the file can lag the running application in
// EITHER direction: a desktop just switched to WebDAV may still read as cloud
// (the upload proceeds and is misrouted), and one just switched to cloud may
// still read as WebDAV (a correct upload is refused). Neither is eliminable
// from disk state alone. The design keeps the recoverable direction cheap —
// a wrong refusal is undone with --allow-zotero-cloud — and refuses whenever
// the evidence points at a misroute, including when several Zotero profiles
// make the running configuration ambiguous.
//
// Genuine absence of evidence is not treated as evidence: with no Zotero
// installation at all the upload is allowed, because zotio is routinely run
// against the Web API on machines with no desktop. But a discovered profile
// that cannot be evaluated is refused, not allowed: an unreadable profile, an
// explicit pin that resolves to nothing, or a preference this package cannot
// decode means the reader is outside its contract, and treating that as
// consent re-opens the misroute.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"zotio/internal/config"
	"zotio/internal/zoteroprefs"
)

// loadZoteroFileStorage reads Zotero desktop's file-storage configuration. A
// package var so tests can supply a desktop configuration without a profile on
// disk.
var loadZoteroFileStorage = zoteroprefs.Load

// Reading and parsing prefs.js per mutation op would repeat the same work once
// per attachment across a bulk import, so the desktop configuration is
// resolved once per command invocation.
//
// The scope is the INVOCATION, not the process: zotio's MCP server executes
// this same Cobra tree in-process against one long-lived cli.RootCmd, so a
// process-lifetime cache would let a desktop reconfigured mid-session keep
// being judged by a stale reading — re-enabling the exact misroute this guard
// exists to prevent. resetZoteroFileStorageCache runs from the root
// PersistentPreRunE, which every command passes through.
var (
	zoteroFileStorageVal    zoteroprefs.FileStorage
	zoteroFileStorageErr    error
	zoteroFileStorageLoaded bool
	// zoteroFileStorageMutationRead records that this invocation has already
	// taken its one fresh reading at the planning/mutation boundary.
	zoteroFileStorageMutationRead bool
)

func zoteroFileStorage() (zoteroprefs.FileStorage, error) {
	if !zoteroFileStorageLoaded {
		zoteroFileStorageVal, zoteroFileStorageErr = loadZoteroFileStorage()
		zoteroFileStorageLoaded = true
	}
	return zoteroFileStorageVal, zoteroFileStorageErr
}

// resetZoteroFileStorageCache drops the memoized desktop configuration so the
// next read reflects the desktop as it is now.
func resetZoteroFileStorageCache() {
	zoteroFileStorageVal = zoteroprefs.FileStorage{}
	zoteroFileStorageErr = nil
	zoteroFileStorageLoaded = false
	zoteroFileStorageMutationRead = false
}

// refreshZoteroFileStorageForMutation forces ONE re-read at the boundary where
// an invocation stops planning and starts moving bytes.
//
// Preflight populates the memo while deciding whether a command may run. Apply
// then reused that same snapshot, so the apply-time backstop was a second look
// at the first reading rather than an independent check, and a desktop
// reconfigured in between was judged by a stale answer. Re-reading once here
// closes that window without paying for a read per attachment in a bulk import.
func refreshZoteroFileStorageForMutation() {
	if zoteroFileStorageMutationRead {
		return
	}
	zoteroFileStorageMutationRead = true
	zoteroFileStorageVal = zoteroprefs.FileStorage{}
	zoteroFileStorageErr = nil
	zoteroFileStorageLoaded = false
}

// (The library prefix is parsed by baseURLLibraryPrefix, which anchors to the
// path tail rather than scanning for a pattern anywhere in the URL.)

// storedUploadTargetsGroup reports whether this invocation's writes land in a
// group library.
//
// This has to mirror where writes ACTUALLY go, which is not simply what the
// base URL says:
//
//   - --group (or ZOTERO_GROUP, or a named profile) always wins; newClient
//     rewrites the base and resolveWebWriteBase routes to /groups/<id>.
//   - Otherwise the base URL's own library prefix decides, for a remote base
//     (writes go to that URL unchanged) and for a local one (resolveWebWriteBase
//     maps a local /groups/<id> base to the same group on the Web API).
func storedUploadTargetsGroup(flags *rootFlags) bool {
	if flags == nil {
		return false
	}
	if strings.TrimSpace(flags.group) != "" {
		return true
	}
	cfg, err := config.Load(flags.configPath)
	if err != nil || cfg == nil {
		return false
	}
	return baseURLTargetsGroup(cfg.BaseURL)
}

// baseURLTargetsGroup reports whether a base URL's library prefix names
// a group.
//
// The library prefix is the TAIL of a Zotero base URL, and this enforces that
// rather than merely preferring it. Scanning for the last "/groups/<id>"
// anywhere in the path classified a reverse-proxy or deployment base such as
// /proxy/groups/tenant/v1 as a group, and a false group verdict skips the
// personal-WebDAV refusal entirely — the silent misroute this guard exists to
// prevent. Only the final two non-empty path segments are consulted, so a
// "/groups/" that is not the library prefix cannot be mistaken for one.
func baseURLTargetsGroup(baseURL string) bool {
	kind, _, ok := baseURLLibraryPrefix(baseURL)
	return ok && kind == "groups"
}

// baseURLLibraryPrefix returns the trailing /users/<id> or /groups/<id> library
// segment of a Zotero API base URL. A base whose path does not END in one is
// not a library base and reports ok=false, leaving the caller to decide rather
// than guessing from arbitrary path text.
func baseURLLibraryPrefix(baseURL string) (kind, id string, ok bool) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", "", false
	}
	// Split before decoding: an escaped slash is part of its segment.
	segments := strings.Split(u.EscapedPath(), "/")
	// Trailing slashes are common in configured bases and are not significant.
	for len(segments) > 0 && segments[len(segments)-1] == "" {
		segments = segments[:len(segments)-1]
	}
	if len(segments) < 2 {
		return "", "", false
	}
	kind, kindErr := url.PathUnescape(segments[len(segments)-2])
	id, idErr := url.PathUnescape(segments[len(segments)-1])
	if kindErr != nil || idErr != nil {
		return "", "", false
	}
	if kind != "users" && kind != "groups" {
		return "", "", false
	}
	if id == "" {
		return "", "", false
	}
	return kind, id, true
}

// storedUploadRouteKind describes what the Web API uploader was asked to do.
// It decides whether the refusal can name an actionable local alternative:
// "no local route exists" and "the local route exists but is not available
// right now" are different problems with different fixes.
type storedUploadRouteKind int

const (
	// storedUploadRouteKindUnknown makes no claim about alternatives. Used by
	// the apply-time backstop, which is shared by callers in both situations.
	storedUploadRouteKindUnknown storedUploadRouteKind = iota
	// storedUploadKindExistingItem: the file must attach to an item already in
	// the library, which the connector cannot address at all.
	storedUploadKindExistingItem
	// storedUploadKindCreateFellBack: the item would have been created
	// alongside its file, so the connector could have carried this and
	// something prevented it. That something is recorded, not re-derived.
	storedUploadKindCreateFellBack
)

// storedUploadRoute is the immutable explanation of one refusal's routing.
// The cause is supplied by whoever made the decision; the guard never probes
// to reconstruct it, because a probe answers for now rather than for then.
type storedUploadRoute struct {
	kind  storedUploadRouteKind
	cause webRouteCause
	// noConnectorReparent marks a caller that cannot use the connector
	// re-parent route for this attachment, so its remediation must not tell
	// the operator to switch --via. import apply's attach entries are such a
	// caller: they always upload through the Web API, whatever --via says.
	noConnectorReparent bool
	// noAttachMode marks a command without an --attach-mode flag, so its
	// remediation names 'attachments add' instead.
	noAttachMode bool
	// detail carries the classified connector failure for
	// webRouteCauseConnectorUnavailable.
	detail string
}

// storedUploadRouteUnknown is the no-claim route.
var storedUploadRouteUnknown = storedUploadRoute{kind: storedUploadRouteKindUnknown}

// storedUploadToExistingItem is the route for attaching to an item that is
// already in the library.
var storedUploadToExistingItem = storedUploadRoute{kind: storedUploadKindExistingItem}

// storedUploadImportApplyAttach is the route for an import apply attach entry:
// an item already in the library, in a command whose --via never reaches it.
var storedUploadImportApplyAttach = storedUploadRoute{kind: storedUploadKindExistingItem, noConnectorReparent: true}

// storedUploadImportPDFAttach is the route for import pdf --on-duplicate attach:
// it always uploads through the Web API and has no --attach-mode flag.
var storedUploadImportPDFAttach = storedUploadRoute{kind: storedUploadKindExistingItem, noConnectorReparent: true, noAttachMode: true}

// storedUploadCreateFellBack builds the route for a create that the Web API
// uploader picked up, carrying the recorded reason it did.
func storedUploadCreateFellBack(route createRoute) storedUploadRoute {
	return storedUploadRoute{
		kind:   storedUploadKindCreateFellBack,
		cause:  route.cause,
		detail: route.detail,
	}
}

// storedUploadReason identifies WHICH problem a refusal is about. The three
// are genuinely different — a wrong destination, a destination that is right
// but will never be fetched, and a destination that could not be established —
// and each needs its own remediation. One WebDAV-shaped list of alternatives
// attached to all of them told group callers to use a connector that has no
// group parameter.
type storedUploadReason int

const (
	storedUploadReasonNone storedUploadReason = iota
	// storedUploadReasonWebDAV: the desktop keeps personal files on WebDAV, so
	// a Web API upload lands in the wrong store.
	storedUploadReasonWebDAV
	// storedUploadReasonPersonalSyncOff: personal file syncing is switched off.
	storedUploadReasonPersonalSyncOff
	// storedUploadReasonGroupSyncOff: group file syncing is switched off.
	storedUploadReasonGroupSyncOff
	// storedUploadReasonUnevaluable: Zotero's configuration WAS read, but it
	// names a storage protocol this version of zotio does not model, so the
	// destination cannot be established.
	storedUploadReasonUnevaluable
	// storedUploadReasonPersonalSyncMalformed: sync.storage.enabled is present
	// but not a boolean. The protocol may be perfectly recognised; what cannot
	// be established is whether personal file syncing is on. Kept apart from
	// Unevaluable so the refusal names the preference that is actually broken.
	storedUploadReasonPersonalSyncMalformed
	// storedUploadReasonGroupSyncMalformed: the same for
	// sync.storage.groups.enabled, which gates group-library uploads.
	storedUploadReasonGroupSyncMalformed
	// storedUploadReasonUnreadable: the configuration could not be read at
	// all. Kept distinct from Unevaluable because the remediation and the
	// wording differ: these profiles evidenced only the INABILITY to evaluate,
	// so a refusal must not claim it read a setting from them.
	storedUploadReasonUnreadable
)

// storedUploadVerdict is a refusal, the reason behind it, and the profiles the
// evidence came from, so that the remediation can be chosen from the reason
// instead of assumed and the operator can see WHOSE configuration was read.
type storedUploadVerdict struct {
	reason storedUploadReason
	detail string
	// profiles are the Zotero profile directories that positively evidenced
	// THIS reason — not the representative profile, which is chosen by risk
	// rank over storage modes and can therefore be a profile whose own
	// settings contradict the message.
	//
	// Profile evidence is also not bound to the Zotero ACCOUNT a command
	// targets (see dev/adr/0006), so naming the contributors is how an
	// operator recognises a refusal produced by another account's profile.
	profiles []string
	// route is the routing the refusal was decided for. Only the remediation
	// reads it, to avoid advising a route the calling command cannot take.
	route storedUploadRoute
	// group says the upload targets a group library, where Zotero allows no
	// linked files, so the remediation must not offer one.
	group bool
}

// refused reports whether the upload must not proceed.
func (v storedUploadVerdict) refused() bool { return v.detail != "" }

// storedUploadRefusal reports why a Zotero Web API stored-file upload must not
// run for the targeted library, or "" when it may proceed.
func storedUploadRefusal(ctx context.Context, flags *rootFlags, route storedUploadRoute) string {
	return storedUploadDecision(ctx, flags, route).detail
}

// storedUploadDecision is storedUploadRefusal plus the reason, for callers that
// must tailor remediation or reporting to it.
//
// The decision reads the UNION of hazards across every readable profile, not
// the single representative reading: a profile positively saying "file syncing
// is off" is independent evidence and must not be discarded because a
// different profile happened to have a riskier storage mode.
//
// Absence of evidence still permits the upload — zotio is routinely run against
// the Web API on machines with no desktop at all, and refusing there would
// block correct work for no reason. But INABILITY TO EVALUATE evidence that
// demonstrably exists is not absence, and no longer permits it: an unreadable
// profile, an explicit pin that resolves to nothing, or a storage protocol this
// package cannot decode are all positive signs that the reader is outside its
// contract, and treating them as consent re-opens the misroute.
func storedUploadDecision(ctx context.Context, flags *rootFlags, route storedUploadRoute) storedUploadVerdict {
	if flags != nil && flags.allowZoteroCloud {
		return storedUploadVerdict{}
	}
	fs, err := zoteroFileStorage()
	if err != nil {
		// The reader hands back the paths it could not evaluate alongside the
		// error, so a total read failure still names the files to go and fix.
		return storedUploadVerdict{
			route:  route,
			group:  storedUploadTargetsGroup(flags),
			reason: storedUploadReasonUnreadable,
			detail: fmt.Sprintf(
				"Zotero desktop's file-storage configuration could not be read, so this upload's destination cannot be established (%v)", err),
			profiles: fs.UnreadableProfiles(),
		}
	}
	if fs.AnyUnreadableProfile() {
		group := storedUploadTargetsGroup(flags)
		risk := "a WebDAV setting among them cannot be ruled out and this upload's destination is unproven"
		if group {
			risk = "whether group-library file syncing is on cannot be established"
		}
		return storedUploadVerdict{
			route:  route,
			group:  group,
			reason: storedUploadReasonUnreadable,
			detail: fmt.Sprintf(
				"Zotero desktop has %d profile(s) here whose configuration could not be read, so %s",
				fs.UnreadableProfileCount(), risk),
			profiles: fs.UnreadableProfiles(),
		}
	}
	// Zotero always uses its own storage for group libraries — WebDAV is a
	// personal-library setting — so a Web API upload is the correct route
	// there. Only file syncing being switched off is worth naming.
	if storedUploadTargetsGroup(flags) {
		if fs.AnyGroupSyncDisabled() {
			return storedUploadVerdict{
				route:    route,
				reason:   storedUploadReasonGroupSyncOff,
				detail:   "Zotero desktop has group-library file syncing turned off (sync.storage.groups.enabled is false), so a stored attachment uploaded through the Zotero Web API would be billed against the group owner's storage plan and never downloaded by Zotero",
				profiles: fs.GroupSyncDisabledProfiles(),
			}
		}
		// Present but not a boolean: whether group syncing is on is unknown,
		// which is the same footing as a decoded "off" for this decision.
		if fs.AnyGroupSyncMalformed() {
			return storedUploadVerdict{
				route:    route,
				reason:   storedUploadReasonGroupSyncMalformed,
				detail:   "Zotero desktop's sync.storage.groups.enabled preference is present but is not a boolean, so whether group-library file syncing is on cannot be established and this upload's destination is unproven",
				profiles: fs.GroupSyncMalformedProfiles(),
			}
		}
		return storedUploadVerdict{}
	}

	switch {
	case fs.AnyPersonalWebDAV():
		detail := fmt.Sprintf(
			"Zotero desktop keeps personal-library attachment files on %s, but a stored attachment uploaded through the Zotero Web API always lands in Zotero's own cloud storage and is billed against that storage plan",
			fs.Describe(zoteroprefs.StorageWebDAV))
		if clause := storedUploadRouteClause(route); clause != "" {
			detail += ". " + clause
		}
		if fs.Ambiguous {
			detail += fmt.Sprintf(
				". Zotero has %d profiles here and which one is running cannot be determined, so this reads the WebDAV one; pin it with %s if that is not the profile you use",
				fs.ProfileCount, zoteroprefs.ProfileDirEnv)
		}
		return storedUploadVerdict{reason: storedUploadReasonWebDAV, detail: detail, profiles: fs.PersonalWebDAVProfiles(), route: route}
	case fs.AnyPersonalSyncDisabled():
		// A separate problem from the WebDAV mismatch: the destination is
		// right, but Zotero will never download what is uploaded.
		return storedUploadVerdict{
			route:    route,
			reason:   storedUploadReasonPersonalSyncOff,
			detail:   "Zotero desktop has personal-library file syncing turned off (sync.storage.enabled is false), so a stored attachment uploaded through the Zotero Web API would consume the account's storage plan and never be downloaded by Zotero",
			profiles: fs.PersonalSyncDisabledProfiles(),
		}
	case fs.AnyPersonalModeUnknown():
		// A protocol this package does not model. The destination is not
		// Zotero's cloud by default; it is simply unknown.
		return storedUploadVerdict{
			route:    route,
			reason:   storedUploadReasonUnevaluable,
			detail:   "Zotero desktop is configured with a file-storage protocol this version of zotio does not recognise, so this upload's destination cannot be established",
			profiles: fs.PersonalModeUnknownProfiles(),
		}
	case fs.AnyPersonalSyncMalformed():
		// The protocol may be recognised; only the boolean is unreadable.
		// Saying the protocol is unrecognised would blame a setting the
		// profile got right.
		return storedUploadVerdict{
			route:    route,
			reason:   storedUploadReasonPersonalSyncMalformed,
			detail:   "Zotero desktop's sync.storage.enabled preference is present but is not a boolean, so whether personal-library file syncing is on cannot be established and this upload's destination is unproven",
			profiles: fs.PersonalSyncMalformedProfiles(),
		}
	default:
		return storedUploadVerdict{}
	}
}

// storedUploadRouteClause explains why the local route is not carrying this
// upload. Saying "the connector cannot attach to an existing item" when the
// real problem is that Zotero is closed sends the operator looking for a
// limitation instead of opening an application.
//
// Every branch renders a cause that was RECORDED when the route was chosen.
func storedUploadRouteClause(route storedUploadRoute) string {
	switch route.kind {
	case storedUploadKindExistingItem:
		// The connector still cannot address an existing item directly, but
		// `attachments add --via connector` now reaches one by creating a
		// temporary parent and moving the attachment. Saying "no local route"
		// here contradicted the remediation printed alongside it.
		return "Zotero's connector cannot attach a file to an item that already exists in the library, so the direct Web API upload is refused"
	case storedUploadKindCreateFellBack:
		switch route.cause {
		case webRouteCauseExplicitWeb:
			return "--via web forces the Zotero Web API uploader; '--via auto' (the default) or '--via connector' creates the item and its file together in Zotero desktop, which reaches the configured store"
		case webRouteCauseGroup:
			return "a group target keeps this on the Zotero Web API, because the desktop connector has no group parameter"
		case webRouteCauseNonLocalBase:
			return "the configured base_url is not a local Zotero API, so the desktop connector could not carry this"
		case webRouteCauseConnectorUnavailable:
			clause := "creating the item and its file together in one Zotero desktop session would reach the configured store"
			if route.detail != "" {
				return clause + ", but " + route.detail
			}
			return clause + ", but the desktop connector did not answer"
		default:
			return ""
		}
	default:
		return ""
	}
}

// describeConnectorPingFailure classifies why a connector ping failed, in the
// operator's terms.
//
// Collapsing every failure into "Zotero is not running" made three different
// problems indistinguishable and two of them false. A cancelled or timed-out
// check says nothing about whether Zotero is running, and reporting it as a
// stopped application sends the operator to the wrong fix.
func describeConnectorPingFailure(ctx context.Context, err error) string {
	if err == nil {
		return ""
	}
	// The caller's context dying is a fact about this invocation, not about
	// the desktop. Check it first: a cancelled request also surfaces as a
	// transport error, and the transport reading would be the misleading one.
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled:
		return "the reachability check was cancelled before Zotero answered, so whether the desktop is running is unknown"
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded || errors.As(err, &netErr) && netErr.Timeout():
		return "Zotero did not answer on 127.0.0.1:23119 within the timeout — it may be starting, busy, or stopped"
	}
	const wsaConnRefused syscall.Errno = 10061 // Winsock WSAECONNREFUSED
	if errors.Is(err, syscall.ECONNREFUSED) || runtime.GOOS == "windows" && errors.Is(err, wsaConnRefused) {
		return "the connector refused the connection — start Zotero if it is not running, or check its connector settings"
	}
	// A reachable port that answered wrongly is a different problem again, and
	// the operator needs the actual error to act on it.
	return fmt.Sprintf("the desktop connector on 127.0.0.1:23119 did not answer usably (%v)", err)
}

// storedUploadRefusalRemediation lists the routes that do reach a file store
// other than Zotero's cloud, chosen for the reason actually being refused.
//
// A single WebDAV-shaped list was wrong for the other reasons: it told a group
// caller to create the item with '--via connector', which has no group
// parameter, and promised that attaching in Zotero desktop would sync the
// bytes, which is exactly what a syncing-disabled profile will not do.
func storedUploadRefusalRemediation(reason storedUploadReason) []string {
	return storedUploadRefusalSteps(storedUploadVerdict{reason: reason})
}

// storedUploadRefusalSteps is the remediation for a specific verdict, so it can
// name the profile the evidence came from.
//
// Profile evidence is machine-wide and not bound to the Zotero account a
// command targets (dev/adr/0006-unbound-profile-evidence.md). A profile
// belonging to a DIFFERENT account can therefore refuse a correct upload, and
// the only way an operator recognises that is by being told which profile was
// read and how to point at another one.
func storedUploadRefusalSteps(v storedUploadVerdict) []string {
	linkedFile := "Use '--attach-mode linked-file' to record the local path without uploading; the file stays on this machine and is not synced."
	if v.route.noAttachMode {
		linkedFile = "Or record the local path without uploading: 'zotio attachments add <existing-key> <file> --attach-mode linked-file'; the file stays on this machine and is not synced."
	}
	const override = "Pass --allow-zotero-cloud to upload into Zotero's cloud storage anyway."

	pin := fmt.Sprintf("Point %s at the Zotero profile this library belongs to, so the destination can be established.", zoteroprefs.ProfileDirEnv)
	if len(v.profiles) > 0 {
		// Every contributor is named, not just one: the hazard may come from a
		// profile the operator forgot exists, and a refusal naming a single
		// path invites them to check that path, find it innocent, and
		// conclude zotio is broken.
		named := make([]string, 0, len(v.profiles))
		for _, p := range v.profiles {
			named = append(named, sanitizeForTerminal(p))
		}
		// Plural agreement runs through the whole sentence: the predicate noun
		// and the trailing pronoun both refer back to the subject.
		subject, verb, predicate, pronoun := "profile", "is", "the profile", "it is"
		if len(named) > 1 {
			subject, verb, predicate, pronoun = "profiles", "are", "profiles", "they are"
		}
		joined := strings.Join(named, ", ")
		if v.reason == storedUploadReasonUnreadable {
			// These profiles evidenced only the inability to evaluate them.
			// Saying a reading "came from" them would be false, and would
			// send the operator looking for a setting in a file zotio never
			// managed to parse.
			pin = fmt.Sprintf("Zotio could not read %s %s; fix the file's permissions or contents, or point %s at a profile it can read.",
				subject, joined, zoteroprefs.ProfileDirEnv)
		} else {
			pin = fmt.Sprintf("This reading came from %s %s, which %s not necessarily %s for the account you are writing to; point %s at the right one if %s not.",
				subject, joined, verb, predicate, zoteroprefs.ProfileDirEnv, pronoun)
		}
	}

	switch v.reason {
	case storedUploadReasonPersonalSyncOff:
		return []string{
			"Turn personal file syncing back on in Zotero: Settings -> Sync -> File Syncing -> 'Sync attachment files in My Library'.",
			pin,
			linkedFile,
			override,
		}
	case storedUploadReasonGroupSyncOff:
		return []string{
			"Turn group file syncing back on in Zotero: Settings -> Sync -> File Syncing -> 'Sync attachment files in group libraries'.",
			// The group hazard is attributed like every other one, so the
			// contributing profiles must be named here too: omitting them
			// leaves doctor showing the risk-ranked representative, which for
			// a group refusal is routinely a profile that evidenced nothing.
			pin,
			override,
		}
	case storedUploadReasonPersonalSyncMalformed:
		return []string{
			"Re-save the preference in Zotero (toggle Settings -> Sync -> File Syncing -> 'Sync attachment files in My Library'), or remove the malformed sync.storage.enabled line from that profile's prefs.js while Zotero is closed.",
			pin,
			linkedFile,
			override,
		}
	case storedUploadReasonGroupSyncMalformed:
		return []string{
			"Re-save the preference in Zotero (toggle Settings -> Sync -> File Syncing -> 'Sync attachment files in group libraries'), or remove the malformed sync.storage.groups.enabled line from that profile's prefs.js while Zotero is closed.",
			pin,
			override,
		}
	case storedUploadReasonUnevaluable, storedUploadReasonUnreadable:
		if v.group {
			return []string{pin, override}
		}
		return []string{
			pin,
			linkedFile,
			override,
		}
	default:
		if v.route.kind == storedUploadKindCreateFellBack {
			return []string{
				"With a local Zotero base URL and Zotero desktop running, use 'zotio import apply --attach-mode stored --via connector' to create the item and its file in one session.",
				pin,
				linkedFile,
				override,
			}
		}
		if v.route.noAttachMode {
			return []string{
				"'--via connector' does not help here: 'import pdf --on-duplicate attach' always uploads through the Web API. Attach the file with 'zotio attachments add <existing-key> <file> --via connector', which creates a temporary parent plus the file in one desktop session, moves the attachment onto your item, and trashes the temporary parent (Zotero desktop must be running).",
				"Or attach the file by hand in Zotero desktop (right-click the item -> Add Attachment -> Attach Stored Copy of File); Zotero can sync the file to your store when file syncing is on.",
				pin,
				linkedFile,
				override,
			}
		}
		if v.route.noConnectorReparent {
			return []string{
				"'--via connector' does not help here: 'import apply' uploads every attach entry through the Web API, so the same refusal repeats. Attach those files one at a time with 'zotio attachments add <existing-key> <file> --via connector', which creates a temporary parent plus the file in one desktop session, moves the attachment onto your item, and trashes the temporary parent (Zotero desktop must be running, and one throwaway item is created and trashed in your library). Then remove the attach entries from the manifest.",
				"New-item creates in the manifest can use 'zotio import apply --attach-mode stored --via connector' once no attach entries remain.",
				"Or attach the file by hand in Zotero desktop (right-click the item -> Add Attachment -> Attach Stored Copy of File); Zotero can sync the file to your store when file syncing is on.",
				pin,
				linkedFile,
				override,
			}
		}
		return []string{
			"Use '--via connector' to route the bytes through Zotero desktop instead of uploading them: zotio creates a temporary parent plus the file in one connector session, moves the attachment onto your item, and trashes the temporary parent. Requires Zotero desktop running, and it creates and trashes one throwaway item in your library.",
			"For a NEW item, create it and its file in one desktop session instead: 'zotio import apply --attach-mode stored --via connector'.",
			"Or attach the file by hand in Zotero desktop (right-click the item -> Add Attachment -> Attach Stored Copy of File); Zotero can sync the file to your store when file syncing is on.",
			pin,
			linkedFile,
			override,
		}
	}
}

// guardStoredUpload is the apply-time backstop. Every stored Web API upload
// funnels through applyStoredUpload, so placing the check there catches the
// routes that preflight cannot decide in advance: import apply's per-entry
// fallback to the Web route, and import pdf's retro-attach onto a duplicate.
//
// Those callers sit on both sides of the existing-item split. A caller that
// knows its route sets storedUploadRequest.Route; without one this makes no
// claim about alternatives.
func guardStoredUpload(ctx context.Context, flags *rootFlags, route storedUploadRoute) error {
	refreshZoteroFileStorageForMutation()
	verdict := storedUploadDecision(ctx, flags, route)
	if !verdict.refused() {
		return nil
	}
	return fmt.Errorf("refusing stored upload: %s; %s", verdict.detail,
		strings.Join(storedUploadRefusalSteps(verdict), " "))
}

// refuseStoredWebUpload emits the standard precondition_unmet envelope when a
// command is about to use the Zotero Web API stored-file uploader against a
// library whose files Zotero keeps elsewhere. Returns nil when the upload may
// proceed, so callers can guard inline.
func refuseStoredWebUpload(cmd *cobra.Command, flags *rootFlags, capability string, route storedUploadRoute) error {
	verdict := storedUploadDecision(cmd.Context(), flags, route)
	if !verdict.refused() {
		return nil
	}
	return emitPreconditionUnmetWithRemediation(cmd.OutOrStdout(), flags, capability,
		preconditionZoteroFileStorage, verdict.detail,
		storedUploadRefusalSteps(verdict))
}

// addDoctorFileStorageReport records where Zotero desktop keeps attachment
// files, and whether stored uploads are consequently refused. Reported for the
// library this invocation targets, since WebDAV is personal-library only.
func addDoctorFileStorageReport(ctx context.Context, report map[string]any, flags *rootFlags) {
	fs, err := zoteroFileStorage()
	if err != nil {
		outcome := "stored uploads are refused because the destination cannot be established"
		if flags != nil && flags.allowZoteroCloud {
			outcome = "stored uploads forced into Zotero's cloud storage by --allow-zotero-cloud"
		}
		report["file_storage"] = sanitizeForTerminal(fmt.Sprintf("unreadable (%v); %s", err, outcome))
		// The reader returns the paths it could not evaluate alongside the
		// error, so the operator learns which files to fix, not just that
		// something failed. Rendered in human output via the hint.
		hint := fmt.Sprintf("point %s at the Zotero profile this library belongs to", zoteroprefs.ProfileDirEnv)
		if flags == nil || !flags.allowZoteroCloud {
			hint += ", or pass --allow-zotero-cloud"
		}
		if unreadable := fs.UnreadableProfiles(); len(unreadable) > 0 {
			report["file_storage_unreadable_profiles"] = sanitizeForTerminal(strings.Join(unreadable, ", "))
			hint = fmt.Sprintf("could not read %s; fix those files, %s", strings.Join(unreadable, ", "), hint)
		}
		report["file_storage_hint"] = sanitizeForTerminal(hint)
		return
	}
	if !fs.Found() {
		report["file_storage"] = "unknown (no Zotero desktop profile found; stored uploads are allowed)"
		return
	}
	// Values derived from another application's config file are not trusted
	// display text; doctor prints report values verbatim.
	report["file_storage_profile"] = sanitizeForTerminal(fs.ProfilePath)

	lib, scope := fs.Personal(), "personal library"
	if storedUploadTargetsGroup(flags) {
		lib, scope = fs.Group(), "group libraries"
	}
	desc := fmt.Sprintf("%s (%s)", fs.Describe(lib.Mode), scope)
	// Report file syncing from the same hazard UNION the guard decides on. The
	// representative profile's own flag disagreed with the verdict whenever a
	// sibling profile was the one with syncing switched off, so doctor showed
	// an enabled library and refused it in the same breath.
	syncOff := !lib.Enabled
	if scope == "personal library" {
		syncOff = syncOff || fs.AnyPersonalSyncDisabled()
	} else {
		syncOff = syncOff || fs.AnyGroupSyncDisabled()
	}
	if syncOff {
		desc += ", file syncing off"
	}

	// Hints accumulate: an ambiguous refusal needs BOTH how to work around the
	// refusal and how to resolve the ambiguity that produced it.
	var hints []string
	if fs.Ambiguous {
		desc += fmt.Sprintf(", ambiguous across %d profiles", fs.ProfileCount)
		hints = append(hints, fmt.Sprintf("several Zotero profiles exist and the running one cannot be determined; pin it with %s", zoteroprefs.ProfileDirEnv))
	}
	if fs.AnyUnreadableProfile() {
		desc += fmt.Sprintf(", %d unreadable", fs.UnreadableProfileCount())
		// Naming the path is the difference between "something is wrong" and a
		// fixable permission or corruption problem. The count alone is the
		// --json-only failure this report has already been fixed for twice, so
		// the paths go in the hint, which the human renderer prints.
		unreadable := fs.UnreadableProfiles()
		report["file_storage_unreadable_profiles"] = sanitizeForTerminal(strings.Join(unreadable, ", "))
		hints = append(hints, fmt.Sprintf("could not read %s; fix those files so their storage setting can be evaluated", strings.Join(unreadable, ", ")))
	}

	verdict := storedUploadDecision(ctx, flags, storedUploadRouteUnknown)
	switch {
	case verdict.refused():
		desc += " — stored uploads via the Web API are refused: " + refusalSummary(verdict.reason)
		// Which profiles actually evidenced the refusal, which is not
		// necessarily file_storage_profile: that one is the risk-ranked
		// representative and may not be a contributor at all.
		if len(verdict.profiles) > 0 {
			report["file_storage_evidence_profiles"] = sanitizeForTerminal(strings.Join(verdict.profiles, ", "))
		}
		// The doctor hint mirrors the refusal's own remediation, so the two
		// surfaces cannot drift into giving different advice.
		hints = append(hints, strings.Join(storedUploadRefusalSteps(verdict), " "))
	case flags != nil && flags.allowZoteroCloud:
		desc += " — stored uploads forced into Zotero's cloud storage by --allow-zotero-cloud"
	default:
		desc += " — stored uploads via the Web API reach the configured store"
	}
	report["file_storage"] = sanitizeForTerminal(desc)
	if len(hints) > 0 {
		report["file_storage_hint"] = sanitizeForTerminal(strings.Join(hints, "; also: "))
	}
}

// refusalSummary names, in a few words, which problem doctor is reporting.
func refusalSummary(reason storedUploadReason) string {
	switch reason {
	case storedUploadReasonNone:
		// Not a refusal; nothing to summarise.
		return ""
	case storedUploadReasonWebDAV:
		return "they would go to Zotero's cloud storage instead of the configured WebDAV store"
	case storedUploadReasonPersonalSyncOff:
		return "personal-library file syncing is off, so Zotero would never download them"
	case storedUploadReasonGroupSyncOff:
		return "group-library file syncing is off, so Zotero would never download them"
	case storedUploadReasonUnevaluable:
		return "the file-storage protocol is not recognised, so the destination could not be established"
	case storedUploadReasonPersonalSyncMalformed:
		return "sync.storage.enabled is not a boolean, so whether personal-library file syncing is on could not be established"
	case storedUploadReasonGroupSyncMalformed:
		return "sync.storage.groups.enabled is not a boolean, so whether group-library file syncing is on could not be established"
	case storedUploadReasonUnreadable:
		return "Zotero's configuration could not be read, so the destination could not be established"
	default:
		return "the destination is not the configured store"
	}
}
