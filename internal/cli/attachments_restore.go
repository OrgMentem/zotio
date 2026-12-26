// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/mutation"
)

func newAttachmentsRestoreCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "restore <attachment-key> <backup-file>",
		Short: "Restore a missing stored attachment from a local copy with the same checksum",
		Long: `Use the attachment key from 'items audit --verify-files', not the parent key.
Zotero desktop must report the original storage path and MD5 checksum. Supply a
trusted local backup. Preview checks the copy without writing. Add --yes to copy
it into the existing attachment folder. --dry-run always wins over --yes.

This command never downloads files, replaces existing files, restores linked
files or changes item records. It does not create a journal entry.`,
		Example: `  zotio attachments restore ABCD2345 ~/backup/paper.pdf
  zotio attachments restore ABCD2345 ~/backup/paper.pdf --yes`,
		Annotations: map[string]string{"mcp:read-only": "false", "mcp:writes-files": "true"},
		Args:        cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			key, source := args[0], args[1]
			if !zoteroItemKeyRE.MatchString(key) {
				return usageErr(errors.New("expected a Zotero attachment key"))
			}
			c, err := flags.newClient()
			if err != nil {
				return err
			}
			if !isLocalZoteroAPI(c.BaseURL) || demoActive() {
				return preconditionErr(errors.New("attachment recovery requires Zotero desktop"))
			}
			c.DryRun = false // Even --dry-run needs the live metadata and file URL.
			c.HTTPClient = localAPIHTTPClient(c.HTTPClient.Timeout)
			mode := resolveMutationMode(flags)
			if mutation.EffectiveMaxChanges(mutationOptions(flags)) == 0 {
				return preconditionErr(errors.New("restoring one file exceeds --max-changes 0"))
			}
			target, err := attachmentRestoreTarget(c, key)
			if err != nil {
				return preconditionErr(err)
			}
			if err := target.restore(source, mode.Apply, func() error {
				current, err := attachmentRestoreTarget(c, key)
				if err != nil {
					return err
				}
				if current != target {
					return errors.New("attachment changed during recovery; preview again")
				}
				return cmd.Context().Err()
			}); err != nil {
				return preconditionErr(err)
			}
			if flags.asJSON {
				return printJSONFiltered(cmd.OutOrStdout(), map[string]any{
					"mode": mode.Mode, "attachment_key": key, "source": source,
					"destination": target.path, "md5": target.md5,
				}, flags)
			}
			verb := "Would restore"
			if mode.Apply {
				verb = "Restored"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s from %q to %q (MD5 %s)\n", verb, key, source, target.path, target.md5)
			return err
		},
	}
}

type restoreTarget struct{ path, md5 string }

func attachmentRestoreTarget(c *client.Client, key string) (restoreTarget, error) {
	raw, err := c.Get("/items/"+key, nil)
	if err != nil {
		return restoreTarget{}, err
	}
	var row childRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return restoreTarget{}, err
	}
	d := row.Data
	if row.Key != key || d.Deleted != 0 || d.ItemType != "attachment" || (d.LinkMode != "imported_file" && d.LinkMode != "imported_url") {
		return restoreTarget{}, errors.New("expected a live stored attachment, not a parent, linked file or trashed item")
	}
	if len(d.MD5) != 32 {
		return restoreTarget{}, errors.New("Zotero has no usable MD5 checksum for this attachment")
	}
	// Never infer a path from a mirror row, a parent, or a backup filename.
	location, ok, err := fetchAttachmentFileURLError(c, key)
	if err != nil {
		return restoreTarget{}, err
	}
	u, err := url.Parse(location)
	if !ok || err != nil || u.Scheme != "file" || u.User != nil || (u.Host != "" && u.Host != "localhost") || u.RawQuery != "" || u.Fragment != "" {
		return restoreTarget{}, errors.New("Zotero did not return a local file URL for this attachment")
	}
	path := fileURLToPath(location)
	dir := filepath.Dir(path)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.HasPrefix(filepath.ToSlash(path), "//") ||
		filepath.Base(dir) != key || filepath.Base(filepath.Dir(dir)) != "storage" || filepath.Base(path) != d.Filename || strings.HasPrefix(d.Filename, ".") {
		return restoreTarget{}, errors.New("file URL does not match Zotero's storage folder, attachment key and filename")
	}
	return restoreTarget{path, strings.ToLower(d.MD5)}, nil
}

func (t restoreTarget) restore(source string, apply bool, recheck func() error) error {
	dir, name := filepath.Dir(t.path), filepath.Base(t.path)
	for _, folder := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(folder)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("expected an existing storage directory, not a link: %q", folder)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// The audit's Stat can also fail for inaccessible paths and dangling links.
	if _, err := root.Lstat(name); err == nil {
		return fmt.Errorf("refusing to replace %q", t.path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("backup must be a nonempty regular file, not a link")
	}
	file, err := os.Open(source) //nolint:gosec // G304: explicit backup path.
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.New("backup changed while opening it")
	}
	var reader io.Reader = file
	var temp *os.File
	stage := ""
	if apply {
		stage = ".zotio-restore-" + rand.Text()
		temp, err = root.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = root.Remove(stage) }()
		reader = io.TeeReader(file, temp)
	}
	sum, err := attachmentMD5(reader)
	var staged os.FileInfo
	if apply {
		if err == nil {
			staged, err = temp.Stat()
		}
		if closeErr := temp.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return err
	}
	if sum != t.md5 {
		return errors.New("backup MD5 does not match Zotero's checksum")
	}
	if !apply {
		return nil
	}
	if err := recheck(); err != nil {
		return err
	}
	// The desktop can move or replace a storage directory during a copy.
	// Do not publish into an old directory through the still-open root.
	current, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(current, pinned) {
		return errors.New("attachment folder changed during recovery")
	}
	ready, err := root.Lstat(stage)
	if err != nil || !os.SameFile(ready, staged) || ready.Size() != staged.Size() {
		return errors.New("staged copy changed during recovery")
	}
	// Link publishes the verified bytes atomically and never replaces a file
	// that Zotero or another process created during the copy.
	return root.Link(stage, name)
}
