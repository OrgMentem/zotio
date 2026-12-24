// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package testenv keeps test binaries away from the developer's machine: the
// real HOME, the environment that selects a real library, a running Zotero
// desktop, and the network. TestMain functions call Isolate before any test
// runs. Nothing outside tests imports it.
package testenv

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"
)

// zoteroPort is the desktop's local API and connector port.
const zoteroPort = "23119"

// inheritedEnv lists the variables that outrank HOME or select a real library,
// account or profile. XDG_DATA_HOME is cleared rather than redirected so that a
// test that sets its own HOME gets its own store.
var inheritedEnv = []string{
	"XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "APPDATA",
	"ZOTERO_HOME", "ZOTERO_DATA_DIR", "ZOTERO_CONFIG_DIR", "ZOTERO_STATE_DIR", "ZOTERO_CACHE_DIR",
	"ZOTERO_CONFIG", "ZOTERO_BASE_URL", "ZOTERO_API_KEY", "ZOTERO_USER_ID",
	"ZOTERO_GROUP", "ZOTERO_PROFILE", "ZOTERO_PROFILE_DIR",
	"ZOTIO_DEMO", "ZOTIO_MCP_SURFACE", "ZOTIO_MCP_TOKEN", "ZOTIO_MCP_TRANSPORT",
}

// Isolate points HOME at a throwaway directory, clears inheritedEnv, and makes
// http.DefaultTransport refuse a running Zotero desktop and every host that is
// not loopback. The caller removes the returned directory after the tests.
//
// bindsDesktopPort says that tests of the package emulate the desktop by
// listening on its port themselves. The guard then allows that port unless
// something holds it already. Other packages never need it, and must not probe
// it: go test runs packages in parallel, and the probe would take the port
// from a test that binds it.
func Isolate(bindsDesktopPort bool) (home string, err error) {
	home, err = os.MkdirTemp("", "zotio-test-home")
	if err != nil {
		return "", fmt.Errorf("creating isolated test HOME: %w", err)
	}
	if err := os.Setenv("HOME", home); err != nil {
		return home, err
	}
	for _, name := range inheritedEnv {
		if err := os.Unsetenv(name); err != nil {
			return home, err
		}
	}
	return home, guardDefaultTransport(bindsDesktopPort)
}

func guardDefaultTransport(bindsDesktopPort bool) error {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("http.DefaultTransport is %T, cannot guard it", http.DefaultTransport)
	}
	refuseDesktop := true
	if bindsDesktopPort {
		if listener, err := net.Listen("tcp", "127.0.0.1:"+zoteroPort); err == nil {
			refuseDesktop = false
			if err := listener.Close(); err != nil {
				return err
			}
		}
	}
	transport.DialContext = guardedDial((&net.Dialer{Timeout: 30 * time.Second}).DialContext, refuseDesktop)
	return nil
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// guardedDial refuses like a closed port, the outcome a test meets on a machine
// without Zotero or without a network.
func guardedDial(dial dialFunc, refuseDesktop bool) dialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ip := net.ParseIP(host)
		loopback := host == "localhost" || (ip != nil && ip.IsLoopback())
		if !loopback || (port == zoteroPort && refuseDesktop) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
		}
		return dial(ctx, network, address)
	}
}
