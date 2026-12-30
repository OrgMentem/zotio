// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"zotio/internal/cli"
	"zotio/internal/cliutil"
	mcptools "zotio/internal/mcp"

	"github.com/mark3labs/mcp-go/server"
)

const defaultHTTPAddr = "127.0.0.1:7777" // Default streamable HTTP to loopback-only.

func main() {
	// MCP mirrors execute Cobra commands in-process, so install the same
	// mutation journal and local-mirror hooks used by the CLI before serving.
	cli.InstallRuntimeHooks()

	// Advertise resource + prompt capabilities alongside tools so hosts can
	// discover Zotero context and guided workflows.
	s := server.NewMCPServer(
		"Zotero",
		cli.Version(),
		server.WithToolCapabilities(false),
		server.WithResourceCapabilities(false, true),
		server.WithPromptCapabilities(true),
	)

	// The streamable-HTTP transport lets one binary serve stdio locally and HTTP
	// when hosted in a container/remote sandbox. Transport selection:
	// --transport flag, then ZOTIO_MCP_TRANSPORT env, then stdio (preserves prior
	// behavior). The stdio path uses the hardened NewStdioServer path below so
	// process stdout can be redirected away from the JSON-RPC stream.
	transport := flag.String("transport", defaultTransport(), "MCP transport: stdio | http")
	addr := flag.String("addr", defaultHTTPAddr, "bind address for http transport (host:port or :port)")
	mcpAuthToken := flag.String("mcp-auth-token", "", "refuse bearer tokens on the command line; use ZOTIO_MCP_TOKEN or --mcp-auth-token-file")
	mcpAuthTokenFile := flag.String("mcp-auth-token-file", "", "path to a file containing the bearer token required by the http transport (falls back to ZOTIO_MCP_TOKEN; if unset, a per-run token is generated and written to a 0600 file in the zotio state dir)")
	allowUnauth := flag.Bool("allow-unauthenticated", false, "disable bearer-token auth for the http transport (NOT recommended; loopback is not a per-user boundary)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if flag.NArg() > 0 {
		// Go reads `--allow-unauthenticated false` as true and stops at "false".
		fmt.Fprintf(os.Stderr, "unexpected argument %q; write a flag value as --flag=value\n", flag.Arg(0))
		os.Exit(2)
	}
	if *showVersion {
		fmt.Printf("zotio-mcp %s\n", cli.Version())
		return
	}

	library, err := cli.ResolveMCPLibrary()
	if err != nil {
		fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
		os.Exit(2)
	}
	mcptools.RegisterTools(s, library)
	mcptools.RegisterResources(s, library)
	mcptools.RegisterPrompts(s)

	// Announce the env-selected library and profile so MCP installs (which
	// configure these via env, not flags) are
	// verifiable from the host's server log.
	fmt.Fprintf(os.Stderr, "zotio-mcp %s\n", cli.Version())
	if g := library.GroupID(); g != "" {
		fmt.Fprintf(os.Stderr, "Zotero MCP: group library %s\n", g)
	} else {
		fmt.Fprintln(os.Stderr, "Zotero MCP: personal library")
	}
	if notice := library.LegacyMirrorNotice(); notice != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", notice)
	}
	if p := os.Getenv("ZOTERO_PROFILE"); p != "" {
		fmt.Fprintf(os.Stderr, "Zotero MCP: profile %s\n", p)
	}

	// Stdio MCP uses stdout as the JSON-RPC transport. Mirrored Cobra commands
	// still contain legacy direct os.Stdout
	// writes, so route accidental process-stdout chatter to stderr and pass the
	// original stdout handle only to the MCP transport. Harmless for HTTP (where
	// command output is captured per-tool), so applied before the switch.
	stdout := os.Stdout
	os.Stdout = os.Stderr

	switch strings.ToLower(*transport) {
	case "stdio":
		stdio := server.NewStdioServer(s)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(signals)
		go func() {
			<-signals
			cancel()
		}()
		if err := stdio.Listen(ctx, os.Stdin, stdout); err != nil {
			fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
			os.Exit(1)
		}
	case "http":
		// Loopback is not a per-user boundary: a co-resident local user (or a
		// non-browser local client)
		// can reach the port. Require a bearer token by default (auto-generated
		// and handed over through a private file) unless --allow-unauthenticated
		// is passed.
		if err := checkUnauthenticatedExposure(*addr, *allowUnauth); err != nil {
			fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
			os.Exit(2)
		}
		authToken, tokSource, tokGenerated, tokErr := resolveMCPAuthToken(*mcpAuthToken, *mcpAuthTokenFile, *allowUnauth)
		if tokErr != nil {
			fmt.Fprintf(os.Stderr, "MCP server error: cannot resolve auth token: %v\n", tokErr)
			os.Exit(1)
		}
		if !isLoopbackHTTPAddr(*addr) { // Warn when the MCP HTTP surface is exposed off-host.
			fmt.Fprintf(os.Stderr, "WARNING: Zotero MCP HTTP surface at %s is reachable by other hosts; it exposes typed tools with read+write access to the user's Zotero account, and the operator is responsible for network controls.\n", *addr)
		}
		listener, err := listenMCPHTTP(os.Stderr, *addr, authToken, tokSource, tokGenerated)
		if err != nil {
			fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
			os.Exit(1)
		}
		boundAddr := mcpBoundAddress(*addr, listener)
		httpSrv, httpServer := newHardenedStreamableHTTPServer(s, boundAddr, authToken)
		fmt.Fprintf(os.Stderr, "zotio-mcp serving MCP over streamable HTTP at %s\n", boundAddr)

		errs := make(chan error, 1)
		go func() {
			// httpSrv.Start would bind again; serve the listener that the
			// token handover was published for. httpSrv.Shutdown still
			// drains this server: it is the one installed on httpSrv.
			errs <- httpServer.Serve(listener)
		}()

		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
		defer signal.Stop(signals)

		select {
		case sig := <-signals:
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := httpSrv.Shutdown(shutdownCtx); err != nil {
				fmt.Fprintf(os.Stderr, "MCP server shutdown after %s failed: %v\n", sig, err)
				os.Exit(1)
			}
		case err := <-errs:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintf(os.Stderr, "MCP server error: %v\n", err)
				os.Exit(1)
			}
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown --transport %q (supported: stdio, http)\n", *transport)
		os.Exit(2)
	}
}

