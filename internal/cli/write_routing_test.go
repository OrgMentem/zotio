// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zotio/internal/cliutil"
	"zotio/internal/config"
	"zotio/internal/connector"
)

func TestResolveWebWriteBase(t *testing.T) {
	// A missing key is an actionable precondition failure for an apply.
	if base, err := resolveWebWriteBase(context.Background(), &config.Config{}, "", time.Second); ExitCode(err) != 9 || base != "" {
		t.Errorf("no key: got (%q, %v), want empty route and exit 9", base, err)
	}
	got, err := resolveWebWriteBase(context.Background(), &config.Config{ZoteroApiKey: "k", UserID: "99999"}, "", time.Second)
	if err != nil || got != zoteroWebAPIBase+"/users/99999" {
		t.Errorf("personal: got (%q, %v)", got, err)
	}
	// Group -> /groups/<gid>, no user id needed.
	got, err = resolveWebWriteBase(context.Background(), &config.Config{ZoteroApiKey: "k"}, "12345", time.Second)
	if err != nil || got != zoteroWebAPIBase+"/groups/12345" {
		t.Errorf("group: got (%q, %v)", got, err)
	}
	// Reads follow a local base that names a group, so writes must too, even
	// when the key's own user ID is known.
	for name, resolve := range map[string]func(context.Context, *config.Config, string, time.Duration) (string, error){
		"apply": resolveWebWriteBase, "preview": resolveWebWriteBaseWithoutPersist,
	} {
		cfg := &config.Config{ZoteroApiKey: "k", UserID: "99999", BaseURL: "http://localhost:23119/api/groups/123"}
		if got, err := resolve(context.Background(), cfg, "", time.Second); err != nil || got != zoteroWebAPIBase+"/groups/123" {
			t.Errorf("%s with a local group base: got (%q, %v), want /groups/123", name, got, err)
		}
	}
}

