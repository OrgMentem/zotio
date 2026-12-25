// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// schemaDriftCompared names how much of the schema a comparison covered.
func schemaDriftCompared(deep bool) string {
	if deep {
		return "deep"
	}
	return "global"
}

// requireSchemaDriftBaseline refuses --fail-on-drift without a baseline. A
// first capture compares nothing, so passing it would let a job that starts
// without a baseline every time never fail.
func requireSchemaDriftBaseline(path string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return preconditionErr(fmt.Errorf("--fail-on-drift needs an existing baseline, but %s was not found; capture one first with 'zotio schema drift --deep' and the same --baseline", path))
	}
	return nil
}

// schemaDriftGate is the --fail-on-drift verdict: exit 11 for any delta, exit 9
// when the run cannot rule drift out. Only an unchanged schema version vouches
// for the per-type lists that a global comparison does not read.
func schemaDriftGate(deltas []schemaDelta, baseVersion, liveVersion string, deep bool) error {
	if len(deltas) > 0 {
		return gateErr(fmt.Errorf("schema drift detected in %d section(s)", len(deltas)))
	}
	if deep || (liveVersion != "" && baseVersion == liveVersion) {
		return nil
	}
	return preconditionErr(fmt.Errorf(
		"--fail-on-drift cannot rule out drift: Zotero-Schema-Version is %s, the baseline records %s, and the per-type fields and creator types were not compared; rerun with --deep against a baseline captured with --deep",
		cmp.Or(liveVersion, "not reported"), cmp.Or(baseVersion, "none")))
}