// defaultTransport reads ZOTIO_MCP_TRANSPORT env when set, otherwise falls
// back to "stdio" so running the binary with no args keeps today's behavior.
func defaultTransport() string {
	if t := os.Getenv("ZOTIO_MCP_TRANSPORT"); t != "" {
		return t
	}
	return "stdio"
}

// maxMCPHTTPBodyBytes caps a POST body. mcp-go reads the body once, after its
// Host check, and answers a larger one 413 with a JSON-RPC error.
const maxMCPHTTPBodyBytes = 4 << 20

// limitMCPPostBody makes an oversized POST end at once. net/http drains an
// unread body before it writes a response unless the body was refused: a
// Content-Length over the limit is refused unread by net/http itself, and a
// body of unknown length that goes past the limit trips http.MaxBytesReader.
// Either way the response carries Connection: close, so a client that stalls
// after the limit cannot hold the 413 back until the read deadline.
func limitMCPPostBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > maxMCPHTTPBodyBytes {
		closeMCPConnection(w, r)
		return
	}
	r.Body = &mcpPostBody{ReadCloser: http.MaxBytesReader(w, r.Body, maxMCPHTTPBodyBytes), w: w, r: r}
}

func closeMCPConnection(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 {
		w.Header().Set("Connection", "close")
	}
}

// mcpPostBody hands mcp-go a body that is too long as one byte past the
// limit, never as a read error. mcp-go reads at most the limit and one byte
// and answers 413 when it gets that byte; http.MaxBytesReader instead fails
// the read that crosses the limit, which mcp-go would answer as a 400 parse
// error. The byte stands in for the rest of the body, which is not read.
type mcpPostBody struct {
	io.ReadCloser
	w        http.ResponseWriter
	r        *http.Request
	tooLarge bool
}

func (b *mcpPostBody) Read(p []byte) (int, error) {
	if b.tooLarge {
		if len(p) == 0 {
			return 0, nil
		}
		p[0] = 0
		return 1, nil
	}
	n, err := b.ReadCloser.Read(p)
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		b.tooLarge = true
		closeMCPConnection(b.w, b.r)
		return n, nil
	}
	return n, err
}

