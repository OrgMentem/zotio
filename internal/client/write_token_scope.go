// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"zotio/internal/cliutil"
)

// WriteTokenScope identifies where Zotero remembers a write token this client
// sends: the library writes go to, and the API key that sends them. Local
// evidence about a token holds only inside one scope. The result is a digest,
// so a caller can store it without storing the key.
//
// It is empty when a write is only simulated, because no token is spent then.
func (c *Client) WriteTokenScope() (string, error) {
	if c.DryRun || (cliutil.IsVerifyEnv() && !cliutil.IsVerifyLiveHTTPEnv()) {
		return "", nil
	}
	base, err := c.baseURLFor(c.baseCtx(), "POST")
	if err != nil {
		return "", err
	}
	auth, err := c.authHeader()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.TrimRight(base, "/") + "\x00" + auth))
	return hex.EncodeToString(sum[:]), nil
}
