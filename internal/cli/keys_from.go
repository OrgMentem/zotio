// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

type resolveKeysError string

func (e resolveKeysError) Error() string { return string(e) }

// resolveKeys collects item keys from positional args, or from --keys-from (a
// file or '-' for stdin; lines or JSON). Every key must have Zotero's key
// shape; the first bad one is a usage error (exit 2). The error names a bad
// positional key, but only the line or entry of a bad input key: the input can
// be a mistyped path to a file that holds a secret.
func resolveKeys(ctx context.Context, args []string, keysFrom string, stdin io.Reader) ([]string, error) {
	if len(args) > 0 && keysFrom != "" {
		return nil, usageErr(resolveKeysError("--keys-from cannot be combined with positional keys"))
	}

	var keys []string
	var badKey error
	where := ""
	seen := make(map[string]struct{})
	addKey := func(key string) {
		if badKey != nil {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		if err := validateKeyArg("item", key); err != nil {
			badKey = err
			if where != "" {
				badKey = usageErr(resolveKeysError(where + " is not a Zotero item key: keys are exactly 8 characters from 2-9 and A-Z (no 0, 1 or O)"))
			}
			return
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}

	if keysFrom == "" {
		for _, arg := range args {
			addKey(arg)
		}
		if badKey != nil {
			return nil, badKey
		}
		if len(keys) == 0 {
			return nil, usageErr(resolveKeysError("no item keys provided"))
		}
		return keys, nil
	}

	data, err := readKeysInput(ctx, keysFrom, stdin)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, err
		}
		return nil, usageErr(err)
	}

	if keysInputIsJSON(data) {
		if err := addJSONKeys(data, addKey, func(n int) { where = fmt.Sprintf("--keys-from entry %d", n) }); err != nil {
			return nil, usageErr(err)
		}
	} else if err := addLineKeys(data, addKey, func(n int) { where = fmt.Sprintf("--keys-from line %d", n) }); err != nil {
		return nil, usageErr(err)
	}
	if badKey != nil {
		return nil, badKey
	}

	if len(keys) == 0 {
		return nil, usageErr(resolveKeysError("no item keys provided"))
	}
	return keys, nil
}

func readKeysInput(ctx context.Context, keysFrom string, stdin io.Reader) ([]byte, error) {
	var data []byte
	var err error
	switch {
	case keysFrom != "-":
		data, err = os.ReadFile(keysFrom)
	case stdin != nil:
		data, err = readAllContext(ctx, stdin)
	}
	// Windows PowerShell writes a UTF-8 byte order mark before the first key.
	return bytes.TrimPrefix(data, []byte("\ufeff")), err
}

func keysInputIsJSON(data []byte) bool {
	trimmed := strings.TrimLeft(string(data), " \t\r\n")
	return strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")
}

func addLineKeys(data []byte, addKey func(string), atLine func(int)) error {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	line := 0
	for scanner.Scan() {
		line++
		if key := strings.TrimSpace(scanner.Text()); key != "" {
			atLine(line)
			addKey(key)
		}
	}
	return scanner.Err()
}

// malformedKeysJSON words a decoding error without its text, which can quote the
// input.
func malformedKeysJSON(err error) error {
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return resolveKeysError(fmt.Sprintf("malformed keys JSON: syntax error at byte %d", syntax.Offset))
	}
	return resolveKeysError("malformed keys JSON: a value has the wrong type")
}

func addJSONKeys(data []byte, addKey func(string), atEntry func(int)) error {
	trimmed := strings.TrimLeft(string(data), " \t\r\n")
	if strings.HasPrefix(trimmed, "{") {
		return addJSONObjectKeys(data, addKey, atEntry)
	}

	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return malformedKeysJSON(err)
	}
	for i, entry := range entries {
		atEntry(i + 1)
		if err := addJSONKeyEntry(entry, addKey, false); err != nil {
			return err
		}
	}
	return nil
}

func addJSONObjectKeys(data []byte, addKey func(string), atEntry func(int)) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return malformedKeysJSON(err)
	}
	if raw, ok := obj["findings"]; ok {
		return addJSONArrayKeys(raw, addKey, atEntry, true)
	}
	if raw, ok := obj["items"]; ok {
		return addJSONArrayKeys(raw, addKey, atEntry, false)
	}
	return resolveKeysError("malformed keys JSON: object must contain a findings or items array")
}

func addJSONArrayKeys(data []byte, addKey func(string), atEntry func(int), allowMissing bool) error {
	if strings.TrimSpace(string(data)) == "null" {
		return nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return malformedKeysJSON(err)
	}
	for i, entry := range entries {
		atEntry(i + 1)
		if err := addJSONKeyEntry(entry, addKey, allowMissing); err != nil {
			return err
		}
	}
	return nil
}

func addJSONKeyEntry(entry json.RawMessage, addKey func(string), allowMissing bool) error {
	trimmed := strings.TrimLeft(string(entry), " \t\r\n")
	if strings.HasPrefix(trimmed, "\"") {
		var key string
		if err := json.Unmarshal(entry, &key); err != nil {
			return malformedKeysJSON(err)
		}
		addKey(strings.TrimSpace(key))
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			ItemKey *string `json:"item_key"`
			Key     *string `json:"key"`
		}
		if err := json.Unmarshal(entry, &obj); err != nil {
			return malformedKeysJSON(err)
		}
		if obj.ItemKey != nil && strings.TrimSpace(*obj.ItemKey) != "" {
			addKey(strings.TrimSpace(*obj.ItemKey))
			return nil
		}
		if obj.Key != nil && strings.TrimSpace(*obj.Key) != "" {
			addKey(strings.TrimSpace(*obj.Key))
			return nil
		}
		if allowMissing {
			return nil
		}
		return resolveKeysError("malformed keys JSON: entries must be strings or objects with a key or item_key field")
	}
	return resolveKeysError("malformed keys JSON: entries must be strings or objects with a key or item_key field")
}

// resolveTrashKeys is resolveKeys for commands whose Use string already names
// the positionals as <itemKey>...: the root Args wrapper (installPositionalArgUsage)
// has validated their shape before RunE, so they are taken as given and only
// de-duplicated. --keys-from input, the mix with positionals and the empty list
// still go through resolveKeys.
func resolveTrashKeys(ctx context.Context, args []string, keysFrom string, stdin io.Reader) ([]string, error) {
	if keysFrom != "" || len(args) == 0 {
		return resolveKeys(ctx, args, keysFrom, stdin)
	}
	seen := make(map[string]struct{}, len(args))
	keys := make([]string, 0, len(args))
	for _, arg := range args {
		if _, ok := seen[arg]; ok || arg == "" {
			continue
		}
		seen[arg] = struct{}{}
		keys = append(keys, arg)
	}
	if len(keys) == 0 {
		return nil, usageErr(resolveKeysError("no item keys provided"))
	}
	return keys, nil
}
