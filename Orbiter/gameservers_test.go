package main

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestWriteStudioServeFileIsPrivateAndCarriesTheURL(t *testing.T) {
	path, err := writeStudioServeFile(t.TempDir(), studioServeScript(42, "deadbeef"))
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
	path, err := writeStudioServeFile(t.TempDir(), studioServeScript(42, token))
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(path)

	argv := studioArgv(exeName, path)

	if strings.Contains(strings.Join(argv, " "), token) {
		t.Errorf("argv carries the serve token: %v", argv)
	}

	if !strings.Contains(argv[len(argv)-1], "studio-serve-") {
		t.Errorf("argv does not load the serve script file: %v", argv)
	}

	if runtime.GOOS == "windows" {
		if len(argv) != 3 || argv[0] != exeName {
			t.Errorf("on Windows argv should start with the exe directly: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exeName {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}
}

func TestStopRemovesTheStudioServeFile(t *testing.T) {
	path, err := writeStudioServeFile(t.TempDir(), studioServeScript(7, "tok"))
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
