// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// The --via local write route: edits through the Zotero 10 local API (ADR 0015).

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"zotio/internal/client"
	"zotio/internal/cliutil"
	"zotio/internal/config"
)

const (
	localWriteVia = "local"
	// localIdentityPrefix starts the journal identity of a write that went to a
	// Zotero database on this machine: local:<server ID>/users/0.
	localIdentityPrefix = "local:"
	// localAuthorizeWait bounds the wait for an answer in Zotero's dialog.
	localAuthorizeWait = 3 * time.Minute
)

// localWriteCommands are the commands that accept --via local. Each one was
// run against Zotero 10; any other write command refuses the flag, because
// ignoring it would send the edit to zotero.org.
var localWriteCommands = []string{
	"items create", "items new", "items update", "items move", "items add-to-collection",
	"items delete", "items restore", "items trash empty",
	"items tags add", "items tags remove",
	"collections create", "collections update", "collections move", "collections delete",
	"tags rename", "tags delete", "tags prune", "tags audit fix",
	"creators rename", "creators audit fix",
	"reading-list add", "reading-list start", "reading-list done",
	"journal undo",
}

func init() {
	for _, path := range localWriteCommands {
		entry := capabilityOverrides[path]
		if len(entry.Routes) == 0 {
			entry.Routes = []capabilityRoute{{Via: "default", Requires: entry.Requires}}
		}
		local := []string{preconditionLiveLocalAPI, preconditionLocalWriteKey}
		for _, req := range entry.Requires {
			if req == preconditionSyncedStore {
				local = append([]string{req}, local...)
			}
		}
		// A fresh slice: several entries share one Routes backing array.
		entry.Routes = append(append([]capabilityRoute(nil), entry.Routes...), capabilityRoute{Via: localWriteVia, Requires: local})
		capabilityOverrides[path] = entry
	}
}

func supportsLocalWrite(path string) bool {
	for _, supported := range localWriteCommands {
		if path == supported {
			return true
		}
	}
	return false
}

// selectLocalWriteRoute turns on the local route for a command that supports
// it and refuses every other library write. A read ignores a profile's value.
//
// A workflow step takes neither --profile nor --via from its runner, so the
// steps under a typed --profile that stores via=local would write to
// zotero.org. ZOTERO_PROFILE reaches the steps and stays allowed. A typed --via
// is refused before this.
func (f *rootFlags) selectLocalWriteRoute(cmd *cobra.Command) error {
	// The MCP server reuses one flag set, so no run may see an earlier route.
	f.localWrites, f.localWriteTarget = false, nil
	if f.via != localWriteVia {
		return nil
	}
	path := commandRegistryPath(cmd)
	runsSteps := path == "workflow run" || (path == "watch" || path == "tail") && cmd.Flags().Changed("workflow")
	if runsSteps && cmd.Flags().Changed("profile") {
		return usageErr(fmt.Errorf("profile %q stores via=local, which workflow steps do not receive from --profile: set ZOTERO_PROFILE=%s instead, or drop --profile and put --via local in the args of each step that writes", f.profileName, f.profileName))
	}
	if !supportsLocalWrite(path) {
		if capabilityOverrides[path].Operation != "write" || !writesLibrary(path) {
			return nil
		}
		return usageErr(fmt.Errorf("%s does not support --via local, and zotio does not send the edit to zotero.org instead; choose another --via value", path))
	}
	if strings.TrimSpace(f.connectorTarget) != "" {
		return usageErr(errors.New("--connector-target needs the desktop connector; with --via local, set \"collections\" on each item"))
	}
	f.localWrites = true
	return nil
}

// takeLocalRoute switches a run to the --via local route if a person has run
// auth local for the Zotero that is open now. It never asks for permission.
// Without a stored key it makes no request.
func (f *rootFlags) takeLocalRoute(ctx context.Context) bool {
	if f.localWrites {
		return true
	}
	if !localWriteKeysStored() {
		return false
	}
	cfg, err := f.loadConfig()
	if err != nil {
		return false
	}
	root, err := localAPIRoot(cfg.BaseURL)
	if err != nil {
		return false
	}
	serverID, err := fetchLocalServerID(ctx, root, f.timeout, f)
	if err != nil {
		return false
	}
	keys, err := cliutil.LoadLocalWriteKeys()
	if err != nil || keys[serverID] == "" {
		return false
	}
	f.localWrites = true
	f.localWriteTarget = &client.LocalWrite{ServerID: serverID, Key: keys[serverID]}
	return true
}

// takeLocalRouteForTags moves a create from the connector to the local API
// when an item carries a manual tag, which the connector stores as automatic or
// drops. Only --via auto may do so, and only without a connector save target.
func (f *rootFlags) takeLocalRouteForTags(ctx context.Context, items ...map[string]any) bool {
	return (f.via == "" || f.via == "auto") && strings.TrimSpace(f.connectorTarget) == "" &&
		len(connectorTagWarning(items...)) > 0 && f.takeLocalRoute(ctx)
}

