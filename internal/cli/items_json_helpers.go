// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Share JSON field extraction for hand-written item workflow commands.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"zotio/internal/client"
)

// Validate the keyed response inside the live fetch, before auto mode can
// cache a list as the answer to a single-item request.
func resolveItemRead(ctx context.Context, c *client.Client, flags *rootFlags, path string, params map[string]string) (json.RawMessage, DataProvenance, error) {
	if format := params["format"]; format != "" && format != "json" {
		return resolveRead(ctx, c, flags, "items", false, path, params, nil)
	}
	data, prov, err := resolveReadViaClient(ctx, c, flags, "items", false, path, params, func() (json.RawMessage, error) {
		raw, err := c.GetContext(ctx, path, params)
		if err != nil {
			return nil, err
		}
		if err := validateJSONReadBody(raw, params); err != nil {
			return nil, err
		}
		return singleItemPayload(raw)
	})
	if err == nil && prov.Source == "local" {
		data, err = singleItemPayload(data)
	}
	return data, prov, err
}

// A keyed item read must prove there is one item. Some readers wrap that
// object in a one-element array. In particular, null is not an untagged
// item or proof that the desktop may safely list this parent's children.
func singleItemPayload(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) != 0 && raw[0] == '[' {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil || len(items) != 1 {
			return nil, apiErr(fmt.Errorf("expected one item in the response"))
		}
		raw = items[0]
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, apiErr(fmt.Errorf("expected an item object in the response"))
	}
	return raw, nil
}

// Keep a timeout fallback on the mirror even when the first live read
// consumed the deadline. Never detach a caller's explicit cancellation.
func itemReadContinuation(ctx context.Context, flags *rootFlags, source string) (context.Context, *rootFlags) {
	if source == "local" && flags.dataSource == "auto" && ctx.Err() == context.DeadlineExceeded {
		ctx = context.WithoutCancel(ctx)
	}
	return ctx, pinDataSource(flags, source)
}

func jsonStringField(raw json.RawMessage, field string) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	return jsonStringFieldFromMap(obj, field)
}

func jsonStringFieldFromMap(obj map[string]any, field string) string {
	if value, ok := stringValue(obj[field]); ok {
		return value
	}
	dataObj, ok := obj["data"].(map[string]any)
	if !ok {
		return ""
	}
	if value, ok := stringValue(dataObj[field]); ok {
		return value
	}
	return ""
}

func stringValue(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case fmt.Stringer:
		return v.String(), true
	default:
		return "", false
	}
}
