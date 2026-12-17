package main

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// childEnv returns a copy of the Orbiter's environment without ORBITER_KEY, so child engines cannot read the Site key
func childEnv() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env))

	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")

		if name == "ORBITER_KEY" || runtime.GOOS == "windows" && strings.EqualFold(name, "ORBITER_KEY") {
			continue
		}

		filtered = append(filtered, entry)
	}

	return filtered
}

// childExec builds a command for a child engine with the sanitised child environment
func childExec(name string, arg ...string) *exec.Cmd {
	cmd := exec.Command(name, arg...)
	cmd.Env = childEnv()

	return cmd
}
