package main

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const studioStartTimeout = 90 * time.Second

var isHungAppWindow = windows.NewLazySystemDLL("user32.dll").NewProc("IsHungAppWindow")

type studioWindows struct {
	pid                      uint32
	visible, hidden, dialogs int
	unresponsive             int
}

// Register one callback for the lifetime of Orbiter. Never log window titles
// or dialog text, which can contain ticket-bearing URLs.
var countStudioWindows = windows.NewCallback(func(hwnd windows.HWND, info *studioWindows) uintptr {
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

func studioStartupInfo(pid int) string {
	info := studioWindows{pid: uint32(pid)}
	var session uint32
	if err := windows.ProcessIdToSessionId(info.pid, &session); err != nil {
		return fmt.Sprintf("Studio pid %d session unavailable: %v", pid, err)
	}
	prefix := fmt.Sprintf("Studio pid %d Windows session %d", pid, session)
	if session == 0 {
		prefix += " (noninteractive service session)"
	}
	if err := windows.EnumWindows(countStudioWindows, unsafe.Pointer(&info)); err != nil {
		return fmt.Sprintf("%s, window check failed: %v", prefix, err)
	}
	return fmt.Sprintf("%s, windows visible=%d hidden=%d dialogs=%d unresponsive=%d", prefix, info.visible, info.hidden, info.dialogs, info.unresponsive)
}
