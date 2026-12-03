// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build windows

package cli

import (
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var desktopPeekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

// A supervisor may pass a synchronous pipe, which has no cancelable Go read.
// Peek before reading so an empty pipe never holds the watcher in Read.
func watchDesktopStdinFile(stdin *os.File, onClose func()) (stop func(), err error) {
	handle := windows.Handle(stdin.Fd())
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return nil, err
	}
	if kind != windows.FILE_TYPE_PIPE && kind != windows.FILE_TYPE_DISK {
		return nil, fmt.Errorf("stdin must be a pipe or a regular file")
	}
	stopped, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var buf [4096]byte
		var ticker *time.Ticker
		defer func() {
			if ticker != nil {
				ticker.Stop()
			}
		}()
		for {
			select {
			case <-stopped:
				return
			default:
			}
			length := uint32(len(buf))
			if kind == windows.FILE_TYPE_PIPE {
				var available uint32
				ok, _, _ := desktopPeekNamedPipe.Call(uintptr(handle), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
				if ok == 0 {
					onClose()
					return
				}
				if available == 0 {
					if ticker == nil {
						ticker = time.NewTicker(50 * time.Millisecond)
					}
					select {
					case <-stopped:
						return
					case <-ticker.C:
					}
					continue
				}
				length = min(available, length)
			}
			if _, err := stdin.Read(buf[:length]); err != nil {
				onClose()
				return
			}
		}
	}()
	return func() {
		close(stopped)
		<-done
	}, nil
}