// Route mcp-go through a custom HTTP server so POST bodies are capped,
// browser-origin requests are constrained, and the transport can drain via
// StreamableHTTPServer.Shutdown. The returned *http.Server is the one installed
// on the StreamableHTTPServer, so the caller can serve it on a listener it has
// already bound.
func newHardenedStreamableHTTPServer(mcpServer *server.MCPServer, addr, authToken string) (*server.StreamableHTTPServer, *http.Server) {
	var httpSrv *server.StreamableHTTPServer
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if err := validateMCPHTTPRequest(addr, r); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		// Authenticate every request before mcp-go sees it. Empty token means auth
		// was explicitly disabled via
		// --allow-unauthenticated.
		if authToken != "" && !validBearerToken(r, authToken) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			limitMCPPostBody(w, r)
		}
		httpSrv.ServeHTTP(w, r)
	})
	httpServer := newMCPHTTPServer(addr, mux)
	httpSrv = server.NewStreamableHTTPServer(mcpServer,
		server.WithStreamableHTTPServer(httpServer),
		server.WithMaxRequestBodyBytes(maxMCPHTTPBodyBytes))
	return httpSrv, httpServer
}

// listenMCPHTTP binds addr and only then hands over the auth token. The
// generated token file is named by the bind address, so publishing it before
// the bind let a second server on a busy address replace the live server's
// token and then exit on the bind failure, locking every client out.
func listenMCPHTTP(log io.Writer, addr, token, source string, generated bool) (net.Listener, error) {
	bind := addr
	if bind == "" {
		bind = ":http" // http.Server.ListenAndServe's default
	}
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, err
	}
	if err := announceMCPAuth(log, mcpBoundAddress(addr, listener), token, source, generated); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("cannot hand over generated auth token: %w", err)
	}
	return listener, nil
}

// Port zero asks the OS to choose a port. Use that port for the token
// file, origin check and startup message, keeping the configured host.
func mcpBoundAddress(addr string, listener net.Listener) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return addr
	}
	return net.JoinHostPort(host, port)
}

const (
	// mcpHTTPReadTimeout bounds how long one client may take to deliver a whole
	// request, headers and body together, so a sender that dribbles bytes
	// cannot pin a goroutine and a socket indefinitely.
	mcpHTTPReadTimeout = 30 * time.Second
	// mcpHTTPIdleTimeout reaps keep-alive connections between requests, which
	// is how an abandoned client otherwise accumulates file descriptors until
	// the process hits its limit.
	mcpHTTPIdleTimeout = 120 * time.Second
)

func newMCPHTTPServer(addr string, handler http.Handler) *http.Server {
	return mcpHTTPServer(addr, handler, mcpHTTPReadTimeout, mcpHTTPIdleTimeout)
}

// mcpHTTPServer builds the hardened server behind the MCP endpoint.
//
// WriteTimeout stays unset on purpose. Streamable HTTP and SSE responses are
// open for the life of a session, and a write deadline would sever a healthy
// stream mid-flight. Read and idle deadlines never apply to an in-flight
// response, so they bound slow senders and abandoned sockets without touching
// legitimate streaming.
func mcpHTTPServer(addr string, handler http.Handler, readTimeout, idleTimeout time.Duration) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
	}
}

// Local MCP HTTP servers are reachable from a browser. Validate Origin before
// mcp-go sees the request so loopback CSRF attempts cannot ride an ambient
// local server. StreamableHTTPServer's default localhost protection rejects
// non-loopback Host headers on loopback connections.
func validateMCPHTTPRequest(addr string, r *http.Request) error {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return nil
	}
	u, err := url.ParseRequestURI(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("forbidden Origin header")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("forbidden Origin header")
	}
	if !originAllowedForMCP(addr, u) {
		return fmt.Errorf("forbidden Origin header")
	}
	return nil
}

func originAllowedForMCP(addr string, u *url.URL) bool {
	hostport := u.Host
	if u.Port() == "" {
		hostport = net.JoinHostPort(u.Hostname(), defaultPortForScheme(u.Scheme))
	}
	return hostAllowedForMCP(addr, hostport)
}

