// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDesktopStdinRejectsNoncanonicalInterByteTimer(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	masterFD := int(master.Fd())
	if err := unix.IoctlSetPointerInt(masterFD, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	ptyNumber, err := unix.IoctlGetInt(masterFD, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", ptyNumber), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	fd := int(stdin.Fd())
	mode, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	mode.Lflag &^= unix.ICANON
	mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 2, 1
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, mode); err != nil {
		t.Fatal(err)
	}
	stop, err := watchDesktopStdinFile(stdin, func() { t.Error("unexpected stdin closure") })
	if stop != nil {
		stop()
	}
	if err == nil || !strings.Contains(err.Error(), "noncanonical") {
		t.Fatalf("watcher startup = %v, want a noncanonical-mode error", err)
	}

	mode.Lflag |= unix.ICANON
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, mode); err != nil {
		t.Fatal(err)
	}
	stop, err = watchDesktopStdinFile(stdin, func() { t.Error("unexpected stdin closure") })
	if err != nil {
		t.Fatalf("canonical terminal rejected: %v", err)
	}
	stop()
}
