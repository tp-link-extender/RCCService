package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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

func TestExtractVersionEntries(t *testing.T) {
	build := func(t *testing.T, headers []tar.Header) *bytes.Buffer {
		t.Helper()

		var buf bytes.Buffer

		tw := tar.NewWriter(&buf)

		for _, h := range headers {
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}

			if h.Typeflag == tar.TypeReg {
				if _, err := tw.Write([]byte("body")); err != nil {
					t.Fatal(err)
				}
			}
		}

		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		return &buf
	}

	// an explicit directory entry is created alongside the file inside it
	dir := t.TempDir()
	archive := build(t, []tar.Header{
		{
			Name: "content/",
			Typeflag: tar.TypeDir,
			Mode: 0o755,
		},
		{
			Name: "content/fonts.txt",
			Typeflag: tar.TypeReg,
			Mode: 0o644,
			Size: 4,
		},
	})

	if err := extractVersion(archive, dir); err != nil {
		t.Fatal(err)
	}

	if body, err := os.ReadFile(filepath.Join(dir, "content", "fonts.txt")); err != nil || string(body) != "body" {
		t.Errorf("extracted file = %q, %v", body, err)
	}

	// a symlink entry is refused rather than created
	archive = build(t, []tar.Header{
		{
			Name: "link",
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/passwd",
		},
	})

	if err := extractVersion(archive, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unknown tar header type") {
		t.Errorf("symlink entry error = %v, want an unknown-type refusal", err)
	}

	// junk in place of a tar stream is a read error, not an empty install
	if err := extractVersion(strings.NewReader("not a tar stream at all, just junk bytes........"), t.TempDir()); err == nil || !strings.Contains(err.Error(), "read tar header") {
		t.Errorf("junk stream error = %v, want a read tar header error", err)
	}
}

func TestExtractVersionLimitedRejectsOversizedAndTooManyEntries(t *testing.T) {
	build := func(t *testing.T, names ...string) *bytes.Buffer {
		t.Helper()

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)

		for _, name := range names {
			if err := tw.WriteHeader(&tar.Header{
				Name: name,
				Typeflag: tar.TypeReg,
				Mode: 0o644,
				Size: 4,
			}); err != nil {
				t.Fatal(err)
			}

			if _, err := tw.Write([]byte("body")); err != nil {
				t.Fatal(err)
			}
		}

		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}

		return &buf
	}

	if err := extractVersionLimited(build(t, "file.txt"), t.TempDir(), 100, 10); err == nil || !strings.Contains(err.Error(), "exceeds 100 bytes") {
		t.Errorf("byte-limited extraction = %v, want an exceeded bytes error", err)
	}

	if err := extractVersionLimited(build(t, "a", "b", "c"), t.TempDir(), 4096, 2); err == nil || !strings.Contains(err.Error(), "more than 2 entries") {
		t.Errorf("entry-limited extraction = %v, want a too many entries error", err)
	}

	if err := extractVersionLimited(build(t, "a", "b"), t.TempDir(), 4096, 2); err != nil {
		t.Errorf("extraction within both limits failed: %v", err)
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

func TestLoadFromSetupRejectsBadVersionReplies(t *testing.T) {
	t.Chdir(t.TempDir())

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))

	defer down.Close()

	if _, err := LoadFromSetup(down.URL); err == nil || !strings.Contains(err.Error(), "get version from setup") {
		t.Errorf("LoadFromSetup against a failing setup domain = %v, want a get-version error", err)
	}

	escaping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("../evil"))
	}))

	defer escaping.Close()

	if _, err := LoadFromSetup(escaping.URL); err == nil {
		t.Errorf("LoadFromSetup accepted an escaping version name")
	}

	if _, err := os.Stat("Versions"); !os.IsNotExist(err) {
		t.Errorf("a rejected version still created the Versions directory")
	}
}

func TestSetupURL(t *testing.T) {
	for domain, want := range map[string]string{
		"example.com": "https://example.com",
		"http://localhost:63488": "http://localhost:63488",
		"http://127.0.0.1:63488": "http://127.0.0.1:63488",
		"https://setup.example.com": "https://setup.example.com",
	} {
		got, err := setupURL(domain)
		if err != nil || got != want {
			t.Errorf("setupURL(%q) = (%q, %v), want (%q, nil)", domain, got, err, want)
		}
	}

	for _, domain := range []string{"http://setup.example.com", "http://192.0.2.1", "ftp://setup.example.com", "http://"} {
		if got, err := setupURL(domain); err == nil {
			t.Errorf("setupURL(%q) = %q, want it rejected", domain, got)
		}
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

func TestLoadFromSetupDownloadsOnce(t *testing.T) {
	t.Chdir(t.TempDir())

	archive := tarGz(t, map[string]string{"MercuryStudioBeta.exe": "binary"})

	var downloads atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/2013/version":
			w.Write([]byte("1.2.3\n"))
		case "/2013/1.2.3":
			downloads.Add(1)
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))

	defer srv.Close()

	ver, err := LoadFromSetup(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	if ver != "1.2.3" {
		t.Errorf("LoadFromSetup = %q, want 1.2.3", ver)
	}

	if !versionInstalled(ver) {
		t.Fatalf("version %s was not installed by LoadFromSetup", ver)
	}

	// the second load finds the version already here and downloads nothing
	if ver, err := LoadFromSetup(srv.URL); err != nil || ver != "1.2.3" {
		t.Errorf("second LoadFromSetup = %q, %v", ver, err)
	}

	if n := downloads.Load(); n != 1 {
		t.Errorf("archive downloads = %d, want 1", n)
	}
}

func TestInstallSetupRejectsOversizedDownload(t *testing.T) {
	t.Chdir(t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.FormatInt(maxSetupDownloadBytes+1, 10))
	}))

	defer srv.Close()

	if err := InstallSetup(srv.URL, "1.2.3"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("oversized setup download error = %v, want an exceeds error", err)
	}
}

func TestLimitReaderReportsItsError(t *testing.T) {
	l := &limitReader{
		r: strings.NewReader("abcdef"),
		remaining: 3,
		err: errSetupDownloadTooLarge,
	}

	if _, err := io.ReadAll(l); !errors.Is(err, errSetupDownloadTooLarge) {
		t.Errorf("limitReader error = %v, want errSetupDownloadTooLarge", err)
	}
}
