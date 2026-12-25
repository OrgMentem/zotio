// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"regexp"
	"strings"
)

// annotationColorHexPattern is the only hex form Zotero stores, so any other
// spelling could never match an annotation.
var annotationColorHexPattern = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// validateAnnotationColor refuses a --color value that is neither a Zotero
// color name nor a hex color: it would match nothing and read as "no such
// highlights". A blank value means no filter.
func validateAnnotationColor(value string) error {
	color := strings.ToLower(strings.TrimSpace(value))
	if color == "" || annotationColorHexPattern.MatchString(annotationColorHex(color)) {
		return nil
	}
	return usageErr(fmt.Errorf("invalid --color value %q: must be yellow, red, green, blue, purple, magenta, orange, gray, or a hex value such as #ffd400", value))
}
