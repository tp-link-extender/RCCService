package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/sha3"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	c "github.com/TwiN/go-color"
)

type (
	// limitReader reads at most remaining bytes and reports its limit error rather than EOF once the stream goes past them, so a truncated archive or download can't look complete
	limitReader struct {
		r io.Reader
		remaining int64
		exceeded bool
		err error
	}

	// setupManifest is the outer signed manifest file served at /manifest.json
	setupManifest struct {
		Payload string `json:"payload"`
		Signature string `json:"signature"`
	}

	// setupYear describes one year's compressed client archive
	setupYear struct {
		Version string `json:"version"`
		Size int64 `json:"size"`
		Hash string `json:"hash"`
	}

	// setupPayload is the signed manifest payload, with each year's archives keyed by platform
	setupPayload struct {
		Algorithm string `json:"algorithm"`
		Years map[string]map[string]setupYear `json:"years"`
	}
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

	// maxManifestBytes bounds the signed setup manifest response
	maxManifestBytes = 64 << 10

	// setupAlgorithm is the archive hash algorithm named in setup manifests
	setupAlgorithm = "sha3-256"

	// setupClientYear is the client year Orbiter installs from the setup domain
	setupClientYear = "2013"

	// setupRequestTimeout bounds every setup HTTP request, including reading the downloaded archive
	setupRequestTimeout = 10 * time.Minute
)

var (
	// versionPattern matches the client version names the setup domain serves, which double as directory names
	versionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

	// setupHashPattern matches a lowercase hex SHA3-256 digest
	setupHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

	//go:embed setup-public.pem
	setupPublicKeyPEM []byte

	// setupPublicKey verifies setup manifests; tests replace it with an ephemeral key
	setupPublicKey = mustParseSetupPublicKey(setupPublicKeyPEM)

	// errExtractTooLarge marks a tar stream that read past the extraction byte limit
	errExtractTooLarge = errors.New("version archive exceeds the extraction byte limit")

	// errSetupDownloadTooLarge marks a setup download that read past its byte limit
	errSetupDownloadTooLarge = errors.New("setup download exceeds its byte limit")

	// setupClient is the HTTP client used for setup domain requests, with a timeout so a stalled server can't hold the download open forever
	setupClient = &http.Client{
		Timeout: setupRequestTimeout,
	}
)

// checkVersion refuses a version that isn't a plain name, so it can't escape the Versions directory
func checkVersion(version string) error {
	if !versionPattern.MatchString(version) {
		return fmt.Errorf("invalid client version %q", version)
	}

	return nil
}

// extractVersionLimited writes a tar stream's contents into dir, which is rooted so entries such as ../x can't write outside it, with explicit limits on the tar stream's total bytes and entry count
func extractVersionLimited(r io.Reader, dir string, maxBytes int64, maxEntries int) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open version directory: %w", err)
	}

	defer root.Close()

	var entries int

	limited := &limitReader{
		r: r,
		remaining: maxBytes,
		err: errExtractTooLarge,
	}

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

func parseSetupPublicKey(data []byte) (*ecdsa.PublicKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("setup public key is not PEM encoded")
	}

	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse setup public key: %w", err)
	}

	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("setup public key is not an ECDSA public key")
	}

	if key.Curve != elliptic.P256() {
		return nil, errors.New("setup public key must use the P-256 curve")
	}

	return key, nil
}

func mustParseSetupPublicKey(data []byte) *ecdsa.PublicKey {
	key, err := parseSetupPublicKey(data)
	if err != nil {
		panic(err)
	}

	return key
}