func TestResolveWebWriteBaseResolvesAndCachesUserID(t *testing.T) {
	isolateAuthHome(t)
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/keys/current" {
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
			return
		}
		if r.Header.Get("Zotero-API-Key") != "k" {
			http.Error(w, "missing key", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"userID":99,"username":"x","access":{}}`))
	}))
	defer srv.Close()
	old := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	defer func() { zoteroWebAPIBase = old }()

	cfg := &config.Config{ZoteroApiKey: "k", Path: filepath.Join(t.TempDir(), "config.toml")}
	got, err := resolveWebWriteBase(context.Background(), cfg, "", time.Second)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != srv.URL+"/users/99" {
		t.Errorf("base = %q, want %s/users/99", got, srv.URL)
	}
	if cfg.UserID != "99" {
		t.Errorf("user id not cached on config: %q", cfg.UserID)
	}
}

func TestWebReadRoutesWithEffectiveCredential(t *testing.T) {
	const webBase = "https://api.zotero.org"

	for _, scenario := range []string{"partial rotation", "failed config publish", "key override", "legacy cache"} {
		t.Run(scenario, func(t *testing.T) {
			home := isolateAuthHome(t)
			t.Setenv("ZOTERO_USER_ID", "")
			oldKey, newKey := "old-read-key", "new-read-key-"+scenario
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("Zotero-API-Key")
				switch r.URL.Path {
				case "/keys/current":
					if key == newKey {
						_, _ = w.Write([]byte(`{"userID":222}`))
						return
					}
				case "/users/111/items":
					if key == oldKey {
						_, _ = w.Write([]byte(`[]`))
						return
					}
				case "/users/222/items", "/users/333/items":
					if key == newKey {
						_, _ = w.Write([]byte(`[]`))
						return
					}
				}
				t.Errorf("unexpected Web request with key %q: %s", key, r.URL.Path)
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)
			interceptZoteroAPIs(t, srv)

			cfgPath := filepath.Join(home, "config.toml")
			writer, err := config.Load(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.SaveCredential(oldKey); err != nil {
				t.Fatal(err)
			}
			if err := writer.SaveUserID("111"); err != nil {
				t.Fatal(err)
			}
			flags := rootFlags{configPath: cfgPath, timeout: time.Second, noCache: true}
			readItems := func(wantID string) {
				t.Helper()
				c, err := flags.newWebReadClient(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if want := webBase + "/users/" + wantID; c.BaseURL != want {
					t.Fatalf("Web read base = %q, want %q", c.BaseURL, want)
				}
				if _, err := c.Get("/items", nil); err != nil {
					t.Fatalf("Web read: %v", err)
				}
			}
			readItems("111") // The matching persisted account needs no lookup.

			switch scenario {
			case "partial rotation":
				// Split the same two publications that SaveCredential makes.
				// Hold the config publication until the racing read has finished.
				published := make(chan error, 1)
				resume := make(chan struct{})
				finished := make(chan error, 1)
				go func() {
					published <- cliutil.SaveCredentials(&cliutil.Credentials{ZoteroApiKey: newKey})
					<-resume
					finished <- writer.SaveCredential(newKey)
				}()
				defer func() {
					close(resume)
					if err := <-finished; err != nil {
						t.Errorf("finish rotation: %v", err)
					}
				}()
				if err := <-published; err != nil {
					t.Fatal(err)
				}
			case "failed config publish":
				writer.Path = t.TempDir() // Atomic rename cannot replace a directory.
				if err := writer.SaveCredential(newKey); err == nil {
					t.Fatal("SaveCredential succeeded despite a blocked config destination")
				}
			case "key override":
				t.Setenv("ZOTERO_API_KEY", newKey)
			case "legacy cache":
				if err := os.WriteFile(cfgPath, []byte("user_id = '111'\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ZOTERO_API_KEY", newKey)
			}
			readItems("222")

			t.Setenv("ZOTERO_USER_ID", "333")
			readItems("333")
		})
	}
}

// Intercept at the transport, after the client has applied its normal rules
// for attaching credentials to Zotero Web and desktop requests.
func interceptZoteroAPIs(t *testing.T, srv *httptest.Server) {
	t.Helper()
	oldBase, oldTransport := zoteroWebAPIBase, http.DefaultTransport
	zoteroWebAPIBase = "https://api.zotero.org"
	fixtureHost := srv.Listener.Addr().String()
	http.DefaultTransport = authConfigRoundTripper(func(req *http.Request) (*http.Response, error) {
		origin := req.URL.Scheme + "://" + req.URL.Host
		switch origin {
		case "https://api.zotero.org", "http://localhost:23119":
		default:
			return nil, fmt.Errorf("unexpected request origin: %s", origin)
		}
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = fixtureHost
		return srv.Client().Transport.RoundTrip(clone)
	})
	t.Cleanup(func() {
		zoteroWebAPIBase, http.DefaultTransport = oldBase, oldTransport
	})
}

func TestFetchZoteroUserIDHonorsCanceledContext(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"userID":99}`))
	}))
	defer srv.Close()
	old := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	defer func() { zoteroWebAPIBase = old }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fetchZoteroUserID(ctx, &config.Config{ZoteroApiKey: "k"}, time.Second); err == nil {
		t.Fatal("fetchZoteroUserID returned nil error for canceled context")
	}
	if hits != 0 {
		t.Fatalf("server hits = %d, want 0 for pre-canceled context", hits)
	}
}

