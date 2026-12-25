// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// workflowRunAnnotationKeys may appear in any object of a workflow file. The
// runner ignores them: they document the file and never change a run.
var workflowRunAnnotationKeys = []string{"$comment", "$schema", "description"}

// workflowRunUnknownKeys describes every key of a workflow file that the
// runner would drop, or returns "" when there are none. The caller has already
// decoded data into a workflowRunSpec, so its shape is known to be valid.
func workflowRunUnknownKeys(data []byte) (string, error) {
	var problems []string
	check := func(raw json.RawMessage, target any, where string) (map[string]json.RawMessage, error) {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return nil, err
		}
		known := workflowRunJSONKeys(target)
		var unknown []string
		for key := range object {
			// encoding/json matches field names without regard to case.
			if !slices.Contains(workflowRunAnnotationKeys, key) &&
				!slices.ContainsFunc(known, func(name string) bool { return strings.EqualFold(name, key) }) {
				unknown = append(unknown, fmt.Sprintf("%q", key))
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			problems = append(problems, fmt.Sprintf("%s has unknown key %s (accepted: %s)",
				where, strings.Join(unknown, ", "), strings.Join(append(known, workflowRunAnnotationKeys...), ", ")))
		}
		return object, nil
	}

	top, err := check(data, workflowRunSpec{}, "top level")
	if err != nil {
		return "", err
	}
	for key, rawSteps := range top {
		if !strings.EqualFold(key, "steps") {
			continue
		}
		var steps []json.RawMessage
		if err := json.Unmarshal(rawSteps, &steps); err != nil {
			return "", err
		}
		for i, rawStep := range steps {
			where := fmt.Sprintf("step %d", i+1)
			step, err := check(rawStep, workflowRunStepSpec{}, where)
			if err != nil {
				return "", err
			}
			for key, rawWhen := range step {
				if !strings.EqualFold(key, "when") {
					continue
				}
				if _, err := check(rawWhen, workflowRunStepWhen{}, where+" when"); err != nil {
					return "", err
				}
			}
		}
	}
	return strings.Join(problems, "; "), nil
}

// workflowRunJSONKeys lists the JSON names of a spec struct's fields, so a new
// field is accepted without a second list to maintain.
func workflowRunJSONKeys(target any) []string {
	typ := reflect.TypeOf(target)
	keys := make([]string, 0, typ.NumField())
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		keys = append(keys, name)
	}
	return keys
}
