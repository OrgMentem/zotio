// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The `schema drift` probe captures a
// baseline fingerprint of the running Zotero's item-type/field schema and diffs a
// later live fetch against it, so a Zotero upgrade's new (or removed) item types,
// fields, and creator fields are surfaced. The schema is global to a Zotero install,
// not per-library, so the baseline is NOT group-scoped.

package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/store"
)

// schemaSnapshot is an order-independent fingerprint of a Zotero install's
// item-type/field schema. Every slice is sorted and per-type maps are keyed by
// item type, so two snapshots of the same schema compare equal regardless of API
// response ordering — drift output is therefore deterministic. TypeFields and
// TypeCreators are populated only under --deep.
type schemaSnapshot struct {
	SchemaVersion string              `json:"schema_version,omitempty"`
	ItemTypes     []string            `json:"item_types"`
	ItemFields    []string            `json:"item_fields"`
	CreatorFields []string            `json:"creator_fields"`
	TypeFields    map[string][]string `json:"type_fields,omitempty"`
	TypeCreators  map[string][]string `json:"type_creators,omitempty"`
}

// schemaDelta is one section's added/removed members between two snapshots.
type schemaDelta struct {
	Section string   `json:"section"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

func newSchemaDriftCmd(flags *rootFlags) *cobra.Command {
	var deep bool
	var update bool
	var failOnDrift bool
	var baselinePath string
	var dbFlag string

	cmd := &cobra.Command{
		Use:   "drift",
		Short: "Detect Zotero schema changes (new/removed item types and fields) vs a saved baseline",
		Long: `Capture a baseline fingerprint of the running Zotero's item-type and field
schema, then on later runs report what changed. Use this after upgrading Zotero
to see which item types, fields, or creator fields a new version added or removed
— the deltas the CLI may not yet model.

The first run captures the baseline. Re-run after an upgrade to see drift. Pass
--update to adopt the current live schema as the new baseline. Deep checks fetch
per-item-type fields and creator types from Zotero in parallel by default. Pass
--db to read those values from an explicitly synced local snapshot instead. The
snapshot must be complete and match Zotero's live schema version. Refresh it in
two steps: 'zotio sync --resources schema', then 'zotio sync --resources
schema-item-type-fields,schema-item-type-creator-types'. The baseline is stored
as schema-baseline.json in the zotio data directory (override with --baseline) and is
shared across libraries because the schema is global to the Zotero install.

In JSON, "compared" says what was compared: "global" (the item-type, field and
creator-field lists) or "deep" (also the per-type lists). It is null on a first
capture, which compares nothing.

--fail-on-drift exits 11 when drift is reported. It exits 9 when drift cannot be
ruled out: there is no baseline yet, or the run was not --deep and the schema
version changed or is unknown. In both cases the baseline is not written, even
with --update. For a scheduled check, capture the baseline with --deep first.`,
		Example: `  # Capture a baseline on the current Zotero version
  zotio schema drift

  # After upgrading Zotero, see what changed
  zotio schema drift

  # Include live per-item-type field/creator validity
  zotio schema drift --deep

  # Use an explicitly synced deep snapshot instead
  zotio schema drift --deep --db ./data.db

  # Fail a scheduled job on drift (exit 11)
  zotio schema drift --deep --fail-on-drift

  # Re-baseline to the current schema
  zotio schema drift --update`,
		Annotations: map[string]string{"mcp:read-only": "true", "mcp:writes-files": "true", "mcp:hidden": "true"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireLiveOnlySource(flags, "schema drift", "the live Zotero schema"); err != nil {
				return err
			}
			// Schema endpoints are global; newSchemaClient strips the library prefix.
			c, err := newSchemaClient(flags)
			if err != nil {
				return err
			}
			c.NoCache = true

			var schemaDB *store.Store
			if deep && dbFlag != "" {
				dbPath, err := resolveDBPath(dbFlag, "zotio")
				if err != nil {
					return err
				}
				schemaDB, err = store.OpenReadOnlyContext(cmd.Context(), dbPath)
				if err != nil {
					if cmd.Context().Err() != nil {
						return cmd.Context().Err()
					}
					return refuseDeepSchemaCache(cmd, flags, fmt.Sprintf("the cached deep schema at %s cannot be opened: %v", dbPath, err))
				}
				defer schemaDB.Close()
			}

			path := baselinePath
			if path == "" {
				path, err = schemaBaselinePath()
				if err != nil {
					return err
				}
			}
			if failOnDrift {
				if err := requireSchemaDriftBaseline(path); err != nil {
					return err
				}
			}
			// Only baseline writers take the output lock; pure comparisons
			// stay lock-free. A writer is an --update run or a first capture
			// (no baseline file yet). The existence probe here decides lock
			// eligibility only; the transactional baseline load below still
			// happens inside the lock for writers.
			wantsWrite := update
			if !wantsWrite {
				if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
					wantsWrite = true
				}
			}
			// Write through the resolved target, not a symlink at the named
			// path: atomic rename over that link would leave its referent stale.
			baselineFile := path
			// --dry-run computes and reports the drift but never publishes the
			// baseline; it names the file a real run would create or replace.
			publish := func(snap schemaSnapshot) error {
				if err := cmd.Context().Err(); err != nil {
					return err
				}
				if flags.dryRun {
					return previewDryRunFileWrite(cmd.ErrOrStderr(), "the schema baseline", path)
				}
				return saveSchemaBaseline(baselineFile, snap)
			}
			gate := func(deltas []schemaDelta, live schemaSnapshot, baseVersion string, deep bool) error {
				if !failOnDrift {
					return nil
				}
				return schemaDriftGate(deltas, baseVersion, live.SchemaVersion, deep)
			}
			// report renders a comparison, then applies --fail-on-drift to it.
			report := func(updated bool, deltas []schemaDelta, live schemaSnapshot, baseVersion string, deep bool) error {
				if err := renderSchemaDrift(cmd, flags, false, updated, deltas, path, live, baseVersion, deep); err != nil {
					return err
				}
				return gate(deltas, live, baseVersion, deep)
			}
			run := func() error {
				itemTypes, schemaVersion, err := probeSchemaVersion(cmd.Context(), c)
				if err != nil {
					return classifyAPIError(err, flags)
				}

				base, ok, err := loadSchemaBaseline(baselineFile)
				if err != nil {
					return err
				}

				// A baseline removed after the existence probe must not turn a
				// lock-free comparison into an uncoordinated first capture, or a gated
				// run into a capture that passes.
				if !ok && (!wantsWrite || failOnDrift) {
					return preconditionErr(fmt.Errorf("schema baseline %q disappeared during comparison; retry to capture it under the output lock", path))
				}
				// First run: capture a full baseline.
				if !ok {
					live, err := completeSnapshot(cmd.Context(), c, schemaDB, itemTypes, schemaVersion, deep)
					if err != nil {
						return classifySchemaSnapshotError(cmd, flags, err)
					}
					if err := publish(live); err != nil {
						return err
					}
					return renderSchemaDrift(cmd, flags, true, false, nil, path, live, "", deep)
				}

				// An unchanged version can save the two remaining global reads,
				// but never discard a difference already seen in /itemTypes.
				// A deep baseline may have come from a different --db with the
				// same version: compare the selected source, including live.
				if !deep && !update && schemaVersion != "" && base.SchemaVersion == schemaVersion && slices.Equal(base.ItemTypes, itemTypes) {
					return report(false, nil, base, base.SchemaVersion, false)
				}

				// A shallow --update of a deep baseline would drop its per-type
				// maps uncompared, so it compares and publishes them too.
				compareDeep := deep || (update && (base.TypeFields != nil || base.TypeCreators != nil))
				live, err := completeSnapshot(cmd.Context(), c, schemaDB, itemTypes, schemaVersion, compareDeep)
				if err != nil {
					return classifySchemaSnapshotError(cmd, flags, err)
				}
				deltas := diffSnapshots(base, live)
				// A gated run that does not pass keeps the baseline it failed against.
				adopt := update && gate(deltas, live, base.SchemaVersion, compareDeep) == nil
				if adopt {
					if err := publish(live); err != nil {
						return err
					}
				}
				return report(adopt && !flags.dryRun, deltas, live, base.SchemaVersion, compareDeep)
			}
			// A dry run publishes nothing, so it stays lock-free like a pure
			// comparison: the lock is itself a file beside the baseline.
			if !wantsWrite || flags.dryRun {
				return run()
			}
			// The baseline is a named output in the collision namespace
			// (ADR-0005): the canonical lock is acquired before the first
			// source request and the baseline load, and held through the
			// atomic publication.
			lockPath, canonicalTarget, err := outputWriterLockPath(path)
			if err != nil {
				return fmt.Errorf("resolving output path: %w", err)
			}
			baselineFile = canonicalTarget
			return withPathWriterLock(cmd, lockPath, fmt.Sprintf("schema drift baseline to %q", canonicalTarget), run)
		},
	}
	cmd.Flags().BoolVar(&deep, "deep", false, "Also diff per-item-type field and creator-type validity (live by default; use --db for an explicit cache)")
	cmd.Flags().BoolVar(&update, "update", false, "Adopt the current live schema as the new baseline after reporting")
	cmd.Flags().BoolVar(&failOnDrift, "fail-on-drift", false, "Exit 11 for drift, or 9 when drift cannot be ruled out (no baseline, or a changed or unknown schema version without --deep); the baseline is then not written")
	cmd.Flags().StringVar(&baselinePath, "baseline", "", "Baseline file path (default: schema-baseline.json in the zotio data directory)")
	cmd.Flags().StringVar(&dbFlag, "db", "", "Read the deep schema from this explicitly synced database instead of Zotero")
	return cmd
}

// probeSchemaVersion fetches the item-types list plus the Zotero-Schema-Version
// response header in a single request — enough to short-circuit a drift check when
// the schema version is unchanged. schemaVersion is empty when the header is absent.
func probeSchemaVersion(ctx context.Context, c *client.Client) (itemTypes []string, schemaVersion string, err error) {
	body, version, err := c.GetWithHeaderContext(ctx, "/itemTypes", nil, "Zotero-Schema-Version")
	if err != nil {
		return nil, "", err
	}
	itemTypes, err = decodeSchemaList(body, "/itemTypes", "itemType")
	return itemTypes, version, err
}

var errDeepSchemaCachePrecondition = errors.New("cached deep schema precondition unmet")

// completeSnapshot fills in the global schema lists. A deep run reads an
// explicitly selected, verified cache when possible. Otherwise it retains the
// live per-type path and fans those requests out to avoid serial latency.
func completeSnapshot(ctx context.Context, c *client.Client, db *store.Store, itemTypes []string, schemaVersion string, deep bool) (schemaSnapshot, error) {
	snap := schemaSnapshot{SchemaVersion: schemaVersion, ItemTypes: itemTypes}
	// Even when /itemTypes omits its version, the remaining headers must
	// agree. The first header may arrive in a parallel per-type request.
	// Only the original probe can vouch for a cache or a shallow gate.
	var first sync.Once
	var expected string
	fetch := func(ctx context.Context, path string, params map[string]string, key string) ([]string, error) {
		data, version, err := c.GetWithHeaderContext(ctx, path, params, "Zotero-Schema-Version")
		if err != nil {
			return nil, err
		}
		if version != "" {
			first.Do(func() { expected = cmp.Or(schemaVersion, version) })
			if version != expected {
				return nil, fmt.Errorf("Zotero-Schema-Version changed from %q to %q while reading %s; run the command again", expected, version, path)
			}
		}
		return decodeSchemaList(data, path, key)
	}
	var err error
	if snap.ItemFields, err = fetch(ctx, "/itemFields", nil, "field"); err != nil {
		return snap, err
	}
	if snap.CreatorFields, err = fetch(ctx, "/creatorFields", nil, "field"); err != nil {
		return snap, err
	}
	if !deep {
		return snap, nil
	}
	if db != nil && schemaVersion != "" {
		fields, creators, available, err := cachedDeepSchema(db, itemTypes, schemaVersion)
		if ctx.Err() != nil {
			return snap, ctx.Err()
		}
		if err != nil {
			return snap, err
		}
		if available {
			snap.TypeFields = fields
			snap.TypeCreators = creators
			return snap, nil
		}
	}

	type liveTypeSchema struct {
		fields   []string
		creators []string
	}
	results, fanoutErrs := cliutil.FanoutRun(ctx, itemTypes,
		func(itemType string) string { return itemType },
		func(fctx context.Context, itemType string) (liveTypeSchema, error) {
			fields, err := fetch(fctx, "/itemTypeFields", map[string]string{"itemType": itemType}, "field")
			if err != nil {
				return liveTypeSchema{}, err
			}
			creators, err := fetch(fctx, "/itemTypeCreatorTypes", map[string]string{"itemType": itemType}, "creatorType")
			return liveTypeSchema{fields: fields, creators: creators}, err
		})
	if err := FanoutReportErrors(fanoutErrs); err != nil {
		return snap, fmt.Errorf("fetching live deep schema: %w", err)
	}
	snap.TypeFields = make(map[string][]string, len(itemTypes))
	snap.TypeCreators = make(map[string][]string, len(itemTypes))
	for _, result := range results {
		snap.TypeFields[result.Source] = result.Value.fields
		snap.TypeCreators[result.Source] = result.Value.creators
	}
	return snap, nil
}

// cachedDeepSchema returns available=false when the optional checkpoint table
// cannot be read. Version-9 stores created before deep schema sync can have that
// shape, and a concurrent migration can expose it briefly. Both cases retain the
// live path. A readable but stale or partial cache is an explicit precondition
// failure because --db selected that cache.
func cachedDeepSchema(db *store.Store, itemTypes []string, schemaVersion string) (map[string][]string, map[string][]string, bool, error) {
	fieldsVersion, err := db.ZoteroSchemaVersion("schema-item-type-fields")
	if err != nil {
		return nil, nil, false, nil
	}
	creatorsVersion, err := db.ZoteroSchemaVersion("schema-item-type-creator-types")
	if err != nil {
		return nil, nil, false, nil
	}
	if fieldsVersion != schemaVersion || creatorsVersion != schemaVersion {
		return nil, nil, true, fmt.Errorf(
			"%w: cached deep schema is stale (live %q, fields %q, creator types %q)",
			errDeepSchemaCachePrecondition, schemaVersion, fieldsVersion, creatorsVersion,
		)
	}

	fieldsByType := make(map[string][]string, len(itemTypes))
	creatorsByType := make(map[string][]string, len(itemTypes))
	for _, itemType := range itemTypes {
		fields, err := db.SchemaItemTypeFields(itemType)
		if err != nil {
			return nil, nil, true, fmt.Errorf("%w: cached fields for item type %s are missing or unreadable: %w", errDeepSchemaCachePrecondition, itemType, err)
		}
		fieldsByType[itemType], err = decodeSchemaList(fields, "/itemTypeFields", "field")
		if err != nil {
			return nil, nil, true, fmt.Errorf("%w: %w", errDeepSchemaCachePrecondition, err)
		}
		creatorTypes, err := db.SchemaItemTypeCreatorTypes(itemType)
		if err != nil {
			return nil, nil, true, fmt.Errorf("%w: cached creator types for item type %s are missing or unreadable: %w", errDeepSchemaCachePrecondition, itemType, err)
		}
		creatorsByType[itemType], err = decodeSchemaList(creatorTypes, "/itemTypeCreatorTypes", "creatorType")
		if err != nil {
			return nil, nil, true, fmt.Errorf("%w: %w", errDeepSchemaCachePrecondition, err)
		}
	}
	return fieldsByType, creatorsByType, true, nil
}

func classifySchemaSnapshotError(cmd *cobra.Command, flags *rootFlags, err error) error {
	if errors.Is(err, errDeepSchemaCachePrecondition) {
		return refuseDeepSchemaCache(cmd, flags, strings.TrimPrefix(err.Error(), errDeepSchemaCachePrecondition.Error()+": "))
	}
	return classifyAPIError(err, flags)
}

func refuseDeepSchemaCache(cmd *cobra.Command, flags *rootFlags, detail string) error {
	return emitPreconditionUnmetWithRemediation(
		cmd.OutOrStdout(),
		flags,
		"schema drift --deep --db",
		preconditionSyncedStore,
		detail,
		[]string{
			"Run 'zotio sync --resources schema' to refresh the live item-type schema.",
			"Run 'zotio sync --resources schema-item-type-fields,schema-item-type-creator-types' to refresh the deep snapshot.",
			"Retry 'zotio schema drift --deep --db <path>', or omit --db to fetch the deep schema live.",
		},
	)
}

// decodeSchemaList extracts the sorted, de-duplicated string values of `key` from a
// Zotero schema array response. `path` is used only for error context. JSON null
// is refused: it unmarshals into an empty list without error, so a poisoned or
// swallowed response would read as an authoritative empty schema.
func decodeSchemaList(data json.RawMessage, path, key string) ([]string, error) {
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("parsing %s response: %w", path, err)
	}
	if rows == nil {
		return nil, fmt.Errorf("parsing %s response: expected a JSON array, got null", path)
	}
	seen := make(map[string]struct{}, len(rows))
	out := make([]string, 0, len(rows))
	for i, row := range rows {
		var s string
		if json.Unmarshal(row[key], &s) != nil || s == "" {
			return nil, fmt.Errorf("parsing %s response: element %d has no %q string", path, i, key)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// diffSnapshots computes the ordered list of deltas from base to live. Per-type
// sections are emitted only for item types present in BOTH snapshots with deep
// data, so a wholly new/removed type shows up once (in item-types) rather than
// re-listing all its fields. When the baseline lacks deep maps (shallow baseline)
// but live has them (--deep after a shallow capture), every live type's fields
// and creators are reported as added so the run cannot falsely claim a clean
// deep audit — the user sees the per-type data is newly baselined.
func diffSnapshots(base, live schemaSnapshot) []schemaDelta {
	var deltas []schemaDelta
	if d := diffStringSets("item-types", base.ItemTypes, live.ItemTypes); d != nil {
		deltas = append(deltas, *d)
	}
	if d := diffStringSets("item-fields", base.ItemFields, live.ItemFields); d != nil {
		deltas = append(deltas, *d)
	}
	if d := diffStringSets("creator-fields", base.CreatorFields, live.CreatorFields); d != nil {
		deltas = append(deltas, *d)
	}
	if live.TypeFields != nil {
		if base.TypeFields == nil {
			for _, it := range sortedKeys(live.TypeFields) {
				if d := diffStringSets("type-fields:"+it, nil, live.TypeFields[it]); d != nil {
					deltas = append(deltas, *d)
				}
			}
		} else {
			for _, it := range sharedKeys(base.TypeFields, live.TypeFields) {
				if d := diffStringSets("type-fields:"+it, base.TypeFields[it], live.TypeFields[it]); d != nil {
					deltas = append(deltas, *d)
				}
			}
		}
	}
	if live.TypeCreators != nil {
		if base.TypeCreators == nil {
			for _, it := range sortedKeys(live.TypeCreators) {
				if d := diffStringSets("type-creators:"+it, nil, live.TypeCreators[it]); d != nil {
					deltas = append(deltas, *d)
				}
			}
		} else {
			for _, it := range sharedKeys(base.TypeCreators, live.TypeCreators) {
				if d := diffStringSets("type-creators:"+it, base.TypeCreators[it], live.TypeCreators[it]); d != nil {
					deltas = append(deltas, *d)
				}
			}
		}
	}
	return deltas
}

// diffStringSets returns a delta of members added (in live, not base) and removed
// (in base, not live), or nil when the sets are identical.
func diffStringSets(section string, base, live []string) *schemaDelta {
	added := setDifference(live, base)
	removed := setDifference(base, live)
	if len(added) == 0 && len(removed) == 0 {
		return nil
	}
	return &schemaDelta{Section: section, Added: added, Removed: removed}
}

// setDifference returns the sorted members of a that are not in b.
func setDifference(a, b []string) []string {
	inB := make(map[string]struct{}, len(b))
	for _, v := range b {
		inB[v] = struct{}{}
	}
	var out []string
	for _, v := range a {
		if _, ok := inB[v]; !ok {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// sharedKeys returns the sorted item types present in both maps.
func sharedKeys(a, b map[string][]string) []string {
	var out []string
	for k := range a {
		if _, ok := b[k]; ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// sortedKeys returns the sorted keys of m.
func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// schemaBaselinePath returns the default baseline location next to the local
// stores. It is intentionally not group-scoped: the Zotero schema is global to
// the install, identical across personal and group libraries.
func schemaBaselinePath() (string, error) {
	dir, err := cliutil.DataDir()
	if err != nil {
		return "", fmt.Errorf("resolving schema baseline path: %w", err)
	}
	return filepath.Join(dir, "schema-baseline.json"), nil
}

// libraryPrefixRE matches the /users/<id> or /groups/<id> library segment of a
// Zotero API base URL.
var libraryPrefixRE = regexp.MustCompile(`/(users|groups)/[^/]+`)

// stripLibraryPrefix removes the library segment from a base URL so global
// schema endpoints resolve under /api directly (e.g.
// http://localhost:23119/api/users/0 -> http://localhost:23119/api).
func stripLibraryPrefix(baseURL string) string {
	return libraryPrefixRE.ReplaceAllString(baseURL, "")
}

// newSchemaClient builds a client whose base URL has the /users|groups/<id> library
// segment stripped, because Zotero's schema/type endpoints (itemTypes, itemFields,
// itemTypeFields, itemTypeCreatorTypes, creatorFields, items/new) are global, served
// under /api directly.
func newSchemaClient(flags *rootFlags) (*client.Client, error) {
	c, err := flags.newClient()
	if err != nil {
		return nil, err
	}
	c.BaseURL = stripLibraryPrefix(c.BaseURL)
	return c, nil
}

func loadSchemaBaseline(path string) (schemaSnapshot, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return schemaSnapshot{}, false, nil
	}
	if err != nil {
		return schemaSnapshot{}, false, fmt.Errorf("reading schema baseline: %w", err)
	}
	var snap schemaSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return schemaSnapshot{}, false, fmt.Errorf("parsing schema baseline %s: %w", path, err)
	}
	// Neither a partial JSON object nor a partial per-type map can prove
	// that a field is unchanged. In particular, sharedKeys skips absent types.
	if snap.ItemTypes == nil || snap.ItemFields == nil || snap.CreatorFields == nil {
		return schemaSnapshot{}, false, preconditionErr(fmt.Errorf("schema baseline %q is missing a global list", path))
	}
	if snap.TypeFields != nil || snap.TypeCreators != nil {
		for _, itemType := range snap.ItemTypes {
			if snap.TypeFields[itemType] == nil || snap.TypeCreators[itemType] == nil {
				return schemaSnapshot{}, false, preconditionErr(fmt.Errorf("schema baseline %q is missing a per-type list for %s", path, itemType))
			}
		}
	}
	return snap, true, nil
}

func saveSchemaBaseline(path string, snap schemaSnapshot) error {
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	// The baseline is a named output in the collision namespace (ADR-0005):
	// publish atomically so a crash or concurrent reader never observes a
	// truncated file. Callers hold the canonical output lock across the
	// load-to-publish transaction; the rename alone does not serialize them.
	// #nosec G306 -- schema baselines are deterministic non-secret fixtures intended for review.
	if err := cliutil.AtomicWriteFile(path, data, 0o644, 0o755); err != nil {
		return fmt.Errorf("writing schema baseline: %w", err)
	}
	return nil
}

// renderSchemaDrift prints the result for both human and --json output. The
// delivered content is a pure function of the snapshots (no timestamps), so the
// same schema state yields the same output on repeated runs. captured says the
// run found no baseline and took live as the first one; under --dry-run that
// baseline was not written, so it is not reported as captured. baseVersion is
// the schema version the baseline records; when it differs from live's and the
// run was not deep, the output says which part was compared.
func renderSchemaDrift(cmd *cobra.Command, flags *rootFlags, captured, updated bool, deltas []schemaDelta, path string, live schemaSnapshot, baseVersion string, deep bool) error {
	versionChanged := !captured && baseVersion != live.SchemaVersion
	const globalOnly = "Compared only the global item-type, field and creator-field lists; run 'zotio schema drift --deep' to compare per-type fields and creator types. A baseline captured without --deep holds none, so --deep then lists them all as added; record them with --deep --update."
	if flags.asJSON {
		if versionChanged && !deep {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: Zotero-Schema-Version differs from the baseline. %s\n", globalOnly)
		}
		payload := map[string]any{
			"baseline_captured":     captured && !flags.dryRun,
			"baseline_updated":      updated,
			"drift":                 len(deltas) > 0,
			"deltas":                deltas,
			"baseline_path":         path,
			"zotero_schema_version": live.SchemaVersion,
			"item_types":            len(live.ItemTypes),
			"item_fields":           len(live.ItemFields),
			"creator_fields":        len(live.CreatorFields),
			// null on a first capture: there was no baseline to compare.
			"baseline_schema_version": nil,
			"compared":                nil,
		}
		if !captured {
			payload["baseline_schema_version"] = baseVersion
			payload["compared"] = schemaDriftCompared(deep)
		}
		if flags.dryRun {
			payload["dry_run"] = true
		}
		if (captured || updated) && !flags.dryRun {
			return printChangeResult(cmd.OutOrStdout(), payload, flags)
		}
		return printJSONFiltered(cmd.OutOrStdout(), payload, flags)
	}

	w := bufio.NewWriter(cmd.OutOrStdout())
	if captured {
		if flags.dryRun {
			fmt.Fprintf(w, "No schema baseline at %s; dry run captured nothing\n", path)
		} else {
			fmt.Fprintf(w, "Schema baseline captured: %s\n", path)
		}
		fmt.Fprintf(w, "  %d item types, %d item fields, %d creator fields", len(live.ItemTypes), len(live.ItemFields), len(live.CreatorFields))
		if live.SchemaVersion != "" {
			fmt.Fprintf(w, " (Zotero-Schema-Version %s)", live.SchemaVersion)
		}
		fmt.Fprintln(w)
		if !flags.dryRun {
			fmt.Fprintln(w, "Re-run after upgrading Zotero to see what changed.")
		}
		return w.Flush()
	}
	if versionChanged {
		fmt.Fprintf(w, "Zotero-Schema-Version is %s; the baseline records %s.\n", cmp.Or(live.SchemaVersion, "not reported"), cmp.Or(baseVersion, "none"))
		if !deep {
			fmt.Fprintln(w, globalOnly)
		}
	}
	if len(deltas) == 0 {
		if versionChanged {
			fmt.Fprintln(w, "No differences in the compared lists.")
		} else if live.SchemaVersion != "" {
			fmt.Fprintf(w, "No schema drift: Zotero-Schema-Version %s unchanged since baseline.\n", live.SchemaVersion)
		} else {
			fmt.Fprintln(w, "No schema drift: the live Zotero schema matches the saved baseline.")
		}
		return renderBaselineUpdated(w, updated, path, live)
	}
	fmt.Fprintf(w, "Schema drift detected in %d section(s):\n", len(deltas))
	for _, d := range deltas {
		for _, a := range d.Added {
			fmt.Fprintf(w, "  + %s: %s\n", d.Section, a)
		}
		for _, r := range d.Removed {
			fmt.Fprintf(w, "  - %s: %s\n", d.Section, r)
		}
	}
	return renderBaselineUpdated(w, updated, path, live)
}

// renderBaselineUpdated confirms an --update run replaced the baseline.
func renderBaselineUpdated(w *bufio.Writer, updated bool, path string, live schemaSnapshot) error {
	if updated {
		if live.SchemaVersion != "" {
			fmt.Fprintf(w, "Baseline updated: %s (Zotero-Schema-Version %s)\n", path, live.SchemaVersion)
		} else {
			fmt.Fprintf(w, "Baseline updated: %s\n", path)
		}
	}
	return w.Flush()
}
