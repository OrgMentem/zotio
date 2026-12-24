// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A webhook 3xx is never followed, so only a 2xx may be reported as delivered.
func TestDeliverWebhookStatusHandling(t *testing.T) {
	requireRefusedRedirects(t, false, "/hook", []redirectStatusCase{
		{name: "moved permanently", status: http.StatusMovedPermanently, wantErr: "webhook returned 301"},
		{name: "found", status: http.StatusFound, wantErr: "webhook returned 302"},
		{name: "permanent redirect", status: http.StatusPermanentRedirect, wantErr: "webhook returned 308"},
		{name: "ok", status: http.StatusOK},
		{name: "no content", status: http.StatusNoContent},
	}, func(_ *testing.T, _ *httptest.Server, url string) error {
		return deliverWebhook(context.Background(), url, []byte(`{"ok":true}`), false)
	})
}

// A webhook URL carries its credential in the path, so no failure may quote it,
// including the CR/LF a value read from a CRLF file ends with.
func TestDeliverWebhookTrailingCRLFDoesNotLeakURL(t *testing.T) {
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(false) })
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path
	}))
	t.Cleanup(srv.Close)

	sink, err := ParseDeliverSinkWithContext(context.Background(), "webhook:"+srv.URL+"/services/SECRET\r\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if err := deliverWebhook(context.Background(), sink.Target, []byte(`{}`), false); err != nil {
		t.Fatalf("parsed target did not deliver: %v", err)
	}
	if path := <-got; path != "/services/SECRET" {
		t.Fatalf("path = %q", path)
	}
	err = deliverWebhook(context.Background(), srv.URL+"/services/SECRET\r", []byte(`{}`), false)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error = %v, want a failure that does not quote the URL", err)
	}
}
