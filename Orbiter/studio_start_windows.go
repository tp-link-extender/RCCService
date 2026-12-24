package main

import (
	"fmt"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

type studioWindows struct {
	pid uint32
	visible, hidden, dialogs, unresponsive int
}

const studioStartTimeout = 90 * time.Second

var (
	isHungAppWindow = windows.NewLazySystemDLL("user32.dll").NewProc("IsHungAppWindow")
	studioWindowsFound studioWindows

	// The callback counts into these rather than through a pointer to a local, as Go may move a goroutine's stack while Windows still holds the old address.
	studioWindowsMu sync.Mutex

	// Register one callback for the lifetime of Orbiter. Never log window titles
	// or dialog text, which can contain ticket-bearing URLs.
	countStudioWindows = windows.NewCallback(func(hwnd windows.HWND, _ uintptr) uintptr {
		info := &studioWindowsFound

		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(hwnd, &pid); err != nil || pid != info.pid {
			return 1
		}

		if !windows.IsWindowVisible(hwnd) {
			info.hidden++

			return 1
		}

		info.visible++

		if isHungAppWindow.Find() == nil {
			if hung, _, _ := isHungAppWindow.Call(uintptr(hwnd)); hung != 0 {
				info.unresponsive++
			}
		}

		var class [64]uint16
		if n, err := windows.GetClassName(hwnd, &class[0], int32(len(class))); err == nil && windows.UTF16ToString(class[:n]) == "#32770" {
			info.dialogs++
		}

		return 1
	})
)

func studioStartupInfo(pid int) string {
	var session uint32

	if err := windows.ProcessIdToSessionId(uint32(pid), &session); err != nil {
		return fmt.Sprintf("Studio pid %d session unavailable: %v", pid, err)
	}

	prefix := fmt.Sprintf("Studio pid %d Windows session %d", pid, session)

	if session == 0 {
		prefix += " (noninteractive service session)"
	}

	studioWindowsMu.Lock()

	studioWindowsFound = studioWindows{
		pid: uint32(pid),
	}
	err := windows.EnumWindows(countStudioWindows, nil)
	info := studioWindowsFound

	studioWindowsMu.Unlock()

	if err != nil {
		return fmt.Sprintf("%s, window check failed: %v", prefix, err)
	}

	return fmt.Sprintf("%s, windows visible=%d hidden=%d dialogs=%d unresponsive=%d", prefix, info.visible, info.hidden, info.dialogs, info.unresponsive)
}