func defaultPortForScheme(scheme string) string {
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func hostAllowedForMCP(addr, hostport string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	reqHost, reqPort, err := net.SplitHostPort(hostport)
	if err != nil {
		reqHost = hostport
		reqPort = port
	}
	host = strings.Trim(host, "[]")
	reqHost = strings.Trim(reqHost, "[]")
	if port != "" && reqPort != "" && port != reqPort {
		return false
	}
	if strings.EqualFold(reqHost, host) {
		return true
	}
	if isLoopbackHost(host) && isLoopbackHost(reqHost) {
		return true
	}
	return false
}

func isLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Classify only explicit loopback bind hosts as local: localhost (with or
// without its trailing root dot) and loopback IP literals, including IPv6
// with a zone such as [::1%lo0]. Other names are not resolved.
func isLoopbackHTTPAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.WithZone("").Unmap().IsLoopback()
}

// validBearerToken reports whether r carries the expected bearer token, using a
// constant-time comparison.
func validBearerToken(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(h[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// checkUnauthenticatedExposure refuses --allow-unauthenticated on an address
// other hosts can reach. Off-host, that combination hands read+write access to
// the user's Zotero account to anyone on the network, and a startup warning is
// no control. A host that must bind off-host keeps the bearer token: a reverse
// proxy can send it through ZOTIO_MCP_TOKEN or --mcp-auth-token-file.
func checkUnauthenticatedExposure(addr string, allowUnauth bool) error {
	if !allowUnauth || isLoopbackHTTPAddr(addr) {
		return nil
	}
	return fmt.Errorf("refusing --allow-unauthenticated on %s: other hosts can reach it and would get read+write tools with no authentication; bind a loopback address, or drop --allow-unauthenticated and set ZOTIO_MCP_TOKEN or --mcp-auth-token-file", addr)
}

// resolveMCPAuthToken picks the bearer token the HTTP transport enforces:
// --mcp-auth-token-file, then ZOTIO_MCP_TOKEN, else a freshly generated one.
// It returns an empty token (auth disabled) only when allowUnauth is set.
func resolveMCPAuthToken(flagToken, tokenFile string, allowUnauth bool) (token, source string, generated bool, err error) {
	if allowUnauth {
		return "", "", false, nil
	}
	if flagToken != "" {
		return "", "", false, errors.New("refusing token on command line; use ZOTIO_MCP_TOKEN or --mcp-auth-token-file")
	}
	if tokenFile != "" {
		tokenBytes, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", "", false, err
		}
		token := strings.TrimSpace(strings.TrimPrefix(string(tokenBytes), "\ufeff"))
		if token == "" {
			return "", "", false, errors.New("token file is empty")
		}
		return token, "flag:--mcp-auth-token-file", false, nil
	}
	if v := strings.TrimSpace(os.Getenv("ZOTIO_MCP_TOKEN")); v != "" {
		return v, "env:ZOTIO_MCP_TOKEN", false, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", false, err
	}
	return hex.EncodeToString(buf), "generated", true, nil
}

// announceMCPAuth logs how the HTTP transport authenticates. The log stream
// reaches supervisors, collectors, and support bundles, so a generated token
// never goes there: it is written to a private file and only the path is
// logged.
func announceMCPAuth(log io.Writer, addr, token, source string, generated bool) error {
	switch {
	case token == "":
		fmt.Fprintln(log, "WARNING: MCP HTTP transport is running WITHOUT authentication (--allow-unauthenticated); any local process can invoke read+write tools.")
	case generated:
		path, err := writeGeneratedMCPToken(addr, token)
		if err != nil {
			return err
		}
		fmt.Fprintf(log, "zotio-mcp: HTTP transport requires a bearer token. Generated one for this run and wrote it to %s (mode 0600); send its contents as \"Authorization: Bearer <token>\". Each start replaces it; pin a stable token via ZOTIO_MCP_TOKEN or --mcp-auth-token-file.\n", path)
	default:
		fmt.Fprintf(log, "zotio-mcp: HTTP transport requires a bearer token (source: %s).\n", source)
	}
	return nil
}

// writeGeneratedMCPToken stores a generated bearer token the way zotio stores
// its other secrets: an atomically replaced 0600 file in a 0700 directory, here
// the zotio state dir. The file name carries the bind address so two servers on
// different ports do not overwrite each other's token. The trailing newline is
// trimmed by resolveMCPAuthToken, so the file also works as
// --mcp-auth-token-file.
func writeGeneratedMCPToken(addr, token string) (string, error) {
	dir, err := cliutil.KindDir(cliutil.PathKindState)
	if err != nil {
		return "", err
	}
	name := "mcp-http-token-" + strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		default:
			return '_'
		}
	}, addr)
	path := filepath.Join(dir, name)
	if err := cliutil.AtomicWritePrivateFile(path, []byte(token+"\n"), 0o600, 0o700); err != nil {
		return "", err
	}
	return path, nil
}