func TestKeyGroupWriteAccessHonorsCanceledContext(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"access":{"groups":{"123":{"write":true}}}}`))
	}))
	defer srv.Close()
	old := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	defer func() { zoteroWebAPIBase = old }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canWrite, known := keyGroupWriteAccess(ctx, &config.Config{ZoteroApiKey: "k"}, time.Second, "123")
	if canWrite || known {
		t.Fatalf("keyGroupWriteAccess = (%v, %v), want (false, false) for canceled context", canWrite, known)
	}
	if hits != 0 {
		t.Fatalf("server hits = %d, want 0 for pre-canceled context", hits)
	}
}

func TestKeyGroupWriteAccessPermissionBoundaries(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	tests := []struct {
		name         string
		groups       string
		groupID      string
		wantCanWrite bool
	}{
		{
			name:         "wildcard_all_grants_unlisted_group",
			groups:       `{"all":{"write":true}}`,
			groupID:      "999",
			wantCanWrite: true,
		},
		{
			name:         "absent_group_without_wildcard_is_denied",
			groups:       `{"123":{"write":true}}`,
			groupID:      "999",
			wantCanWrite: false,
		},
		{
			name:         "explicit_deny_precedes_wildcard_grant",
			groups:       `{"all":{"write":true},"999":{"write":false}}`,
			groupID:      "999",
			wantCanWrite: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				if r.Method != http.MethodGet || r.URL.Path != "/keys/current" {
					http.Error(w, "unexpected request", http.StatusNotFound)
					return
				}
				if got := r.Header.Get("Zotero-API-Key"); got != "group-access-test-key" {
					http.Error(w, "missing isolated test credential", http.StatusForbidden)
					return
				}
				_, _ = fmt.Fprintf(w, `{"access":{"groups":%s}}`, tc.groups)
			}))
			t.Cleanup(srv.Close)
			oldBase := zoteroWebAPIBase
			zoteroWebAPIBase = srv.URL
			t.Cleanup(func() { zoteroWebAPIBase = oldBase })

			canWrite, known := keyGroupWriteAccess(
				context.Background(),
				&config.Config{ZoteroApiKey: "group-access-test-key"},
				time.Second,
				tc.groupID,
			)
			if canWrite != tc.wantCanWrite || !known {
				t.Fatalf("keyGroupWriteAccess = (%v, %v), want (%v, true)", canWrite, known, tc.wantCanWrite)
			}
			if hits != 1 {
				t.Fatalf("keys/current hits = %d, want 1", hits)
			}
		})
	}
}

func TestKeyMetadataReadersRefuseCrossOriginRedirects(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	readers := []struct {
		name string
		read func() bool
	}{
		{
			name: "user_id",
			read: func() bool {
				_, err := fetchZoteroUserID(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second)
				return err == nil
			},
		},
		{
			name: "group_access",
			read: func() bool {
				canWrite, known := keyGroupWriteAccess(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second, "123")
				return canWrite || known
			},
		},
	}
	redirects := []struct {
		name   string
		status int
	}{
		{name: "302", status: http.StatusFound},
		{name: "307_body_preserving", status: http.StatusTemporaryRedirect},
	}

	for _, reader := range readers {
		for _, redirect := range redirects {
			t.Run(reader.name+"/"+redirect.name, func(t *testing.T) {
				targetHits := 0
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					targetHits++
					_, _ = w.Write([]byte(`{"userID":99,"access":{"groups":{"123":{"write":true}}}}`))
				}))
				defer target.Close()

				source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, target.URL+"/keys/current", redirect.status)
				}))
				defer source.Close()

				oldBase := zoteroWebAPIBase
				zoteroWebAPIBase = source.URL
				defer func() { zoteroWebAPIBase = oldBase }()

				if reader.read() {
					t.Fatal("cross-origin redirect unexpectedly succeeded")
				}
				if targetHits != 0 {
					t.Fatalf("redirect target hits = %d, want 0", targetHits)
				}
			})
		}
	}
}

func TestKeyMetadataReadersFollowSameOriginRedirect(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	redirectHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/keys/current":
			http.Redirect(w, r, "/keys/redirected", http.StatusFound)
		case "/keys/redirected":
			redirectHits++
			if got := r.Header.Get("Zotero-API-Key"); got != "k" {
				http.Error(w, "missing key", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"userID":99,"access":{"groups":{"123":{"write":true}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	defer func() { zoteroWebAPIBase = oldBase }()

	userID, err := fetchZoteroUserID(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second)
	if err != nil || userID != "99" {
		t.Fatalf("fetchZoteroUserID = (%q, %v), want (99, nil)", userID, err)
	}
	canWrite, known := keyGroupWriteAccess(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second, "123")
	if !canWrite || !known {
		t.Fatalf("keyGroupWriteAccess = (%v, %v), want (true, true)", canWrite, known)
	}
	if redirectHits != 2 {
		t.Fatalf("same-origin redirect hits = %d, want 2", redirectHits)
	}
}

func TestKeyMetadataReadersBoundAndValidateResponse(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	valid := `{"userID":99,"access":{"groups":{"123":{"write":true}}}}`
	atLimit := valid + strings.Repeat(" ", int(maxKeyMetadataResponseBytes)-len(valid))
	cases := []struct {
		name   string
		body   string
		wantOK bool
	}{
		{name: "exactly_at_limit", body: atLimit, wantOK: true},
		{name: "over_limit", body: atLimit + " ", wantOK: false},
		{name: "malformed_within_limit", body: `{"userID":99`, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			oldBase := zoteroWebAPIBase
			zoteroWebAPIBase = srv.URL
			defer func() { zoteroWebAPIBase = oldBase }()

			userID, err := fetchZoteroUserID(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second)
			userOK := err == nil && userID == "99"
			if userOK != tc.wantOK {
				t.Fatalf("fetchZoteroUserID = (%q, %v), success = %v, want %v", userID, err, userOK, tc.wantOK)
			}

			canWrite, known := keyGroupWriteAccess(context.Background(), &config.Config{ZoteroApiKey: "k"}, time.Second, "123")
			groupOK := canWrite && known
			if groupOK != tc.wantOK {
				t.Fatalf("keyGroupWriteAccess = (%v, %v), success = %v, want %v", canWrite, known, groupOK, tc.wantOK)
			}
			if !tc.wantOK && (canWrite || known) {
				t.Fatalf("failed group access read = (%v, %v), want (false, false)", canWrite, known)
			}
		})
	}
}

func TestConnectorBaseFromAPIBase(t *testing.T) {
	t.Parallel()

	got, ok := connectorBaseFromAPIBase("http://localhost:23119/api/users/0")
	if !ok || got != "http://localhost:23119/connector" {
		t.Fatalf("local base = (%q, %v), want connector base", got, ok)
	}
	got, ok = connectorBaseFromAPIBase("https://api.zotero.org/users/5847066")
	if ok || got != "" {
		t.Fatalf("web base = (%q, %v), want no connector base", got, ok)
	}
}

func TestResolveCreateVia(t *testing.T) {
	oldPing := connectorPing
	defer func() { connectorPing = oldPing }()
	connectorPing = func(ctx context.Context, c *connector.Client) error {
		if !strings.HasSuffix(c.BaseURL, "/connector") {
			return fmt.Errorf("unexpected connector base %q", c.BaseURL)
		}
		return nil
	}

	localFlags := rootFlags{configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), via: "auto", timeout: time.Second}
	got, err := localFlags.resolveCreateVia(context.Background(), false)
	if err != nil || got != "connector" {
		t.Fatalf("auto local reachable = (%q, %v), want connector", got, err)
	}

	got, err = localFlags.resolveCreateVia(context.Background(), true)
	if err != nil || got != "connector" {
		t.Fatalf("auto with collection = (%q, %v), want connector", got, err)
	}

	groupFlags := rootFlags{configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), via: "auto", group: "12345", timeout: time.Second}
	got, err = groupFlags.resolveCreateVia(context.Background(), false)
	if err != nil || got != "web" {
		t.Fatalf("auto group = (%q, %v), want web", got, err)
	}

	explicitGroupFlags := rootFlags{configPath: testConfigFile(t, "http://localhost:23119/api/users/0"), via: "connector", group: "12345", timeout: time.Second}
	if got, err := explicitGroupFlags.resolveCreateVia(context.Background(), false); err == nil || got != "" {
		t.Fatalf("explicit connector group = (%q, %v), want error", got, err)
	}

	groupBase := testConfigFile(t, "http://localhost:23119/api/groups/123")
	groupBaseFlags := rootFlags{configPath: groupBase, via: "auto", timeout: time.Second}
	if got, err := groupBaseFlags.resolveCreateVia(context.Background(), false); err != nil || got != "web" {
		t.Fatalf("auto group base = (%q, %v), want web", got, err)
	}
	groupBaseFlags.via = "connector"
	if got, err := groupBaseFlags.resolveCreateVia(context.Background(), false); err == nil || got != "" {
		t.Fatalf("explicit connector group base = (%q, %v), want error", got, err)
	}

	webFlags := rootFlags{configPath: testConfigFile(t, "https://api.zotero.org/users/5847066"), via: "connector", timeout: time.Second}
	if got, err := webFlags.resolveCreateVia(context.Background(), false); err == nil || got != "" {
		t.Fatalf("explicit connector non-local = (%q, %v), want error", got, err)
	}
}

func testConfigFile(t *testing.T, baseURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("base_url = %q\n", baseURL)), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// A preview reads the same plane as an apply but must never save config: the
// Web route resolves without persisting the user ID and without the notice.
func TestNewWriteClientPreviewResolvesRouteWithoutPersisting(t *testing.T) {
	oldAllowPrivateOutbound := allowPrivateOutboundForTests.Load()
	allowPrivateOutboundForTests.Store(true)
	t.Cleanup(func() { allowPrivateOutboundForTests.Store(oldAllowPrivateOutbound) })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"userID":4242}`))
	}))
	defer srv.Close()
	oldBase := zoteroWebAPIBase
	zoteroWebAPIBase = srv.URL
	t.Cleanup(func() { zoteroWebAPIBase = oldBase })

	for name, flags := range map[string]rootFlags{
		"default preview": {},
		"dry-run":         {yes: true, dryRun: true},
	} {
		t.Run(name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "config.toml")
			body := "base_url = \"http://localhost:23119/api/users/0\"\napi_key = \"k\"\n"
			if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			flags.configPath = configPath
			flags.timeout = time.Second
			flags.ctx = context.Background()
			c, err := flags.newWriteClient()
			if err != nil {
				t.Fatalf("new preview write client: %v", err)
			}
			if want := srv.URL + "/users/4242"; c.BaseURL != want {
				t.Fatalf("BaseURL = %q, want the write plane %q", c.BaseURL, want)
			}
			after, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != body {
				t.Fatalf("preview rewrote the config:\n%s", after)
			}
		})
	}
}

