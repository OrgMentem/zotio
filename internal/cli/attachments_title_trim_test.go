// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"testing"
)

// The server stores trimmed values, so the request must carry the trimmed
// title for a retry to recognise its own unfinished upload.
func TestAttachmentTitleIsTrimmedAsTheServerStoresIt(t *testing.T) {
	path := writeUploadFixture(t, " spaced.pdf ", []byte(uploadFixturePDF))
	for title, want := range map[string]string{" My paper\n": "My paper", "": "spaced.pdf", " \t": "spaced.pdf"} {
		req, err := newStoredUploadRequest("PARENTAB", path, title)
		if err != nil {
			t.Fatal(err)
		}
		if req.Title != want {
			t.Errorf("title %q sent as %q, want %q", title, req.Title, want)
		}
	}
}
