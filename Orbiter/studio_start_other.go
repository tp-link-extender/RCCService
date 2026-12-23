//go:build !windows

package main

import "fmt"

func studioStartupInfo(pid int) string {
	return fmt.Sprintf("Wine pid %d", pid)
}
