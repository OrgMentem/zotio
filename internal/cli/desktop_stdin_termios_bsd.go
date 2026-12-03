// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package cli

import "golang.org/x/sys/unix"

const desktopStdinGetTermios = unix.TIOCGETA
