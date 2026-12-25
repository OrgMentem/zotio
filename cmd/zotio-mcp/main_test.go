package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

func TestIsLoopbackHTTPAddr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		addr string
		want bool
	}{
		{name: "ipv4 loopback", addr: "127.0.0.1:7777", want: true},
		{name: "localhost", addr: "localhost:7777", want: true},
		{name: "empty host wildcard", addr: ":7777", want: false},
		{name: "ipv4 wildcard", addr: "0.0.0.0:7777", want: false},
		{name: "ipv6 loopback", addr: "[::1]:7777", want: true},
		{name: "remote ipv4", addr: "1.2.3.4:7777", want: false},
		{name: "localhost with root dot", addr: "localhost.:7777", want: true},
		{name: "ipv6 loopback with zone", addr: "[::1%lo0]:7777", want: true},
		{name: "ipv6 wildcard", addr: "[::]:7777", want: false},
		{name: "ipv4-mapped loopback", addr: "[::ffff:127.0.0.1]:7777", want: true},
		{name: "other name", addr: "myhost.local:7777", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isLoopbackHTTPAddr(tt.addr); got != tt.want {
				t.Fatalf("isLoopbackHTTPAddr(%q) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
}

func TestCheckUnauthenticatedExposure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		addr        string
		allowUnauth bool
		wantRefusal bool
	}{
		{name: "unauthenticated on loopback", addr: "127.0.0.1:7777", allowUnauth: true},
		{name: "unauthenticated on localhost", addr: "localhost:7777", allowUnauth: true},
		{name: "unauthenticated on wildcard", addr: ":7777", allowUnauth: true, wantRefusal: true},
		{name: "unauthenticated on all interfaces", addr: "0.0.0.0:7777", allowUnauth: true, wantRefusal: true},
		{name: "unauthenticated on remote address", addr: "192.168.1.5:7777", allowUnauth: true, wantRefusal: true},
		{name: "token auth off-host", addr: "0.0.0.0:7777"},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkUnauthenticatedExposure(tt.addr, tt.allowUnauth)
			if (err != nil) != tt.wantRefusal {
				t.Fatalf("checkUnauthenticatedExposure(%q, %v) = %v, want refusal %v", tt.addr, tt.allowUnauth, err, tt.wantRefusal)
			}
			if err != nil && !strings.Contains(err.Error(), "--allow-unauthenticated") {
				t.Fatalf("refusal %q does not name --allow-unauthenticated", err)
			}
		})
	}
}

func TestValidateMCPHTTPRequestOriginCases(t *testing.T) {
	tests := []struct {
		name             string
		host             string
		origin           string
		wantErrSubstring string
	}{
		{name: "same loopback origin", host: "localhost:7777", origin: "http://localhost:7777", wantErrSubstring: ""},
		{name: "origin without matching explicit port", host: "127.0.0.1:7777", origin: "http://127.0.0.1", wantErrSubstring: "Origin"},
		{name: "https origin without matching explicit port", host: "127.0.0.1:7777", origin: "https://127.0.0.1", wantErrSubstring: "Origin"},
		{name: "foreign origin", host: "127.0.0.1:7777", origin: "http://attacker.example:7777", wantErrSubstring: "Origin"},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:7777/mcp", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = tt.host
			req.Header.Set("Origin", tt.origin)
			err = validateMCPHTTPRequest("127.0.0.1:7777", req)
			if tt.wantErrSubstring == "" {
				if err != nil {
					t.Fatalf("validateMCPHTTPRequest rejected same loopback host/origin: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErrSubstring) {
				t.Fatalf("origin error = %v, want substring %q", err, tt.wantErrSubstring)
			}
		})
	}
}

func TestHardenedHTTPServerRejectsForeignHostOnLoopback(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	handler, _ := newHardenedStreamableHTTPServer(mcpServer, "127.0.0.1:7777", "")
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	req, err := http.NewRequest(http.MethodGet, httpServer.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.example"
	resp, err := httpServer.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign Host status = %d, want %d", resp.StatusCode, http.StatusForbidden)
	}
}