func TestRouteResolutionErrClassifiesFailures(t *testing.T) {
	auth := routeResolutionErr(fmt.Errorf("resolving Zotero user ID: %w", &keyMetadataStatusError{status: 403}))
	if got := ExitCode(auth); got != 4 {
		t.Fatalf("403 exit = %d, want 4", got)
	}
	net := routeResolutionErr(fmt.Errorf("resolving Zotero user ID: %w", errors.New("dial tcp: no route")))
	if got := ExitCode(net); got != 9 || !strings.Contains(net.Error(), "ZOTERO_USER_ID") {
		t.Fatalf("transport exit = %d (%v), want 9 with hint", got, net)
	}
}

// Demo mode points at the default local base, where the real desktop answers.
// No route may reach it.
func TestDemoModeRefusesConnector(t *testing.T) {
	oldPing := connectorPing
	t.Cleanup(func() { connectorPing = oldPing })
	connectorPing = func(context.Context, *connector.Client) error {
		t.Error("demo mode pinged the desktop connector")
		return nil
	}
	t.Setenv("ZOTIO_DEMO", "1")
	for _, via := range []string{"auto", "connector"} {
		flags := rootFlags{via: via, timeout: time.Second}
		if got, err := flags.resolveCreateVia(context.Background(), false); ExitCode(err) != 9 || got != "" || !strings.Contains(err.Error(), "ZOTIO_DEMO") {
			t.Errorf("--via %s = (%q, %v), want exit 9 naming ZOTIO_DEMO", via, got, err)
		}
	}
	if _, err := (&rootFlags{}).newConnector(); ExitCode(err) != 9 {
		t.Errorf("newConnector = %v, want exit 9", err)
	}
}
