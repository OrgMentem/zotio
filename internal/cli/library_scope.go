// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Library scope from the configured base URL. A base URL that ends in
// /groups/<id> sends every read and write to that group, so it selects the
// group's own mirror and journal exactly as --group <id> does.

package cli

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"
)

// baseURLGroup is the group a library base URL names, spelled as the URL
// spells it, or "" for any other base. A group segment that is no group ID is
// an error: the requests would go to a library other than the personal one,
// so the personal mirror and journal must not serve them.
func baseURLGroup(baseURL string) (string, error) {
	kind, id, ok := baseURLLibraryPrefix(baseURL)
	if !ok || kind != "groups" {
		return "", nil
	}
	if !isAllDigits(id) || canonicalGroupID(id) == "" {
		return "", configErr(fmt.Errorf("the configured base URL ends in /groups/%s, which is not a numeric Zotero group ID, so zotio cannot select its local data; correct base_url or ZOTERO_BASE_URL", id))
	}
	return id, nil
}

// configuredBaseURLGroup is baseURLGroup for the configuration f loads.
func (f *rootFlags) configuredBaseURLGroup() (string, error) {
	cfg, err := f.loadConfig()
	if err != nil {
		return "", err
	}
	return baseURLGroup(cfg.BaseURL)
}

// adoptBaseURLGroup selects the group the base URL names when no --group,
// ZOTERO_GROUP or profile does. A configuration that names no usable library
// refuses the command, except one that repairs or reports on it.
func (f *rootFlags) adoptBaseURLGroup(cmd *cobra.Command) error {
	path := commandRegistryPath(cmd)
	group, err := f.configuredBaseURLGroup()
	if err != nil {
		if commandNeedsNoLibrary(path) {
			f.libraryScopeErr = err
			return nil
		}
		return err
	}
	if !commandNeedsNoLibrary(path) {
		if err := f.checkMCPServiceLibrary(group); err != nil {
			return err
		}
	}
	if group == "" {
		return nil
	}
	f.group, f.groupFromBase = group, true
	// The MCP mirror captures stderr with the result, and the server prints the
	// notice when it starts. A workflow step repeats its run's notice.
	if f.quiet || mcpSurfaceActive() || commandNeedsNoLibrary(path) || inWorkflowStep(cmd.Context()) {
		return nil
	}
	if op, _, _ := CommandCapability(path, cmd.Annotations["mcp:read-only"]); op == "sync" {
		return nil // It fills the mirror.
	}
	if notice := legacyGroupMirrorNotice(group); notice != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", notice)
	}
	return nil
}

// baseURLNamesGroup reports whether the configured base URL names group.
func (f *rootFlags) baseURLNamesGroup(group string) bool {
	named, err := f.configuredBaseURLGroup()
	return err == nil && named != "" && canonicalGroupID(named) == canonicalGroupID(group)
}

// commandNeedsNoLibrary lists the commands that describe zotio, or that check
// or repair its configuration. They must run while the base URL is unusable.
func commandNeedsNoLibrary(path string) bool {
	name, _, _ := strings.Cut(path, " ")
	switch name {
	case "", "help", "version", "completion", "__complete", "__completeNoDesc",
		"which", "agent-context", "capabilities", "feedback",
		"doctor", "init", "auth", "profile", "demo":
		return true
	}
	return false
}

// legacyGroupMirrorNotice advises the first sync of a group that the base URL
// names. Earlier versions kept such a group in the personal mirror, so it can
// seem to have lost its rows. It returns "" when the group has its own mirror,
// or when there is no personal mirror that an earlier version can have used.
func legacyGroupMirrorNotice(group string) string {
	mirror, err := defaultDBPathFor(group, "zotio")
	if err != nil {
		return ""
	}
	legacy, err := defaultDBPathFor("", "zotio")
	if err != nil || legacy == mirror {
		return ""
	}
	if _, err := os.Stat(mirror); !os.IsNotExist(err) {
		return ""
	}
	if _, err := os.Stat(legacy); err != nil {
		return ""
	}
	return fmt.Sprintf("the base URL names group %s, which has no local mirror of its own yet; earlier versions kept such a group in the personal mirror %s, which is unchanged but not read for the group. Run '%s'",
		group, legacy, renderFollowUpCommand(group, nil, commandText("sync")))
}

// mcpServiceLibrary is the library the MCP server's native tools read.
var mcpServiceLibrary atomic.Pointer[MCPLibrary]

// checkMCPServiceLibrary refuses a mirrored command when the base URL that
// chose the library of the running MCP server now names another one. The
// native tools keep the library of the server's start, so the command would
// answer for a different one.
func (f *rootFlags) checkMCPServiceLibrary(group string) error {
	service := mcpServiceLibrary.Load()
	if service == nil || f.configPath != "" || (group == "" && !service.fromBase) || group == service.groupID {
		return nil
	}
	return configErr(fmt.Errorf("the configured base URL now names %s, but this MCP server started for %s; restart the MCP server", describeWorkflowRunScope(group), describeWorkflowRunScope(service.groupID)))
}