// An oversized POST is refused 413 whether the client declares its length
// or streams it chunked; a chunked body must not surface as a parse error.
func TestHardenedHTTPServerRefusesOversizedBody413(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	_, httpServer := newHardenedStreamableHTTPServer(mcpServer, "127.0.0.1:7777", "")
	ts := httptest.NewServer(httpServer.Handler)
	defer ts.Close()

	oversized := strings.Repeat("a", maxMCPHTTPBodyBytes+1)
	for _, tc := range []struct {
		name          string
		body          io.Reader
		contentLength int64
	}{
		{"content-length", strings.NewReader(oversized), int64(len(oversized))},
		// A body of unknown length goes out with chunked transfer encoding.
		{"chunked", io.MultiReader(strings.NewReader(oversized)), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", tc.body)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "127.0.0.1:7777"
			req.ContentLength = tc.contentLength
			req.Header.Set("Content-Type", "application/json")
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusRequestEntityTooLarge {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d (%s), want %d", resp.StatusCode, body, http.StatusRequestEntityTooLarge)
			}
			if !resp.Close {
				t.Error("413 without Connection: close")
			}
		})
	}
}

// A POST within the limit reaches mcp-go whole, sized or chunked.
func TestHardenedHTTPServerServesPostWithinLimit(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	_, httpServer := newHardenedStreamableHTTPServer(mcpServer, "127.0.0.1:7777", "")
	ts := httptest.NewServer(httpServer.Handler)
	defer ts.Close()

	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	for _, contentLength := range []int64{int64(len(initialize)), -1} {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", io.MultiReader(strings.NewReader(initialize)))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "127.0.0.1:7777"
		req.ContentLength = contentLength
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"protocolVersion"`) {
			t.Fatalf("content-length %d: status = %d (%s), want 200 with the initialize result", contentLength, resp.StatusCode, body)
		}
	}
}

// The Host check comes before the body: a foreign Host is refused 403 even
// when its body is also over the limit.
func TestHardenedHTTPServerRejectsForeignHostBeforeBodyLimit(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	_, httpServer := newHardenedStreamableHTTPServer(mcpServer, "127.0.0.1:7777", "")
	ts := httptest.NewServer(httpServer.Handler)
	defer ts.Close()

	oversized := strings.Repeat("a", maxMCPHTTPBodyBytes+1)
	for _, contentLength := range []int64{int64(len(oversized)), -1} {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", io.MultiReader(strings.NewReader(oversized)))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "evil.example"
		req.ContentLength = contentLength
		req.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("content-length %d: status = %d, want %d", contentLength, resp.StatusCode, http.StatusForbidden)
		}
	}
}

// A chunked body that goes past the limit and then stalls gets its 413 at
// once: the server must not wait to drain the rest of the body first.
func TestHardenedHTTPServerRefusesStalledOversizedChunkedBodyAtOnce(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	_, httpServer := newHardenedStreamableHTTPServer(mcpServer, "127.0.0.1:7777", "")
	ts := httptest.NewServer(httpServer.Handler)
	defer ts.Close()

	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	go func() {
		// One chunk one byte past the limit, then no terminating chunk:
		// the client holds the connection open and sends nothing more.
		w := bufio.NewWriter(conn)
		fmt.Fprint(w, "POST /mcp HTTP/1.1\r\nHost: 127.0.0.1:7777\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n")
		fmt.Fprintf(w, "%x\r\n%s\r\n", maxMCPHTTPBodyBytes+1, strings.Repeat("a", maxMCPHTTPBodyBytes+1))
		_ = w.Flush()
	}()

	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response while the body stalls past the limit: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
	if !resp.Close {
		t.Error("413 without Connection: close; the unread body would be taken as the next request")
	}
}

func TestValidBearerToken(t *testing.T) {
	t.Parallel()

	const expectedToken = "abcd"
	tests := []struct {
		name          string
		header        string
		expectedToken string
		want          bool
	}{
		{name: "exact bearer token", header: "Bearer " + expectedToken, expectedToken: expectedToken, want: true},
		{name: "missing header", expectedToken: expectedToken, want: false},
		{name: "wrong token", header: "Bearer wrong", expectedToken: expectedToken, want: false},
		{name: "lowercase bearer prefix", header: "bearer " + expectedToken, expectedToken: expectedToken, want: true},
		{name: "token whitespace is trimmed", header: "Bearer \t " + expectedToken + " \n", expectedToken: expectedToken, want: true},
		{name: "present token shorter than expected", header: "Bearer abc", expectedToken: expectedToken, want: false},
		{name: "empty expected token rejects trimmed empty credential", header: "Bearer    ", want: false},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/mcp", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}

			if got := validBearerToken(req, tt.expectedToken); got != tt.want {
				t.Fatalf("validBearerToken(%q, %q) = %v, want %v", tt.header, tt.expectedToken, got, tt.want)
			}
		})
	}
}

func TestResolveMCPAuthToken(t *testing.T) {
	t.Run("allow unauthenticated disables token", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "env-token")

		gotToken, gotSource, gotGen, err := resolveMCPAuthToken("literal-token", "", true)
		if err != nil {
			t.Fatalf("resolveMCPAuthToken returned error: %v", err)
		}
		if gotToken != "" || gotSource != "" || gotGen {
			t.Fatalf("resolveMCPAuthToken() = token %q source %q generated %v, want disabled auth", gotToken, gotSource, gotGen)
		}
	})

	t.Run("token file wins over environment", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "env-token")
		tokenFile := writeMCPTokenFile(t, "\ufefffile-token \r\n")

		gotToken, gotSource, gotGen, err := resolveMCPAuthToken("", tokenFile, false)
		if err != nil {
			t.Fatalf("resolveMCPAuthToken returned error: %v", err)
		}
		if gotToken != "file-token" {
			t.Fatalf("token = %q, want %q", gotToken, "file-token")
		}
		if gotSource != "flag:--mcp-auth-token-file" {
			t.Fatalf("source = %q, want %q", gotSource, "flag:--mcp-auth-token-file")
		}
		if gotGen {
			t.Fatal("generated = true, want false")
		}
	})

	t.Run("literal flag value is refused", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "")

		gotToken, gotSource, gotGen, err := resolveMCPAuthToken("literal-token", "", false)
		if err == nil {
			t.Fatal("resolveMCPAuthToken returned nil error, want refusal")
		}
		if gotToken != "" || gotSource != "" || gotGen {
			t.Fatalf("resolveMCPAuthToken() = token %q source %q generated %v, want empty result on error", gotToken, gotSource, gotGen)
		}
		if !strings.Contains(err.Error(), "refusing token on command line; use ZOTIO_MCP_TOKEN or --mcp-auth-token-file") {
			t.Fatalf("error = %q, want command-line token guidance", err)
		}
	})

	t.Run("environment token used without file", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "env-token")

		gotToken, gotSource, gotGen, err := resolveMCPAuthToken("", "", false)
		if err != nil {
			t.Fatalf("resolveMCPAuthToken returned error: %v", err)
		}
		if gotToken != "env-token" {
			t.Fatalf("token = %q, want %q", gotToken, "env-token")
		}
		if gotSource != "env:ZOTIO_MCP_TOKEN" {
			t.Fatalf("source = %q, want %q", gotSource, "env:ZOTIO_MCP_TOKEN")
		}
		if gotGen {
			t.Fatal("generated = true, want false")
		}
	})

	t.Run("empty token file is refused", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "env-token")
		tokenFile := writeMCPTokenFile(t, "\n")

		_, _, _, err := resolveMCPAuthToken("", tokenFile, false)
		if err == nil {
			t.Fatal("resolveMCPAuthToken returned nil error, want empty file error")
		}
		if !strings.Contains(err.Error(), "token file is empty") {
			t.Fatalf("error = %q, want empty token file error", err)
		}
	})

	t.Run("missing configured token generates random token", func(t *testing.T) {
		t.Setenv("ZOTIO_MCP_TOKEN", "")

		gotToken, gotSource, gotGen, err := resolveMCPAuthToken("", "", false)
		if err != nil {
			t.Fatalf("resolveMCPAuthToken returned error: %v", err)
		}
		if gotSource != "generated" || !gotGen {
			t.Fatalf("generated result source=%q generated=%v, want source=%q generated=true", gotSource, gotGen, "generated")
		}
		assertGeneratedMCPToken(t, gotToken)

		nextToken, nextSource, nextGen, err := resolveMCPAuthToken("", "", false)
		if err != nil {
			t.Fatalf("second resolveMCPAuthToken returned error: %v", err)
		}
		if nextSource != "generated" || !nextGen {
			t.Fatalf("second generated result source=%q generated=%v, want source=%q generated=true", nextSource, nextGen, "generated")
		}
		assertGeneratedMCPToken(t, nextToken)
		if nextToken == gotToken {
			t.Fatalf("two generated tokens matched: %q", gotToken)
		}
	})
}

func writeMCPTokenFile(t *testing.T, token string) string {
	t.Helper()

	path := t.TempDir() + "/token"
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	return path
}

func assertGeneratedMCPToken(t *testing.T, token string) {
	t.Helper()

	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(token) {
		t.Fatalf("generated token = %q, want 64 lowercase hex characters", token)
	}
}

// The MCP endpoint is reachable from anything that can open a local socket, so
// a client that sends headers and then dribbles its body must be cut off
// rather than pinning a goroutine and a file descriptor for as long as it
// likes. Only ReadHeaderTimeout was set before, which does not cover the body.
func TestMCPHTTPServerDisconnectsAClientThatStallsMidBody(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	srv := mcpHTTPServer(listener.Addr().String(), handler, 300*time.Millisecond, 300*time.Millisecond)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Announce a body, then never send it.
	if _, err := fmt.Fprintf(conn, "POST /mcp HTTP/1.1\r\nHost: %s\r\nContent-Length: 1024\r\n\r\n", listener.Addr()); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(conn); err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("server never dropped a client that stalled mid-body")
		}
	}
}

// A write deadline would sever a healthy Streamable HTTP or SSE session, which
// is the whole transport here, so the hardening has to stop short of one.
func TestNewMCPHTTPServerBoundsReadsAndIdleButNotWrites(t *testing.T) {
	t.Parallel()

	srv := newMCPHTTPServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Errorf("read/idle deadlines = %v/%v/%v, want all bounded", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout)
	}
	if srv.ReadTimeout < srv.ReadHeaderTimeout {
		t.Errorf("ReadTimeout %v is shorter than ReadHeaderTimeout %v", srv.ReadTimeout, srv.ReadHeaderTimeout)
	}
	if srv.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want unset so long-lived MCP streams survive", srv.WriteTimeout)
	}
}

// Asserting WriteTimeout is unset only covers half the risk: net/http also
// puts ReadTimeout on the connection, so if that deadline outlived the request
// read it would tear down exactly the long-lived sessions this transport is
// built on. This drives the real MCP shape -- POST a body, stall, then stream
// well past both deadlines -- and requires every frame to arrive.
func TestMCPHTTPServerKeepsStreamingPastItsReadAndIdleDeadlines(t *testing.T) {
	t.Parallel()

	const (
		deadline = 25 * time.Millisecond
		frames   = 6
	)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(3 * deadline) // a slow tool call before the first byte
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for i := range frames {
			fmt.Fprintf(w, "data: frame%d\n\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(deadline)
		}
	})
	srv := mcpHTTPServer(listener.Addr().String(), handler, deadline, deadline)
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "POST /mcp HTTP/1.1\r\nHost: %s\r\nContent-Length: 2\r\n\r\n{}", listener.Addr()); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	reader := bufio.NewReader(conn)
	got := 0
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, "data: frame") {
			got++
		}
	}
	if got != frames {
		t.Errorf("received %d of %d frames; a deadline severed a live stream", got, frames)
	}
}

// Go reads `--allow-unauthenticated false` as true: the server must refuse to
// start instead of serving the write tools without a token.
func TestMainRefusesASurplusArgument(t *testing.T) {
	if os.Getenv("ZOTIO_TEST_MCP_MAIN") == "1" {
		os.Args = []string{"zotio-mcp", "--transport", "stdio", "--allow-unauthenticated", "false"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainRefusesASurplusArgument$")
	cmd.Env = append(os.Environ(), "ZOTIO_TEST_MCP_MAIN=1", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "unexpected argument") {
		t.Fatalf("zotio-mcp = %v, output %s; want exit 2", err, out)
	}
}