// setupPlatformKey names this Orbiter's platform the way the setup manifest and domain do, so it installs its own client archives
func setupPlatformKey() (string, error) {
	if runtime.GOARCH == "amd64" {
		switch runtime.GOOS {
		case "windows":
			return "win-x64", nil
		case "linux":
			return "linux-x64", nil
		}
	}

	return "", fmt.Errorf("no setup client archives for %s/%s", runtime.GOOS, runtime.GOARCH)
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

// setupYearEntry validates a manifest year entry and returns it
func setupYearEntry(payload setupPayload, year, platform string) (setupYear, error) {
	entry, ok := payload.Years[year][platform]
	if !ok {
		return setupYear{}, fmt.Errorf("setup manifest has no %s entry for %s", year, platform)
	}

	if err := checkVersion(entry.Version); err != nil {
		return setupYear{}, err
	}

	if entry.Size <= 0 {
		return setupYear{}, fmt.Errorf("setup manifest size for %s must be positive", year)
	}

	if entry.Size > maxSetupDownloadBytes {
		return setupYear{}, fmt.Errorf("setup manifest size for %s exceeds %d bytes: %w", year, maxSetupDownloadBytes, errSetupDownloadTooLarge)
	}

	if !setupHashPattern.MatchString(entry.Hash) {
		return setupYear{}, fmt.Errorf("setup manifest hash for %s is not 64 lowercase hex characters", year)
	}

	return entry, nil
}

// verifySetupManifest verifies the ECDSA signature over the exact payload bytes and parses the payload
func verifySetupManifest(data []byte, pub *ecdsa.PublicKey) (setupPayload, error) {
	var manifest setupManifest

	if err := json.Unmarshal(data, &manifest); err != nil {
		return setupPayload{}, fmt.Errorf("decode manifest: %w", err)
	}

	payloadBytes, err := base64.StdEncoding.DecodeString(manifest.Payload)
	if err != nil {
		return setupPayload{}, fmt.Errorf("decode manifest payload: %w", err)
	}

	signature, err := base64.StdEncoding.DecodeString(manifest.Signature)
	if err != nil {
		return setupPayload{}, fmt.Errorf("decode manifest signature: %w", err)
	}

	if digest := sha256.Sum256(payloadBytes); !ecdsa.VerifyASN1(pub, digest[:], signature) {
		return setupPayload{}, errors.New("invalid setup manifest signature")
	}

	var payload setupPayload

	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		return setupPayload{}, fmt.Errorf("decode manifest payload JSON: %w", err)
	}

	if payload.Algorithm != setupAlgorithm {
		return setupPayload{}, fmt.Errorf("unsupported setup manifest algorithm %q", payload.Algorithm)
	}

	return payload, nil
}

