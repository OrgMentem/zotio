// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package client

import (
	"encoding/json"
	"net/http"

	"zotio/internal/cliutil"
)

// PostWithResponseHeaders is PostWithHeaders with the response headers retained.
func (c *Client) PostWithResponseHeaders(path string, body any, headers map[string]string) (json.RawMessage, int, http.Header, error) {
	if cliutil.IsVerifyEnv() && !cliutil.IsVerifyLiveHTTPEnv() {
		return verifyShortCircuitEnvelope(http.MethodPost, path), http.StatusOK, nil, nil
	}
	return c.doRequest(c.baseCtx(), http.MethodPost, path, nil, body, headers)
}
