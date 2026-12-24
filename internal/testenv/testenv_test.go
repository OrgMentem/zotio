// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package testenv

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
)

func TestGuardedDialRefusesTheDesktopAndTheNetwork(t *testing.T) {
	for _, tc := range []struct {
		address       string
		refuseDesktop bool
		allowed       bool
	}{
		{"localhost:23119", true, false},
		{"127.0.0.1:23119", true, false},
		{"[::1]:23119", true, false},
		{"127.0.0.1:23119", false, true},
		{"127.0.0.1:8080", true, true},
		{"api.zotero.org:443", false, false},
		{"192.0.2.1:80", false, false},
	} {
		dialed := false
		dial := guardedDial(func(context.Context, string, string) (net.Conn, error) {
			dialed = true
			return nil, nil
		}, tc.refuseDesktop)
		_, err := dial(context.Background(), "tcp", tc.address)
		if dialed != tc.allowed || errors.Is(err, syscall.ECONNREFUSED) == tc.allowed {
			t.Errorf("%s (refuse desktop %v): dialed = %v, err = %v; want allowed %v", tc.address, tc.refuseDesktop, dialed, err, tc.allowed)
		}
	}
}
