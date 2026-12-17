package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	c "github.com/TwiN/go-color"
)

const (
	versionPathStart = "./Versions/version-"

	// setupCompleteMarker is written last, so a directory left behind by an interrupted download isn't mistaken for a finished install
	setupCompleteMarker = ".setup-complete"

	// maxExtractBytes bounds the decompressed tar stream, so a gzip bomb or runaway setup download can't fill the disk. The 2013 client is around 160 MB, so 2 GiB leaves room for growth without letting a stream run unbounded
	maxExtractBytes = 2 << 30

	// maxExtractEntries bounds how many tar entries a version archive may hold. The 2013 client has under 1000 entries
	maxExtractEntries = 10_000

	// maxSetupDownloadBytes bounds the compressed setup download. The 2013 client is around 160 MB extracted, so 512 MiB leaves room for a compressed archive
	maxSetupDownloadBytes = 512 << 20

	// maxVersionResponseBytes bounds the setup domain's version name response, which is at most 64 characters plus whitespace
	maxVersionResponseBytes = 1024

	// setupRequestTimeout bounds every setup HTTP request, including reading the downloaded archive
	setupRequestTimeout = 10 * time.Minute
)

// versionPattern matches the client version names the setup domain serves, which double as directory names
var versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// checkVersion refuses a version that isn't a plain name, so it can't escape the Versions directory
func checkVersion(version string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("invalid client version %q", version)
	}

	return nil
}

var (
	// errExtractTooLarge marks a tar stream that read past the extraction byte limit
	errExtractTooLarge = errors.New("version archive exceeds the extraction byte limit")

	// errSetupDownloadTooLarge marks a setup download that read past its byte limit
	errSetupDownloadTooLarge = errors.New("setup download exceeds its byte limit")
)

// limitReader reads at most remaining bytes and reports its limit error rather than EOF once the stream goes past them, so a truncated archive or download can't look complete
type limitReader struct {
	r io.Reader
	remaining int64
	exceeded bool
	err error
}

func (l *limitReader) Read(p []byte) (int, error) {
	if int64(len(p)) > l.remaining+1 {
		p = p[:l.remaining+1]
	}

	n, err := l.r.Read(p)
	l.remaining -= int64(n)

	if l.remaining < 0 {
		l.exceeded = true

		return 0, l.err
	}

	return n, err
}

// setupClient is the HTTP client used for setup domain requests, with a timeout so a stalled server can't hold the download open forever
var setupClient = &http.Client{
	Timeout: setupRequestTimeout,
}

// extractVersionLimited writes a tar stream's contents into dir, which is rooted so entries such as ../x can't write outside it, with explicit limits on the tar stream's total bytes and entry count
func extractVersionLimited(r io.Reader, dir string, maxBytes int64, maxEntries int) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open version directory: %w", err)
	}

	defer root.Close()

	limited := &limitReader{
		r: r,
		remaining: maxBytes,
		err: errExtractTooLarge,
	}
	entries := 0

	for tr := tar.NewReader(limited); ; {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}

		if err != nil {
			if limited.exceeded {
				return fmt.Errorf("version archive exceeds %d bytes: %w", maxBytes, errExtractTooLarge)
			}

			return fmt.Errorf("read tar header: %w", err)
		}

		entries++
		if entries > maxEntries {
			return fmt.Errorf("version archive has more than %d entries", maxEntries)
		}

		switch name := filepath.FromSlash(header.Name); header.Typeflag {
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return fmt.Errorf("create directory: %w", err)
			}

			f, err := root.Create(name)
			if err != nil {
				return fmt.Errorf("create file: %w", err)
			}

			if _, err := io.Copy(f, tr); err != nil {
				f.Close()

				if limited.exceeded {
					return fmt.Errorf("version archive exceeds %d bytes: %w", maxBytes, errExtractTooLarge)
				}

				return fmt.Errorf("write file: %w", err)
			}

			if err := f.Close(); err != nil {
				return fmt.Errorf("write file: %w", err)
			}
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return fmt.Errorf("create directory: %w", err)
			}
		default:
			return fmt.Errorf("unknown tar header type: %c in file %s", header.Typeflag, header.Name)
		}
	}

	return nil
}

// extractVersion writes a tar stream's contents into dir within the archive byte and entry limits
func extractVersion(r io.Reader, dir string) error {
	return extractVersionLimited(r, dir, maxExtractBytes, maxExtractEntries)
}

// setupURL returns an absolute setup domain; a domain with a scheme, such as http://localhost:63488 for dev, is used as it is. Plain HTTP is refused unless it points at loopback
func setupURL(domain string) (string, error) {
	if !strings.Contains(domain, "://") {
		domain = "https://" + domain
	}

	u, err := url.Parse(domain)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("SETUPDOMAIN must be an absolute http or https URL: %q", domain)
	}

	if u.Scheme == "http" && !isLoopbackHostname(u.Hostname()) {
		return "", fmt.Errorf("SETUPDOMAIN must use https unless it points at loopback: %q", domain)
	}

	return domain, nil
}