// configureLocalWrites points a client's writes at the desktop it reads from.
func (f *rootFlags) configureLocalWrites(c *client.Client) error {
	if f.localWriteTarget == nil {
		root, err := localAPIRoot(c.BaseURL)
		if err != nil {
			return err
		}
		ctx := f.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		serverID, err := fetchLocalServerID(ctx, root, f.timeout, f)
		if err != nil {
			return err
		}
		keys, err := cliutil.LoadLocalWriteKeys()
		if err != nil {
			return configErr(err)
		}
		// A missing key does not stop a preview; the first write refuses it.
		f.localWriteTarget = &client.LocalWrite{ServerID: serverID, Key: keys[serverID]}
	}
	c.LocalWrite = f.localWriteTarget
	return nil
}

// localAPIRoot maps a library base such as http://localhost:23119/api/users/0
// to the local API root.
func localAPIRoot(baseURL string) (string, error) {
	if demoActive() {
		return "", preconditionErr(errors.New("demo mode (ZOTIO_DEMO) never writes through Zotero desktop, which would reach your real library; unset ZOTIO_DEMO first"))
	}
	if !isLocalZoteroAPI(baseURL) {
		return "", usageErr(errors.New("writing through Zotero desktop needs a base URL on this machine, such as http://localhost:23119/api/users/0"))
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", configErr(err)
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host + "/api/", nil
}

func localAPIHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("refusing a redirect from the Zotero local API")
	}}
}

// fetchLocalServerID reads the ID of the open Zotero database. Zotero 9 and
// older do not send one, and do not accept local writes.
func fetchLocalServerID(ctx context.Context, root string, timeout time.Duration, flags *rootFlags) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, root, nil)
	if err != nil {
		return "", err
	}
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	resp, err := localAPIHTTPClient(timeout).Do(req)
	if err != nil {
		return "", classifyAPIError(err, flags)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxKeyMetadataResponseBytes))
	if resp.StatusCode == http.StatusForbidden {
		return "", preconditionErr(errors.New("the Zotero local API is disabled: in Zotero, turn on Settings > Advanced > \"Allow other applications on this computer to communicate with Zotero\""))
	}
	serverID := strings.TrimSpace(resp.Header.Get(client.ServerIDHeader))
	if serverID == "" {
		return "", preconditionErr(errors.New("writing through Zotero desktop needs Zotero 10 or later: the running Zotero sent no server ID; update Zotero, or drop --via local to write through zotero.org"))
	}
	return serverID, nil
}

// localWriteFailure classifies the errors of the local route, whose Web API
// hints would point at the wrong library. handled is false for all others.
func localWriteFailure(err error, flags *rootFlags) (classified error, handled bool) {
	var setup *client.LocalWriteError
	if errors.As(err, &setup) {
		if setup.Problem == client.LocalWriteKeyRejected {
			return authErr(err), true
		}
		return preconditionErr(err), true
	}
	if flags == nil || !flags.localWrites || client.IsAmbiguousWriteError(err) {
		return nil, false
	}
	switch apiStatus(err) {
	case http.StatusPreconditionFailed:
		return apiErr(fmt.Errorf("%w\nhint: the object changed in Zotero after this command read its version (version conflict)."+
			"\n      Review the change, then run the command again; it reads the current version.", err)), true
	case http.StatusBadRequest:
		return usageErr(fmt.Errorf("%w\nhint: Zotero rejected a value in the request; check the arguments and flag values", err)), true
	case http.StatusForbidden:
		return authErr(fmt.Errorf("%w\nhint: Zotero does not let you edit this library; a group library can be read-only for your account.", err)), true
	}
	return nil, false
}

// writeIdentity is the journal identity of the library a request writes to. A
// local write names the Zotero database, because users/0 is every database's
// personal library and an undo must reach the plane the run wrote to.
func writeIdentity(c *client.Client, u *url.URL) string {
	identity := client.LibraryIdentity(u)
	if c.LocalWrite == nil {
		return identity
	}
	if identity == "" {
		identity = "users/0"
	}
	return localIdentityPrefix + c.LocalWrite.ServerID + "/" + identity
}

// checkUndoRoute refuses an undo on the other plane than the recorded one,
// before any client or key is needed.
func checkUndoRoute(flags *rootFlags, runID, identity string) error {
	local := strings.HasPrefix(identity, localIdentityPrefix)
	switch {
	case local && !flags.localWrites:
		return usageErr(fmt.Errorf("run %s was written through Zotero desktop; undo it with --via local", runID))
	case !local && identity != "" && flags.localWrites:
		return usageErr(fmt.Errorf("run %s was written through zotero.org (%s); undo it without --via local", runID, identity))
	}
	return nil
}

