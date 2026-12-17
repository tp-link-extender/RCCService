package main

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func envHas(env []string, name string) bool {
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name) {
			return true
		}
	}

	return false
}

func envValue(env []string, name string) (string, bool) {
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if key == name || runtime.GOOS == "windows" && strings.EqualFold(key, name) {
			return value, true
		}
	}

	return "", false
}

func TestChildEnvRemovesOrbiterKeyAndKeepsTheRest(t *testing.T) {
	t.Setenv("ORBITER_KEY", "test-secret")
	t.Setenv("DISPLAY", ":99")
	t.Setenv("WINEPREFIX", "/tmp/wine-prefix")

	before := os.Environ()
	env := childEnv()

	if len(env) != len(before)-1 {
		t.Fatalf("childEnv kept %d entries, want %d (only ORBITER_KEY removed)", len(env), len(before)-1)
	}

	if envHas(env, "ORBITER_KEY") {
		t.Errorf("childEnv still carries ORBITER_KEY")
	}

	if value, ok := envValue(env, "DISPLAY"); !ok || value != ":99" {
		t.Errorf("childEnv dropped DISPLAY: %q, %v", value, ok)
	}

	if value, ok := envValue(env, "WINEPREFIX"); !ok || value != "/tmp/wine-prefix" {
		t.Errorf("childEnv dropped WINEPREFIX: %q, %v", value, ok)
	}

	if !envHas(env, "PATH") {
		t.Errorf("childEnv dropped PATH")
	}
}

func TestChildExecUsesFilteredEnvironment(t *testing.T) {
	t.Setenv("ORBITER_KEY", "test-secret")
	t.Setenv("ORBITER_TEST_KEEP", "kept")

	cmd := childExec("sh", "-c", `printf '%s\n%s' "$ORBITER_TEST_KEEP" "${ORBITER_KEY-unset}"`)

	if envHas(cmd.Env, "ORBITER_KEY") {
		t.Errorf("childExec carried ORBITER_KEY")
	}

	if value, ok := envValue(cmd.Env, "ORBITER_TEST_KEEP"); !ok || value != "kept" {
		t.Errorf("childExec dropped ORBITER_TEST_KEEP: %q, %v", value, ok)
	}

	if runtime.GOOS == "windows" {
		t.Skip("sh is not available on Windows")
	}

	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	if string(out) != "kept\nunset" {
		t.Errorf("child process saw %q, want %q", out, "kept\nunset")
	}
}
