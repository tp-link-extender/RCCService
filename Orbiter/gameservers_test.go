package main

import (
	"runtime"
	"testing"
)

func TestStudioServeScriptFetchesTheLoopbackURL(t *testing.T) {
	want := `dofile("http://127.0.0.1:64990/serve/42?t=deadbeef")`

	if got := studioServeScript(42, "deadbeef"); got != want {
		t.Errorf("studioServeScript = %s, want %s", got, want)
	}
}

func TestStudioScriptArgEscapesPathsForLua(t *testing.T) {
	path := `C:\Users\tester\AppData\Local\Temp\studio-serve.lua`
	want := `dofile("C:\\Users\\tester\\AppData\\Local\\Temp\\studio-serve.lua")`

	if got := studioScriptArg(path); got != want {
		t.Errorf("studioScriptArg(%q) = %s, want %s", path, got, want)
	}
}

func TestStudioArgvRunsTheServeScriptInline(t *testing.T) {
	script := studioServeScript(42, "deadbeef")
	argv := studioArgv(exeName, script)

	if argv[len(argv)-1] != script {
		t.Errorf("argv does not run the serve script inline: %v", argv)
	}

	if runtime.GOOS == "windows" {
		if len(argv) != 3 || argv[0] != exeName || argv[1] != "-script" {
			t.Errorf("on Windows argv should start with the exe directly: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exeName {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}
}
