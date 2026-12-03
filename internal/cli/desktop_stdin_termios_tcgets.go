// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build aix || linux || solaris

package cli

import "golang.org/x/sys/unix"

const desktopStdinGetTermios = unix.TCGETS