func newAuthLocalCmd(flags *rootFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "local",
		Short: "Ask Zotero desktop for permission to edit the library with --via local",
		Long: `Asks the running Zotero desktop (version 10 or later) to let zotio edit the
library on this machine. Zotero shows a dialog: choose "Always Allow". zotio
then stores the local key in a private file beside the credentials file, and
write commands accept --via local. No zotero.org key is needed.

"Allow" grants one write only, so zotio does not store that answer.
"auth logout --yes" removes the stored key. To revoke the permission itself, use
Settings > Advanced > "Clear Write Authorizations" in Zotero.`,
		Example: "  zotio auth local\n  zotio items tags add ABCD2345 --tag read --via local --yes",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(flags.configPath)
			if err != nil {
				return configErr(err)
			}
			root, err := localAPIRoot(cfg.BaseURL)
			if err != nil {
				return err
			}
			keysPath, err := cliutil.LocalWriteKeysPath()
			if err != nil {
				return configErr(err)
			}
			if flags.noInput && !flags.dryRun {
				return usageErr(errors.New("auth local shows a dialog in Zotero that a person must answer; run it without --no-input and --agent"))
			}
			ctx := commandContext(cmd)
			serverID, err := fetchLocalServerID(ctx, root, flags.timeout, flags)
			if err != nil {
				return err
			}
			result := map[string]any{"saved": false, "server_id": serverID, "keys_path": keysPath}
			if flags.dryRun {
				result["dry_run"] = true
				if flags.asJSON {
					return printJSONFiltered(cmd.OutOrStdout(), result, flags)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "dry run: would ask Zotero for write access and store the key in %s; nothing sent\n", keysPath)
				return nil
			}
			// Read first: a damaged file must not cost the user the dialog.
			if _, err := cliutil.LoadLocalWriteKeys(); err != nil {
				return configErr(err)
			}
			fmt.Fprintln(cmd.ErrOrStderr(), "Zotero is asking for permission: choose \"Always Allow\" in its window.")
			key, err := requestLocalWriteKey(ctx, root, serverID)
			if err != nil {
				return err
			}
			if err := cliutil.SaveLocalWriteKey(serverID, key); err != nil {
				return configErr(fmt.Errorf("saving the local write key: %w", err))
			}
			result["saved"] = true
			if flags.asJSON {
				return printChangeResult(cmd.OutOrStdout(), result, flags)
			}
			if !flags.quiet {
				fmt.Fprintf(cmd.OutOrStdout(), "Local write key saved to %s\nAdd --via local to edit through Zotero desktop.\n", keysPath)
			}
			return nil
		},
	}
}

// requestLocalWriteKey opens Zotero's permission dialog and waits for the answer.
func requestLocalWriteKey(ctx context.Context, root, serverID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, root+"local/authorize", strings.NewReader(`{"appName":"zotio"}`))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(client.ServerIDHeader, serverID)
	resp, err := localAPIHTTPClient(localAuthorizeWait).Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return "", preconditionErr(fmt.Errorf("nobody answered the dialog in Zotero within %s; close it, then run zotio auth local again", localAuthorizeWait))
		}
		return "", classifyAPIError(err, nil)
	}
	defer resp.Body.Close()
	body, err := readCappedExternalBody(resp.Body, maxKeyMetadataResponseBytes)
	if err != nil {
		return "", apiErr(fmt.Errorf("reading Zotero's answer: %w", err))
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return "", authErr(errors.New("Zotero denied write access; run zotio auth local again and choose \"Always Allow\""))
	case http.StatusTooManyRequests:
		return "", rateLimitErr(errors.New("Zotero refuses more permission requests for now; wait a minute, then run zotio auth local again"))
	default:
		return "", apiErr(fmt.Errorf("Zotero answered the permission request with HTTP %d", resp.StatusCode))
	}
	var answer struct {
		Key      string `json:"key"`
		Remember bool   `json:"remember"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.Key == "" {
		return "", apiErr(errors.New("Zotero's answer to the permission request holds no key"))
	}
	if !answer.Remember {
		return "", authErr(errors.New("\"Allow\" grants a single write, so nothing was stored; run zotio auth local again and choose \"Always Allow\""))
	}
	return answer.Key, nil
}

// localWriteKeysStored reports whether auth local left a key on this machine.
func localWriteKeysStored() bool {
	path, err := cliutil.LocalWriteKeysPath()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// addDoctorLocalWritesReport says whether --via local can work with the Zotero
// that is running. It asks Zotero only when a key is stored.
func addDoctorLocalWritesReport(ctx context.Context, report map[string]any, flags *rootFlags, baseURL string) {
	if demoActive() {
		return
	}
	if !localWriteKeysStored() {
		report["local_writes"] = "not set up (with Zotero 10 or later, zotio auth local enables --via local, which needs no Web API key)"
		return
	}
	keys, err := cliutil.LoadLocalWriteKeys()
	if err != nil {
		report["local_writes"] = "unavailable (" + err.Error() + ")"
		return
	}
	root, err := localAPIRoot(baseURL)
	if err != nil {
		return
	}
	serverID, err := fetchLocalServerID(ctx, root, flags.timeout, flags)
	switch {
	case err != nil:
		report["local_writes"] = "unavailable (Zotero 10 or later did not answer)"
	case keys[serverID] == "":
		report["local_writes"] = "not set up for the open Zotero profile (run zotio auth local)"
	default:
		report["local_writes"] = "available with --via local (the key itself is not checked here)"
	}
}
