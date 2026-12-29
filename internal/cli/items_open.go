// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"net/url"

	"zotio/internal/cliutil"

	"github.com/spf13/cobra"
)

// zoteroDeepLink builds a cross-platform Zotero desktop deep link for an item,
// collection, or PDF attachment in the active library — personal by default, or a
// group library when the global --group <id> (or ZOTERO_GROUP) is set. It returns
// the URI, the normalized target type, and a human-readable library scope.
//
// The deep-link layer handles item/collection/attachment targets across personal
// and group libraries. The library segment is the shared zoteroLibrarySegmentFor()
// convention used by vault backlinks. The key is percent-encoded as one path
// segment so a key containing "/" cannot re-target a different desktop object.
func zoteroDeepLink(targetType, key string) (uri, normType, libScope string, err error) {
	gid := activeGroupIDLocked()
	libScope = "personal"
	if gid != "" {
		libScope = "group:" + gid
	}
	seg := zoteroLibrarySegmentFor(gid) // "library" or "groups/<id>"
	keySeg := url.PathEscape(key)
	switch targetType {
	case "item", "":
		uri, normType = "zotero://select/"+seg+"/items/"+keySeg, "item"
	case "collection":
		uri, normType = "zotero://select/"+seg+"/collections/"+keySeg, "collection"
	case "attachment", "pdf":
		uri, normType = "zotero://open-pdf/"+seg+"/items/"+keySeg, "attachment"
	default:
		return "", "", "", usageErr(fmt.Errorf("invalid --target %q: must be item, collection, or attachment", targetType))
	}
	return uri, normType, libScope, nil
}

func newItemsOpenCmd(flags *rootFlags) *cobra.Command {
	var flagLaunch bool
	var flagType string

	cmd := &cobra.Command{
		Use:   "open <key>",
		Short: "Print or launch a Zotero desktop deep link (item, collection, or PDF)",
		Long: `Build a zotero:// desktop deep link for an item (default), a collection
(--target collection), or a PDF attachment (--target attachment), then print it or
launch it (--launch) via the OS handler (open on macOS, xdg-open on Linux,
rundll32 on Windows). --launch --dry-run prints the link and launches nothing.

The link targets the personal library by default, or a group library when the
global --group <id> flag (or ZOTERO_GROUP) is set. With --agent/--json the
command emits {uri, target_type, library_scope, launched}.`,
		// One key per run. Cobra's default for a command with no subcommands is
		// ArbitraryArgs, so `items open K1 K2` used to open K1 and drop K2 on
		// the floor: the deep link is built from args[0] alone, and nothing
		// reported the ignored keys. A missing key is a usage error, not a help
		// request that exits 0.
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			uri, targetType, libScope, err := zoteroDeepLink(flagType, args[0])
			if err != nil {
				return err
			}
			keyKind := "item"
			if targetType == "collection" {
				keyKind = "collection"
			}
			if err := validateKeyArg(keyKind, args[0]); err != nil {
				return err
			}
			emit := func(launched bool) error {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"uri":           uri,
					"target_type":   targetType,
					"library_scope": libScope,
					"launched":      launched,
				}, flags)
			}
			if !flagLaunch {
				if flags.asJSON {
					return emit(false)
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), uri)
				return err
			}
			if flags.dryRun || cliutil.IsVerifyEnv() {
				if flags.asJSON {
					return emit(false)
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "would open: %s\n", uri)
				return err
			}
			if !flags.asJSON {
				fmt.Fprintf(cmd.ErrOrStderr(), "Opening %s in Zotero...\n", uri)
			}
			if err := launchURI(cmd.Context(), uri); err != nil {
				return fmt.Errorf("opening Zotero %s: %w", targetType, err)
			}
			if flags.asJSON {
				return emit(true)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&flagLaunch, "launch", false, "Launch the deep link via the OS handler (open/xdg-open/rundll32)")
	cmd.Flags().StringVar(&flagType, "target", "item", "Target type: item, collection, or attachment (PDF)")

	return cmd
}
