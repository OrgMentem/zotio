// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Demo mode isolation: with ZOTIO_DEMO set, no command reads or changes the
// user's real library.

package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// demoRefusal is the precondition error (exit 9) for what demo mode cannot do.
func demoRefusal(what string) error {
	return preconditionErr(fmt.Errorf("demo mode (ZOTIO_DEMO) stays inside the sample library, so %s; unset ZOTIO_DEMO to use your own library", what))
}

// demoLiveRefusal is demoRefusal for a read that only a live API can answer,
// and nil outside demo mode.
func demoLiveRefusal(what string) error {
	if !demoActive() {
		return nil
	}
	return demoRefusal(what + " cannot read Zotero")
}

// demoLiveRefreshCommands have a --refresh flag that means --data-source live.
var demoLiveRefreshCommands = map[string]bool{
	"annotations export":   true,
	"annotations search":   true,
	"annotations timeline": true,
	"items fulltext":       true,
}

// applyDemoMode makes demo mode mean the local data source: "auto" becomes
// "local", and an explicit live read, the sync family and an applied library
// write are refused before they start. A preview may run; the client that
// newClient returns in demo mode refuses every request it would send.
func applyDemoMode(cmd *cobra.Command, flags *rootFlags) error {
	if !demoActive() {
		return nil
	}
	path := commandRegistryPath(cmd)
	// An explicit --db takes precedence over defaultDBPath, including the
	// sandbox default. Do not let a saved invocation read another mirror.
	if db := cmd.Flags().Lookup("db"); db != nil && db.Value.String() != "" {
		sandbox, err := demoDBPath("zotio")
		if err != nil {
			return err
		}
		if !sameOutputFile(db.Value.String(), sandbox) {
			return demoRefusal("--db must name the sample library")
		}
	}
	op, _, _ := CommandCapability(path, cmd.Annotations["mcp:read-only"])
	if op == "introspect" || path == "demo" {
		// These report on zotio or seed the sample library. A profile that
		// stores "live" must not stop them.
		flags.dataSource = "local"
		return nil
	}
	switch {
	case op == "sync", path == "tail":
		return demoRefusal(path + " cannot read Zotero")
	case op == "write" && flags.zoteroApply() && writesLibrary(path):
		return demoRefusal(path + " cannot write to Zotero")
	case flags.dataSource == "live":
		return demoRefusal("--data-source live is not available")
	case demoLiveRefreshCommands[path] && cmd.Flags().Changed("refresh"):
		if refresh, err := cmd.Flags().GetBool("refresh"); err == nil && refresh {
			return demoRefusal("--refresh is not available")
		}
	}
	flags.dataSource = "local"
	return nil
}

// writesLibrary reports whether a write command changes the Zotero library
// rather than local state or vault files. `workflow run` declares no target:
// each of its steps is a command that passes the same checks.
func writesLibrary(path string) bool {
	switch capabilityOverrides[path].WriteTarget {
	case localStateWriteTarget, localFileWriteTarget, "local_vault":
		return false
	}
	return path != "workflow run"
}
