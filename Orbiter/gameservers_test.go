package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func testStudioPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "content"), 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, exeName)
}

func TestWriteStudioServeFileIsPrivateAndCarriesTheURL(t *testing.T) {
	path, err := writeStudioServeFile(testStudioPath(t), studioServeScript(42, "deadbeef"))
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(path)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("serve script file mode = %o, want 600", info.Mode().Perm())
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	want := `dofile("http://127.0.0.1:64990/serve/42?t=deadbeef")`
	if string(body) != want {
		t.Errorf("serve script file = %q, want %q", body, want)
	}
}

func TestStudioScriptArgEscapesPathsForLua(t *testing.T) {
	path := `C:\Users\tester\AppData\Local\Temp\studio-serve.lua`
	want := `dofile("C:\\Users\\tester\\AppData\\Local\\Temp\\studio-serve.lua")`

	if got := studioScriptArg(path); got != want {
		t.Errorf("studioScriptArg(%q) = %s, want %s", path, got, want)
	}
}

func TestStudioArgvKeepsTheServeTokenOutOfArgv(t *testing.T) {
	token := "super-secret-serve-token"
	exePath := testStudioPath(t)
	path, err := writeStudioServeFile(exePath, studioServeScript(42, token))
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(path)

	argv := studioArgv(exePath, path)

	if strings.Contains(strings.Join(argv, " "), token) {
		t.Errorf("argv carries the serve token: %v", argv)
	}

	if filepath.Dir(path) != filepath.Join(filepath.Dir(exePath), "content") {
		t.Errorf("bootstrap outside Studio's content folder: %s", path)
	}
	if want := `dofile("rbxasset://` + filepath.Base(path) + `")`; argv[len(argv)-1] != want {
		t.Errorf("argv = %v, want asset script %s", argv, want)
	}

	if runtime.GOOS == "windows" {
		if len(argv) != 3 || argv[0] != exePath {
			t.Errorf("on Windows argv should start with the exe directly: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exePath {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}
}

func TestStopRemovesTheStudioServeFile(t *testing.T) {
	path, err := writeStudioServeFile(testStudioPath(t), studioServeScript(7, "tok"))
	if err != nil {
		t.Fatal(err)
	}

	s := newGameserver(7, engineStudio, &udpRelay{})
	s.serveScriptFile = path

	s.stop()

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("serve script file still exists after stop: %v", err)
	}
}
