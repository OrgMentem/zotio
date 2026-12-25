// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import "github.com/spf13/cobra"

// printTextPayload prints a text payload (HTML, BibTeX, RIS, Markdown). Under
// --json/--agent it is wrapped as {"format", "content"}; otherwise the raw
// text is printed. --quiet prints nothing.
func printTextPayload(cmd *cobra.Command, flags *rootFlags, format, text string) error {
	if flags.asJSON {
		return printJSONFiltered(cmd.OutOrStdout(), map[string]any{"format": format, "content": text}, flags)
	}
	return printRawTextOutput(cmd, flags, text)
}

func newItemsCiteCmd(flags *rootFlags) *cobra.Command {
	var flagStyle string

	cmd := &cobra.Command{
		Use:   "cite <itemKey>",
		Short: "Get a formatted citation for an item",
		Long: `Retrieve a formatted bibliographic citation for an item. The Zotero local
API renders the default citation and the bibtex, ris, and csljson formats.
Any other --style value is a CSL style ID (for example "nature" or
"harvard-cite-them-right"); it is rendered through the Zotero Web API and
needs a configured Web API key.`,
		Example: `  zotio items cite ABCD2345
  zotio items cite ABCD2345 --style apa
  zotio items cite ABCD2345 --style bibtex --json`,
		Annotations: map[string]string{"zotio:endpoint": "items.get", "zotio:method": "GET", "zotio:path": "/items/{itemKey}", "mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Zotero renders citations; the mirror cannot.
			if err := requireLiveOnlySource(flags, cmd.CommandPath(), "the live API"); err != nil {
				return err
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			itemKey := args[0]
			path := replacePathParam("/items/{itemKey}", "itemKey", itemKey)
			params := map[string]string{}

			switch flagStyle {
			case "bibtex":
				params["format"] = "bibtex"
			case "ris":
				params["format"] = "ris"
			case "csljson", "csl-json":
				params["format"] = "csljson"
			case "":
				params["format"] = "bib"
			default:
				wc, err := webAPIReadClient(cmd, flags, "items cite --style")
				if err != nil {
					return err
				}
				params["format"] = "bib"
				params["style"] = flagStyle
				data, err := wc.Get(path, params)
				if err != nil {
					return classifyAPIError(err, flags)
				}
				return printTextPayload(cmd, flags, "bib", string(data))
			}

			data, err := c.Get(path, params)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			if params["format"] == "csljson" {
				if flags.asJSON {
					return printTextPayload(cmd, flags, "csljson", string(data))
				}
				if flags.quiet {
					return nil
				}
				// Already a machine-readable artifact: no table on a terminal.
				return printOutput(cmd.OutOrStdout(), data, true)
			}
			return printTextPayload(cmd, flags, params["format"], string(data))
		},
	}
	cmd.Flags().StringVar(&flagStyle, "style", "", "Citation style (apa, mla, chicago, bibtex, ris, csljson) — default uses Zotero's current default style")

	return cmd
}
