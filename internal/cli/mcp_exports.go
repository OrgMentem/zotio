// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// exported accessors so the MCP layer can expose CLI
// introspection (agent-context) as an MCP resource without duplicating the
// builder or editing the generated agent_context.go.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"zotio/internal/store"
)

// AgentContextJSON builds the structured agent-context description from a fresh
// command tree and returns it as indented JSON — the same payload the
// `agent-context` command emits, for use as an MCP resource.
func AgentContextJSON() ([]byte, error) {
	ctx := buildAgentContext(RootCmd())
	return json.MarshalIndent(ctx, "", "  ")
}

// CapabilitiesJSON builds the typed capability + preconditions registry from a
// fresh command tree and returns it as indented JSON — the payload the
// `capabilities` command emits, for use as the zotero://capabilities MCP resource.
func CapabilitiesJSON() ([]byte, error) {
	return json.MarshalIndent(buildCapabilityRegistry(RootCmd()), "", "  ")
}

// FeatureIndexJSON returns the curated capability ("which") index as indented
// JSON — the highlighted feature list the docs generator renders as the
// highlights reference page, kept in one place with the other introspection exports.
func FeatureIndexJSON() ([]byte, error) {
	return json.MarshalIndent(whichIndex, "", "  ")
}

// CommandOverrideCapability returns the safety-critical registry metadata for a
// command path (root name stripped): the declared operation kind, required
// preconditions, and destructiveness. ok is false when no override is declared
// for that path. Consumed by the MCP command-orchestration facade so
// command_search / command_run detail is capability- and safety-aware without
// re-deriving the registry or importing unexported state.
func CommandOverrideCapability(path string) (operation string, requires []string, destructive bool, ok bool) {
	entry, found := capabilityOverrides[path]
	if !found {
		return "", nil, false, false
	}
	return entry.Operation, entry.Requires, entry.Destructive, true
}

// mcpSurface records that this process serves the MCP surface. It is a
// process-level marker rather than an argument check at the facade because
// the facade is not the only in-process executor: `workflow run` executes each
// step through its own root command (workflow_run.go
// executeWorkflowRunStepWithRoot), so a step reading `--group all` would slip
// past any argv inspection done where command_run dispatches. A marker cannot
// be routed around.
var mcpSurface atomic.Bool

// MarkMCPSurfaceActive is called by ServeMCPLibrary at server startup. It refuses
// --group all fan-out for the rest of the process. An MCP service is scoped
// to one library; commands must not fan out beyond that boundary.
func MarkMCPSurfaceActive() {
	mcpSurface.Store(true)
}

// mcpSurfaceActive reports whether this process serves the MCP surface.
func mcpSurfaceActive() bool {
	return mcpSurface.Load()
}

// MCPLibrary binds native requests to the service library, independently of
// any CLI invocation that temporarily changes the active command scope.
type MCPLibrary struct {
	groupID string
	dbPath  string
	// fromBase says that the base URL alone names the group.
	fromBase bool
}

// ResolveMCPLibrary uses the CLI's precedence: ZOTERO_GROUP overrides the
// group supplied by ZOTERO_PROFILE, which overrides the one the base URL names.
func ResolveMCPLibrary() (MCPLibrary, error) {
	group := strings.TrimSpace(os.Getenv("ZOTERO_GROUP"))
	source := "ZOTERO_GROUP"
	if name := strings.TrimSpace(os.Getenv("ZOTERO_PROFILE")); name != "" {
		profile, err := GetProfile(name)
		if err != nil {
			return MCPLibrary{}, err
		}
		if profile == nil {
			return MCPLibrary{}, profileNotFound(nil, nil, name, ListProfileNames())
		}
		if group == "" {
			group = profile.Values["group"]
			source = fmt.Sprintf("group in ZOTERO_PROFILE %q", name)
		}
	}
	if group == groupFanoutAll {
		return MCPLibrary{}, fmt.Errorf("invalid %s value %q: %s fans reads out across libraries in the CLI only; the MCP server needs one library: set a numeric group ID or unset it", source, group, groupFanoutAll)
	}
	if group != "" && !isAllDigits(group) {
		return MCPLibrary{}, fmt.Errorf("invalid %s value %q: expected a numeric Zotero group ID", source, group)
	}
	path, err := defaultDBPathFor(group, "zotio")
	if err != nil {
		return MCPLibrary{}, err
	}
	if group != "" {
		return MCPLibrary{groupID: group, dbPath: path}, nil
	}
	if group, err = (&rootFlags{}).configuredBaseURLGroup(); err != nil {
		return MCPLibrary{}, err
	}
	if group != "" {
		if path, err = defaultDBPathFor(group, "zotio"); err != nil {
			return MCPLibrary{}, err
		}
	}
	return MCPLibrary{groupID: group, dbPath: path, fromBase: group != ""}, nil
}

// ServeMCPLibrary records l as the library this process serves over MCP, so a
// mirrored command cannot answer for another one after a configuration change.
func ServeMCPLibrary(l MCPLibrary) {
	mcpServiceLibrary.Store(&l)
	MarkMCPSurfaceActive()
}

// LegacyMirrorNotice is legacyGroupMirrorNotice for a group that the base URL
// chose; "" otherwise.
func (l MCPLibrary) LegacyMirrorNotice() string {
	if !l.fromBase {
		return ""
	}
	return legacyGroupMirrorNotice(l.groupID)
}

func (l MCPLibrary) GroupID() string { return l.groupID }
func (l MCPLibrary) DBPath() string  { return l.dbPath }

func (l MCPLibrary) openStoreForRead(ctx context.Context) (*store.Store, error) {
	return openStorePathForRead(ctx, l.dbPath)
}

func (l MCPLibrary) scopeFlags(ctx context.Context) *rootFlags {
	return &rootFlags{ctx: ctx, timeout: defaultRequestTimeout, group: l.groupID}
}
