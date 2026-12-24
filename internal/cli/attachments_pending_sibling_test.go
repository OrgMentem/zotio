// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"strings"
	"testing"
)

// A desktop attachment whose file has not synced yet also has no md5. Uploading
// into it would make our bytes its file.
func TestAttachmentsAddStoredLeavesForeignPendingChildAlone(t *testing.T) {
	for _, tc := range []struct {
		name, title, contentType string
	}{
		{name: "other title", title: "My scan", contentType: "application/pdf"},
		{name: "other content type", title: "paper.pdf", contentType: "text/html"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeZoteroUpload(t, "PARENTAB")
			f.children = []fakeUploadChild{{Key: "USER1", Filename: "paper.pdf", Title: tc.title, ContentType: tc.contentType}}
			setUploadTestEnv(t, f)
			path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))

			env, _, err := runAttachmentsAdd(t, applyFlags(), []string{"add", "PARENTAB", path})
			if err == nil || env.Result == nil || len(env.Result.Items) != 1 {
				t.Fatalf("env = %+v, err = %v; want one conflicting op", env, err)
			}
			item := env.Result.Items[0]
			reason := fmt.Sprint(item.Reason)
			if item.Status != "conflict" || !strings.Contains(reason, "USER1") || !strings.Contains(reason, "no registered file") {
				t.Fatalf("result item = %+v, want conflict naming the unregistered USER1", item)
			}
			creates, uploads, registers := f.snapshot()
			if creates+uploads+registers != 0 {
				t.Fatalf("traffic = creates:%d uploads:%d registers:%d, want none", creates, uploads, registers)
			}
		})
	}
}

// The connector writes only the personal library, so a base URL that names a
// group is refused like --group, before any request.
func TestAttachmentsAddViaConnectorRefusesGroupBase(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	t.Setenv("ZOTERO_BASE_URL", "http://127.0.0.1:1/api/groups/42")
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	flags := applyFlags()
	flags.via = "connector"
	_, _, err := runAttachmentsAdd(t, flags, []string{"add", "PARENTAB", path})
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "group base URL") {
		t.Fatalf("attachments add = %v, want usage exit 2 naming the group base URL", err)
	}
}

// The target means nothing for a file that goes under a named item. The preview
// refuses it too.
func TestAttachmentsAddViaConnectorRefusesTarget(t *testing.T) {
	f := newFakeZoteroUpload(t, "PARENTAB")
	setUploadTestEnv(t, f)
	path := writeUploadFixture(t, "paper.pdf", []byte(uploadFixturePDF))
	flags := &rootFlags{asJSON: true, maxChanges: -1, via: "connector", connectorTarget: "C9"}
	_, _, err := runAttachmentsAdd(t, flags, []string{"add", "PARENTAB", path})
	if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--connector-target") {
		t.Fatalf("preview = %v, want usage exit 2 naming --connector-target", err)
	}
}
