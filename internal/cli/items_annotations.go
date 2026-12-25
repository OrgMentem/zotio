// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func newItemsAnnotationsCmd(flags *rootFlags) *cobra.Command {
	var flagColor string
	var flagType string

	cmd := &cobra.Command{
		Use:         "annotations <itemKey>",
		Short:       "List annotation children for an item",
		Annotations: map[string]string{"zotio:endpoint": "items.annotations", "zotio:method": "GET", "zotio:path": "/items/{itemKey}/children", "mcp:read-only": "true"},
		Args:        cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateAnnotationColor(flagColor); err != nil {
				return err
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}

			// A paper's annotations are children of its attachments, so walk
			// them as export and timeline do.
			reader := newAnnotationReader(cmd, flags, flags, c)
			data, err := reader.get(cmd.Context(), "items", "/items/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			item, err := decodeZoteroItem(data)
			if err != nil {
				return err
			}
			annotations, err := reader.childAnnotations(cmd.Context(), args[0], item)
			if err != nil {
				return classifyAPIError(err, flags)
			}
			data, err = json.Marshal(annotations)
			if err != nil {
				return err
			}
			prov := reader.provenance()
			prov.ResourceType = "items"
			if flagColor != "" || flagType != "" {
				data, err = filterAnnotationItems(data, flagColor, flagType)
				if err != nil {
					return err
				}
			}
			printProvenance(cmd, countResultItems(data), prov)
			if wantsJSONEnvelope(cmd.OutOrStdout(), flags) {
				if flags.quiet {
					return nil
				}
				filtered, ferr := applyFieldFlags(data, flags)
				if ferr != nil {
					return ferr
				}
				wrapped, wrapErr := wrapWithProvenance(filtered, prov)
				if wrapErr != nil {
					return wrapErr
				}
				return printOutput(cmd.OutOrStdout(), wrapped, true)
			}
			if wantsHumanTable(cmd.OutOrStdout(), flags) {
				var items []map[string]any
				if json.Unmarshal(data, &items) == nil && len(items) > 0 {
					if err := printAutoTable(cmd.OutOrStdout(), items); err != nil {
						return err
					}
					printListNarrowHint(cmd, len(items))
					return nil
				}
			}
			return printOutputWithFlags(cmd.OutOrStdout(), data, flags)
		},
	}
	cmd.Flags().StringVar(&flagColor, "color", "", "Filter by annotation color (yellow, red, green, blue, purple, magenta, orange, gray)")
	cmd.Flags().StringVar(&flagType, "annotation-type", "", "Filter by annotation type (highlight, note, image)")

	return cmd
}

func filterAnnotationItems(data json.RawMessage, color, annotationType string) (json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("parsing annotations response: %w", err)
	}
	color = strings.TrimSpace(color)
	annotationType = strings.TrimSpace(annotationType)
	filtered := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		if color != "" && !annotationColorMatches(jsonStringField(item, "annotationColor"), color) {
			continue
		}
		if annotationType != "" && !strings.EqualFold(jsonStringField(item, "annotationType"), annotationType) {
			continue
		}
		filtered = append(filtered, item)
	}
	out, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	return out, nil
}