// fetchSetupManifest downloads and verifies the signed manifest from the setup domain
func fetchSetupManifest(baseURL string, pub *ecdsa.PublicKey) (setupPayload, error) {
	res, err := setupClient.Get(fmt.Sprintf("%s/manifest.json", baseURL))
	if err != nil {
		return setupPayload{}, fmt.Errorf("get manifest from setup: %w", err)
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return setupPayload{}, fmt.Errorf("get manifest from setup: unexpected status %s", res.Status)
	}

	body, err := io.ReadAll(io.LimitReader(res.Body, maxManifestBytes+1))
	if err != nil {
		return setupPayload{}, fmt.Errorf("read setup manifest: %w", err)
	}

	if len(body) > maxManifestBytes {
		return setupPayload{}, fmt.Errorf("setup manifest response exceeds %d bytes", maxManifestBytes)
	}

	payload, err := verifySetupManifest(body, pub)
	if err != nil {
		return setupPayload{}, fmt.Errorf("verify setup manifest: %w", err)
	}

	return payload, nil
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

// installSetupEntry downloads one manifest entry's archive, verifies its size and hash, and extracts it
func installSetupEntry(baseURL, platform string, entry setupYear) error {
	version := entry.Version
	versionDir := versionPathStart + version

	// a finished install is never replaced; an unfinished one from an interrupted download is
	if versionInstalled(version) {
		return fmt.Errorf("client version %s is already installed", version)
	}

	res, err := setupClient.Get(fmt.Sprintf("%s/%s/%s/%s", baseURL, setupClientYear, platform, version))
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

	versionsDir := filepath.Dir(versionDir)

	if err := os.MkdirAll(versionsDir, 0o755); err != nil {
		return fmt.Errorf("create versions directory: %w", err)
	}

	removeLeftovers(setupLeftovers)

	archiveFile, err := os.CreateTemp(versionsDir, ".setup-archive-*")
	if err != nil {
		return fmt.Errorf("create temporary archive file: %w", err)
	}

	archivePath := archiveFile.Name()

	defer os.Remove(archivePath)

	archive := &limitReader{
		r: res.Body,
		remaining: maxSetupDownloadBytes,
		err: errSetupDownloadTooLarge,
	}
	hasher := sha3.New256()

	written, err := io.Copy(io.MultiWriter(archiveFile, hasher), archive)
	if err != nil {
		archiveFile.Close()

		if archive.exceeded {
			return fmt.Errorf("setup download exceeds %d bytes: %w", maxSetupDownloadBytes, errSetupDownloadTooLarge)
		}

		return fmt.Errorf("read setup archive: %w", err)
	}

	if written != entry.Size {
		archiveFile.Close()
		return fmt.Errorf("setup archive size %d does not match manifest size %d", written, entry.Size)
	}

	if hex.EncodeToString(hasher.Sum(nil)) != entry.Hash {
		archiveFile.Close()
		return errors.New("setup archive hash does not match manifest hash")
	}

	if _, err := archiveFile.Seek(0, io.SeekStart); err != nil {
		archiveFile.Close()
		return fmt.Errorf("rewind setup archive: %w", err)
	}

	gz, err := gzip.NewReader(archiveFile)
	if err != nil {
		archiveFile.Close()
		return fmt.Errorf("create gzip reader: %w", err)
	}

	defer gz.Close()
	defer archiveFile.Close()

	// extract next to the final location, then rename, so a failed download never leaves a directory that looks installed
	tempDir, err := os.MkdirTemp(versionsDir, filepath.Base(versionDir)+".tmp-")
	if err != nil {
		return fmt.Errorf("create temporary version directory: %w", err)
	}

	defer os.RemoveAll(tempDir)

	if err := extractVersion(gz, tempDir); err != nil {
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

// InstallSetup downloads and extracts a 2013 client version from the setup domain after checking it against the signed manifest
func InstallSetup(domain, version string) error {
	if err := checkVersion(version); err != nil {
		return err
	}

	baseURL, err := setupURL(domain)
	if err != nil {
		return err
	}

	platform, err := setupPlatformKey()
	if err != nil {
		return err
	}

	payload, err := fetchSetupManifest(baseURL, setupPublicKey)
	if err != nil {
		return err
	}

	entry, err := setupYearEntry(payload, setupClientYear, platform)
	if err != nil {
		return err
	}

	if entry.Version != version {
		return fmt.Errorf("setup manifest version %q does not match requested version %q", entry.Version, version)
	}

	return installSetupEntry(baseURL, platform, entry)
}

// LoadFromSetup returns the 2013 client version the signed setup manifest serves, installing it if it isn't here yet
func LoadFromSetup(domain string) (string, error) {
	baseURL, err := setupURL(domain)
	if err != nil {
		return "", err
	}

	platform, err := setupPlatformKey()
	if err != nil {
		return "", err
	}

	payload, err := fetchSetupManifest(baseURL, setupPublicKey)
	if err != nil {
		return "", err
	}

	entry, err := setupYearEntry(payload, setupClientYear, platform)
	if err != nil {
		return "", err
	}

	ver := entry.Version
	if !versionInstalled(ver) {
		Log(c.InPurple(fmt.Sprintf("Version %s not found, downloading from %s...", ver, domain)))
		return ver, installSetupEntry(baseURL, platform, entry)
	}

	Log(c.InGreen(fmt.Sprintf("Version %s already exists, skipping download", ver)))

	return ver, nil
}
