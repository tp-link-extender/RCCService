package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckVersion(t *testing.T) {
	good := []string{"1", "1.2.3", "version-2013", "a_b-c.d"}
	bad := []string{"", ".", "..", "../x", "a/b", `a\b`, "with space", strings.Repeat("x", 65)}

	for _, v := range good {
		if err := checkVersion(v); err != nil {
			t.Errorf("%q rejected: %v", v, err)
		}
	}

	for _, v := range bad {
		if err := checkVersion(v); err == nil {
			t.Errorf("%q accepted, want rejected", v)
		}
	}
}

func TestInstallSetupRejectsANonNameVersion(t *testing.T) {
	t.Chdir(t.TempDir())

	// no request should be made, so the URL doesn't matter
	if err := InstallSetup("127.0.0.1:1", "../../escape"); err == nil {
		t.Fatal("an escaping version was accepted")
	}

	if _, err := os.Stat("../escape"); !os.IsNotExist(err) {
		t.Errorf("a directory was created outside Versions")
	}
}

func TestVersionInstalledAcceptsAnOldInstall(t *testing.T) {
	const old string = versionPathStart + "1.2.3"

	t.Chdir(t.TempDir())

	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}

	// an install made before the marker existed still has the executable but no marker
	if err := os.WriteFile(filepath.Join(old, exeName), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if !versionInstalled("1.2.3") {
		t.Errorf("an old install with its executable was treated as missing")
	}
}

// setupServer serves an archive at /2013/<version>, like the setup domain
func setupServer(t *testing.T, archive []byte) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2013/1.2.3" {
			http.NotFound(w, r)
			return
		}

		w.Write(archive)
	}))

	t.Cleanup(srv.Close)

	return srv
}

// tarGz builds a gzipped tar of files, and any parent directories
func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func TestInstallSetupExtractsAndMarks(t *testing.T) {
	t.Chdir(t.TempDir())

	srv := setupServer(t, tarGz(t, map[string]string{"MercuryStudioBeta.exe": "binary", "content/fonts.txt": "font"}))

	if err := InstallSetup(srv.URL, "1.2.3"); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Join("Versions", "version-1.2.3", "content", "fonts.txt"))
	if err != nil {
		t.Fatal(err)
	}

	if string(body) != "font" {
		t.Errorf("extracted file = %q", body)
	}

	if !versionInstalled("1.2.3") {
		t.Errorf("a finished install was not marked as installed")
	}

	// a finished install is left alone
	if err := InstallSetup(srv.URL, "1.2.3"); err == nil {
		t.Errorf("reinstalling a finished version succeeded")
	}
}

func TestInstallSetupReplacesAnUnfinishedVersion(t *testing.T) {
	t.Chdir(t.TempDir())

	stale := filepath.Join("Versions", "version-1.2.3")

	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(stale, "stale"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := setupServer(t, tarGz(t, map[string]string{"MercuryStudioBeta.exe": "binary"}))

	if err := InstallSetup(srv.URL, "1.2.3"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(stale, "stale")); !os.IsNotExist(err) {
		t.Errorf("the unfinished install was not replaced")
	}

	if !versionInstalled("1.2.3") {
		t.Errorf("the replaced version was not marked as installed")
	}
}
