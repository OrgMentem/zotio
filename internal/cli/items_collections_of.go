// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"

	"github.com/spf13/cobra"
)

type itemCollectionRow struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

func newItemsCollectionsOfCmd(flags *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:         "collections-of <itemKey>",
		Short:       "Show collections containing an item",
		Annotations: map[string]string{"mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			itemPath := replacePathParam("/items/{itemKey}", "itemKey", args[0])
			itemData, prov, err := resolveItemRead(cmd.Context(), c, flags, itemPath, nil)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			collectionKeys, err := itemCollections(itemData)
			if err != nil {
				return err
			}

			ctx, read := itemReadContinuation(cmd.Context(), flags, prov.Source)
			rows := make([]itemCollectionRow, 0, len(collectionKeys))
			for _, key := range collectionKeys {
				collectionPath := replacePathParam("/collections/{collectionKey}", "collectionKey", key)
				collectionData, collectionProv, err := resolveRead(ctx, c, read, "collections", false, collectionPath, nil, nil)
				if err != nil {
					return classifyAPIError(err, flags)
				}
				if collectionProv.Source != prov.Source {
					return errSourceChanged()
				}
				rows = append(rows, itemCollectionRow{Key: key, Name: jsonStringField(collectionData, "name")})
			}

			data, err := json.Marshal(rows)
			if err != nil {
				return err
			}
			printProvenance(cmd, len(rows), prov)
			if wantsJSONEnvelope(cmd.OutOrStdout(), flags) {
				if flags.quiet {
					return nil
				}
				filtered, ferr := applyFieldFlags(json.RawMessage(data), flags)
				if ferr != nil {
					return ferr
				}
				wrapped, wrapErr := wrapWithProvenance(filtered, prov)
				if wrapErr != nil {
					return wrapErr
				}
				return printOutput(cmd.OutOrStdout(), wrapped, true)
			}
			if !wantsHumanTable(cmd.OutOrStdout(), flags) {
				return printOutputWithFlags(cmd.OutOrStdout(), json.RawMessage(data), flags)
			}
			return printItemCollectionsTable(cmd, rows)
		},
	}

	return cmd
}

func printItemCollectionsTable(cmd *cobra.Command, rows []itemCollectionRow) error {
	tableRows := make([][]string, 0, len(rows))
	for _, row := range rows {
		tableRows = append(tableRows, []string{row.Key, sanitizeForTerminal(row.Name)})
	}
	return renderColumns(cmd.OutOrStdout(), []string{"key", "name"}, tableRows)
}