// versionInstalled reports whether a version directory holds a finished install. A directory installed before the marker existed is still usable when its Studio executable is there
func versionInstalled(version string) bool {
	dir := versionPathStart + version

	if _, err := os.Stat(filepath.Join(dir, setupCompleteMarker)); err == nil {
		return true
	}

	_, err := os.Stat(filepath.Join(dir, exeName))

	return err == nil
}

// InstallSetup downloads and extracts a 2013 client version from the setup domain
func InstallSetup(domain, version string) error {
	if err := checkVersion(version); err != nil {
		return err
	}

	baseURL, err := setupURL(domain)
	if err != nil {
		return err
	}

	res, err := setupClient.Get(fmt.Sprintf("%s/2013/%s", baseURL, version))
	if err != nil {
		return fmt.Errorf("get version from setup: %w", err)
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("get version %s from setup: unexpected status %s", version, res.Status)
	}

	if res.ContentLength > maxSetupDownloadBytes {
		return fmt.Errorf("setup download exceeds %d bytes: %w", maxSetupDownloadBytes, errSetupDownloadTooLarge)
	}

	Log(c.InPurple("Get successful, downloading and extracting..."))

	archive := &limitReader{
		r: res.Body,
		remaining: maxSetupDownloadBytes,
		err: errSetupDownloadTooLarge,
	}

	gz, err := gzip.NewReader(archive)
	if err != nil {
		if archive.exceeded {
			return fmt.Errorf("setup download exceeds %d bytes: %w", maxSetupDownloadBytes, errSetupDownloadTooLarge)
		}

		return fmt.Errorf("create gzip reader: %w", err)
	}

	defer gz.Close()

	versionDir := versionPathStart + version

	// a finished install is never replaced; an unfinished one from an interrupted download is
	if _, err := os.Stat(versionDir); err == nil && versionInstalled(version) {
		return fmt.Errorf("client version %s is already installed", version)
	}

	if err := os.MkdirAll(filepath.Dir(versionDir), 0o755); err != nil {
		return fmt.Errorf("create versions directory: %w", err)
	}

	// extract next to the final location, then rename, so a failed download never leaves a directory that looks installed
	tempDir, err := os.MkdirTemp(filepath.Dir(versionDir), filepath.Base(versionDir)+".tmp-")
	if err != nil {
		return fmt.Errorf("create temporary version directory: %w", err)
	}

	defer os.RemoveAll(tempDir)

	if err := extractVersion(gz, tempDir); err != nil {
		if archive.exceeded {
			return fmt.Errorf("setup download exceeds %d bytes: %w", maxSetupDownloadBytes, errSetupDownloadTooLarge)
		}

		return err
	}

	if err := os.WriteFile(filepath.Join(tempDir, setupCompleteMarker), nil, 0o644); err != nil {
		return fmt.Errorf("write install marker: %w", err)
	}

	if err := os.Chmod(tempDir, 0o755); err != nil {
		return fmt.Errorf("set version directory permissions: %w", err)
	}

	if err := os.RemoveAll(versionDir); err != nil {
		return fmt.Errorf("remove unfinished version directory: %w", err)
	}

	if err := os.Rename(tempDir, versionDir); err != nil {
		return fmt.Errorf("move version into place: %w", err)
	}

	Log(c.InGreen(fmt.Sprintf("Version %s downloaded and extracted successfully", version)))

	return nil
}

// LoadFromSetup returns the 2013 client version the setup domain serves, installing it if it isn't here yet
func LoadFromSetup(domain string) (string, error) {
	baseURL, err := setupURL(domain)
	if err != nil {
		return "", err
	}

	res, err := setupClient.Get(fmt.Sprintf("%s/2013/version", baseURL))
	if err != nil {
		return "", fmt.Errorf("get version from setup: %w", err)
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get version from setup: unexpected status %s", res.Status)
	}

	// a version name is at most 64 characters, so the limit leaves room for whitespace and still catches a wrong endpoint
	verbytes, err := io.ReadAll(io.LimitReader(res.Body, maxVersionResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("read version from response body: %w", err)
	}

	if len(verbytes) > maxVersionResponseBytes {
		return "", fmt.Errorf("version response exceeds %d bytes", maxVersionResponseBytes)
	}

	ver := strings.TrimSpace(string(verbytes))

	if err := checkVersion(ver); err != nil {
		return "", err
	}

	if !versionInstalled(ver) {
		Log(c.InPurple(fmt.Sprintf("Version %s not found, downloading from %s...", ver, domain)))
		return ver, InstallSetup(domain, ver)
	}

	Log(c.InGreen(fmt.Sprintf("Version %s already exists, skipping download", ver)))

	return ver, nil
}
