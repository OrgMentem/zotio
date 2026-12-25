// Copyright 2026 OrgMentem and contributors. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/cliutil"
	"zotio/internal/config"
)

// warnIgnoredConfigKey says on stderr that the key in an explicit --config file
// is not the one in use. A workflow step stays silent: its stderr becomes part
// of the step's error text. A config that does not load is left to the command.
func warnIgnoredConfigKey(cmd *cobra.Command, flags *rootFlags) {
	if flags.quiet || !cmd.Flags().Changed("config") || strings.TrimSpace(flags.configPath) == "" || inWorkflowStep(cmd.Context()) {
		return
	}
	cfg, err := config.Load(flags.configPath)
	if err != nil || !cfg.InlineKeyIgnored() {
		return
	}
	credentials, err := cliutil.CredentialsFilePath()
	if err != nil {
		return
	}
	hint := ""
	if strings.TrimSpace(os.Getenv("ZOTERO_API_KEY")) == "" {
		hint = "; to use that key, set ZOTERO_API_KEY"
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "warning: the api_key in %s is ignored because %s takes precedence, and the next config save removes it from that file%s\n",
		sanitizeForTerminal(cfg.Path), sanitizeForTerminal(credentials), hint)
}
