// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build unix

package cli

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Inherited stdin does not necessarily support Go file deadlines. Poll the
// descriptor with a private wakeup pipe instead of changing stdin's settings.
// Only this watcher reads stdin until stop returns.
func watchDesktopStdinFile(stdin *os.File, onClose func()) (stop func(), err error) {
	raw, err := stdin.SyscallConn()
	if err != nil {
		return nil, err
	}
	var delayedRead bool
	if err := raw.Control(func(fd uintptr) {
		// Poll can report input before a noncanonical read has enough
		// bytes to finish. The wakeup pipe cannot interrupt that read.
		mode, err := unix.IoctlGetTermios(int(fd), desktopStdinGetTermios)
		delayedRead = err == nil && mode.Lflag&unix.ICANON == 0 && mode.Cc[unix.VMIN] > 1 && mode.Cc[unix.VTIME] > 0
	}); err != nil {
		return nil, err
	}
	if delayedRead {
		return nil, fmt.Errorf("stdin terminal uses noncanonical mode with VMIN > 1 and VTIME > 0; use a pipe or a regular file")
	}
	wake, signal, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	wakeFD := int32(wake.Fd()) //nolint:gosec // G115: Unix file descriptors are small non-negative ints; poll(2) takes int32.
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer wake.Close()
		err := raw.Control(func(fd uintptr) {
			var buf [4096]byte
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: wakeFD, Events: unix.POLLIN}} //nolint:gosec // G115: as above.
			for {
				_, err := unix.Poll(fds, -1)
				if err == unix.EINTR {
					continue
				}
				if fds[1].Revents != 0 {
					return
				}
				if err != nil || fds[0].Revents&unix.POLLNVAL != 0 {
					break
				}
				n, err := unix.Read(int(fd), buf[:])
				if err == unix.EINTR || err == unix.EAGAIN {
					continue
				}
				if err != nil || n == 0 {
					break
				}
			}
			onClose()
		})
		if err != nil {
			onClose()
		}
	}()
	return func() {
		_ = signal.Close()
		<-done
	}, nil
}
