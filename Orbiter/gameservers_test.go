package main

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testStudioBody = "--rbxsig%dGVzdA==%\nprint(\"signed script\")\n"

func TestStudioScriptArgEscapesPathsForLua(t *testing.T) {
	const (
		path string = `C:\Users\tester\AppData\Local\Temp\studio-serve.lua`
		want string = `dofile("C:\\Users\\tester\\AppData\\Local\\Temp\\studio-serve.lua")`
	)

	if got := studioScriptArg(path); got != want {
		t.Errorf("studioScriptArg(%q) = %s, want %s", path, got, want)
	}
}

func TestWaitForFreePort(t *testing.T) {
	held, err := net.ListenPacket(proto, ":0")
	if err != nil {
		t.Fatal(err)
	}

	defer held.Close()

	port := held.LocalAddr().(*net.UDPAddr).Port
	if waitForFreePort(port, 150*time.Millisecond) {
		t.Errorf("port %d counted as free while it was held", port)
	}

	time.AfterFunc(100*time.Millisecond, func() {
		held.Close()
	})

	if !waitForFreePort(port, 3*time.Second) {
		t.Errorf("port %d was not free after it was released", port)
	}
}

func testStudioPath(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	if err := os.Mkdir(filepath.Join(dir, "content"), 0o700); err != nil {
		t.Fatal(err)
	}

	return filepath.Join(dir, exeName)
}

func TestStopRemovesTheStudioServeFile(t *testing.T) {
	path, err := writeStudioServeFile(testStudioPath(t), []byte(testStudioBody))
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

func TestStudioArgvKeepsTheServeTokenOutOfArgv(t *testing.T) {
	const token string = "super-secret-serve-token"

	exePath := testStudioPath(t)

	path, err := writeStudioServeFile(exePath, []byte(testStudioBody+token))
	if err != nil {
		t.Fatal(err)
	}

	defer os.Remove(path)

	argv := studioArgv(exePath, path)
	if strings.Contains(strings.Join(argv, " "), token) {
		t.Errorf("argv carries the serve token: %v", argv)
	}

	if filepath.Dir(path) != filepath.Join(filepath.Dir(exePath), "content") {
		t.Errorf("script outside Studio's content folder: %s", path)
	}

	want := `dofile("rbxasset://` + filepath.Base(path) + `")`

	if runtime.GOOS == "windows" {
		want = "delay(1,function() " + want + " end)"

		if len(argv) != 4 || argv[0] != exePath || argv[1] != "-testMode" {
			t.Errorf("expected a Windows test server launch: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exePath {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}

	if argv[len(argv)-2] != "-script" || argv[len(argv)-1] != want {
		t.Errorf("argv = %v, want asset script %s", argv, want)
	}
}

func TestStudioCommandUsesVersionDirectoryAndHostedEnvironment(t *testing.T) {
	t.Setenv("ORBITER_KEY", "test-secret")
	t.Setenv("MARINER_WEBVIEW_CEF", "1")

	exe := testStudioPath(t)
	cmd := studioCommand(exe, filepath.Join(filepath.Dir(exe), "content", "studio-serve-test.lua"))

	if cmd.Dir != filepath.Dir(exe) {
		t.Fatalf("Studio working directory = %q", cmd.Dir)
	}

	env := cmd.Environ()
	if envHas(env, "ORBITER_KEY") {
		t.Fatal("Studio inherited the Site key")
	}

	for name, want := range map[string]string{"MARINER_WEBVIEW_CEF": "0", "MERCURY_STUDIO_LAUNCHED": "1"} {
		if got, ok := envValue(env, name); !ok || got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	if os.Getenv("MARINER_WEBVIEW_CEF") != "1" {
		t.Fatal("changed parent environment")
	}
}

func TestStudioRejectsMissingSignatureHeader(t *testing.T) {
	if _, err := writeStudioServeFile(testStudioPath(t), []byte("<html>error</html>")); err == nil {
		t.Fatal("accepted an unsigned Site response")
	}
}

func TestWriteStudioServeFilePreservesSignedBody(t *testing.T) {
	const want string = testStudioBody

	path, err := writeStudioServeFile(testStudioPath(t), []byte(testStudioBody))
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

	if string(body) != want {
		t.Errorf("serve script file = %q, want %q", body, want)
	}
}
