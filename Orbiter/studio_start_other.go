//go:build !windows

package main

import (
	"fmt"
	"time"
)

const studioStartTimeout = 30 * time.Second

func studioStartupInfo(pid int) string {
	return fmt.Sprintf("Wine pid %d", pid)
}
