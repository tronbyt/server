package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"tronbyt-server/internal/data"
	"tronbyt-server/internal/firmware"

	"log/slog"

	"golang.org/x/mod/semver"

	"gorm.io/gorm"
)

// FirmwareReleaseInfo holds release metadata and notes.
type FirmwareReleaseInfo struct {
	TagName string `json:"tag_name"`
	Name    string `json:"name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
}

// FirmwareReleasesToList is the number of releases fetched from the GitHub API.
const FirmwareReleasesToList = 5

// FirmwareReleasesAtStartup is the number of releases downloaded at server start.
// The rest can be fetched on demand via the "update firmware" admin action.
const FirmwareReleasesAtStartup = 2

const firmwareAlphaReleaseTag = "alpha"

type githubFirmwareAsset struct {
	Name               string `json:"name"`
	URL                string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubFirmwareRelease struct {
	TagName    string                `json:"tag_name"`
	Name       string                `json:"name"`
	Body       string                `json:"body"`
	HTMLURL    string                `json:"html_url"`
	Draft      bool                  `json:"draft"`
	Prerelease bool                  `json:"prerelease"`
	Assets     []githubFirmwareAsset `json:"assets"`
}

func (s *Server) includeFirmwareAlpha() bool {
	return s.Config.FirmwareIncludeAlpha && s.Config.GitHubToken != ""
}

// draftFirmwareCacheIncomplete reports whether the draft (alpha) release directory
// is missing any firmware file the server expects from the current asset mapping.
// A single unrelated binary must not mark the cache complete when new device
// types are added to the mapping.
func draftFirmwareCacheIncomplete(releasesDir, tag string, mapping map[string]string) bool {
	if tag == "" || len(mapping) == 0 {
		return true
	}
	versionDir := filepath.Join(releasesDir, tag)
	for _, localName := range mapping {
		if localName == "" {
			continue
		}
		info, err := os.Stat(filepath.Join(versionDir, localName))
		if err != nil || info.IsDir() || info.Size() == 0 {
			return true
		}
	}
	return false
}

var firmwareVersionTagPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// validFirmwareVersionTag reports whether a release tag is safe to use as a
// firmware version directory name (semver or a short stable tag such as alpha).
func validFirmwareVersionTag(version string) bool {
	if semver.IsValid(version) {
		return true
	}
	return firmwareVersionTagPattern.MatchString(version)
}

// errInvalidFirmwareVersion is returned for versions that can't name a release directory.
var errInvalidFirmwareVersion = errors.New("invalid firmware version")

// openFirmwareRoot opens the firmware directory as an os.Root, creating it if needed.
func (s *Server) openFirmwareRoot() (*os.Root, error) {
	return openOrCreateRoot(filepath.Join(s.DataDir, "firmware"))
}

// openFirmwareReleaseRoot opens a downloaded release's directory as an os.Root.
// It returns fs.ErrNotExist when the version hasn't been downloaded.
func (s *Server) openFirmwareReleaseRoot(version string) (*os.Root, error) {
	if !validFirmwareVersionTag(version) {
		return nil, errInvalidFirmwareVersion
	}
	releasesRoot, err := os.OpenRoot(filepath.Join(s.DataDir, "firmware", "releases"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = releasesRoot.Close() }()
	return releasesRoot.OpenRoot(version)
}

// readFirmwareReleaseInfo reads the first usable cached release metadata file among names.
func (s *Server) readFirmwareReleaseInfo(version string, names ...string) *FirmwareReleaseInfo {
	root, err := s.openFirmwareReleaseRoot(version)
	if err != nil {
		return nil // not downloaded yet
	}
	defer func() { _ = root.Close() }()

	for _, name := range names {
		b, err := root.ReadFile(name)
		if err != nil {
			continue
		}
		var info FirmwareReleaseInfo
		if err := json.Unmarshal(b, &info); err == nil && (info.Body != "" || info.TagName != "") {
			return &info
		}
	}
	return nil
}

// writeFirmwareReleaseInfo caches release metadata under each of names, creating the release's directory if needed.
func (s *Server) writeFirmwareReleaseInfo(version string, info FirmwareReleaseInfo, names ...string) error {
	if !validFirmwareVersionTag(version) {
		return errInvalidFirmwareVersion
	}
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}

	root, err := openOrCreateRoot(filepath.Join(s.DataDir, "firmware", "releases"))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := root.MkdirAll(version, 0755); err != nil {
		return err
	}
	for _, name := range names {
		if err := root.WriteFile(path.Join(version, name), b, 0644); err != nil {
			return err
		}
	}
	return nil
}

func compareFirmwareVersionDesc(a, b string) int {
	aSemver := semver.IsValid(a)
	bSemver := semver.IsValid(b)
	if aSemver && bSemver {
		return semver.Compare(b, a)
	}
	if aSemver && !bSemver {
		return -1
	}
	if !aSemver && bSemver {
		return 1
	}
	return strings.Compare(b, a)
}

func (s *Server) githubAPIBaseURL() string {
	if s.githubAPIBase != "" {
		return strings.TrimRight(s.githubAPIBase, "/")
	}
	return "https://api.github.com"
}

// firmwareDownloadHTTPClient builds an HTTP client for release asset downloads.
// GitHub draft (and private) assets redirect off api.github.com; Go strips the
// Authorization header on cross-host redirects unless we re-attach it for
// github.com and githubusercontent.com.
func firmwareDownloadHTTPClient(token string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if token == "" {
				return nil
			}
			host := strings.ToLower(req.URL.Hostname())
			if host == "github.com" || strings.HasSuffix(host, "githubusercontent.com") {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			return nil
		},
	}
}

func parseOwnerRepo(repoURL string, defaultOwner, defaultRepo string) (string, string) {
	if repoURL == "" {
		return defaultOwner, defaultRepo
	}
	if strings.Contains(repoURL, "github.com/") {
		parts := strings.Split(strings.Split(repoURL, "github.com/")[1], "/")
		if len(parts) >= 2 {
			return parts[0], strings.TrimSuffix(parts[1], ".git")
		}
	}
	return defaultOwner, defaultRepo
}

func (s *Server) applyGithubFirmwareRelease(
	release githubFirmwareRelease,
	releasesDir, defaultRepo string,
	mapping map[string]string,
	client *http.Client,
	token string,
) bool {
	draftWithToken := release.Draft && token != ""
	if release.TagName == "" || !validFirmwareVersionTag(release.TagName) {
		if release.Draft {
			slog.Warn("Skipping draft release without a usable tag", "name", release.Name, "tag", release.TagName)
		}
		return true
	}

	versionDir := filepath.Join(releasesDir, release.TagName)
	if err := os.MkdirAll(versionDir, 0755); err != nil {
		slog.Error("Failed to create version dir", "version", release.TagName, "error", err)
		return false
	}

	info := FirmwareReleaseInfo{
		TagName: release.TagName,
		Name:    release.Name,
		Body:    release.Body,
		HTMLURL: release.HTMLURL,
	}
	if metaBytes, err := json.Marshal(info); err == nil {
		_ = os.WriteFile(filepath.Join(versionDir, "release.json"), metaBytes, 0644)
		_ = os.WriteFile(filepath.Join(versionDir, fmt.Sprintf("release-%s.json", defaultRepo)), metaBytes, 0644)
	}

	if release.Draft {
		slog.Info("Downloading draft firmware release", "tag", release.TagName, "name", release.Name)
	}

	complete := true
	for _, asset := range release.Assets {
		localName, ok := mapping[asset.Name]
		if !ok {
			continue
		}

		localPath := filepath.Join(versionDir, localName)
		if info, err := os.Stat(localPath); err == nil && info.Size() > 0 {
			continue // Already exists and is not empty
		}

		slog.Info("Downloading firmware asset", "version", release.TagName, "asset", asset.Name)

		downloadAsset := func(downloadURL string, useAPIEndpoint bool) bool {
			dReq, err := http.NewRequest(http.MethodGet, downloadURL, nil)
			if err != nil {
				slog.Error("Failed to create firmware download request", "asset", asset.Name, "error", err)
				return false
			}
			if useAPIEndpoint {
				dReq.Header.Set("Accept", "application/octet-stream")
				if token != "" {
					dReq.Header.Set("Authorization", "Bearer "+token)
				}
			}

			dResp, err := client.Do(dReq)
			if err != nil {
				slog.Error("Failed to download firmware asset", "asset", asset.Name, "error", err)
				return false
			}
			defer func() {
				if err := dResp.Body.Close(); err != nil {
					slog.Error("Failed to close response body", "asset", asset.Name, "error", err)
				}
			}()

			if dResp.StatusCode != http.StatusOK {
				slog.Error("Failed to download firmware asset", "asset", asset.Name, "status", dResp.StatusCode)
				return false
			}

			tempPath := localPath + ".tmp"
			outFile, err := os.Create(tempPath)
			if err != nil {
				slog.Error("Failed to create temp firmware file", "file", tempPath, "error", err)
				return false
			}

			if _, err := io.Copy(outFile, dResp.Body); err != nil {
				_ = outFile.Close()
				_ = os.Remove(tempPath)
				slog.Error("Failed to write firmware file", "file", localPath, "error", err)
				return false
			}
			if err := outFile.Close(); err != nil {
				_ = os.Remove(tempPath)
				slog.Error("Failed to close temp firmware file", "file", tempPath, "error", err)
				return false
			}

			content, err := os.ReadFile(tempPath)
			if err != nil {
				_ = os.Remove(tempPath)
				slog.Error("Failed to read temp firmware file", "file", tempPath, "error", err)
				return false
			}
			if !firmware.LooksLikeFirmware(content) {
				_ = os.Remove(tempPath)
				slog.Error("Downloaded content is not a firmware binary", "asset", asset.Name)
				return false
			}

			if err := os.Rename(tempPath, localPath); err != nil {
				slog.Error("Failed to rename firmware file", "from", tempPath, "to", localPath, "error", err)
				_ = os.Remove(tempPath)
				return false
			}
			return true
		}

		var downloaded bool
		if draftWithToken {
			downloaded = downloadAsset(asset.URL, true)
		} else {
			downloaded = downloadAsset(asset.BrowserDownloadURL, false)
			if !downloaded && token != "" {
				slog.Info("Retrying firmware download via API endpoint", "version", release.TagName, "asset", asset.Name)
				downloaded = downloadAsset(asset.URL, true)
			}
		}
		if !downloaded {
			complete = false
		}
	}
	return complete
}

func (s *Server) syncFirmwareDraftReleaseByTag(
	owner, repo, defaultRepo string,
	mapping map[string]string,
	client *http.Client,
	token, releasesDir string,
) {
	tag := firmwareAlphaReleaseTag
	if !validFirmwareVersionTag(tag) || !draftFirmwareCacheIncomplete(releasesDir, tag, mapping) {
		return
	}

	apiURL := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", s.githubAPIBaseURL(), owner, repo, url.PathEscape(tag))
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		slog.Warn("Failed to create draft firmware release request", "tag", tag, "error", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("Failed to fetch draft firmware release", "tag", tag, "error", err)
		return
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("Failed to close response body", "error", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		slog.Warn("Draft firmware release not available", "repo", repo, "tag", tag, "status", resp.StatusCode)
		return
	}

	var release githubFirmwareRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		slog.Warn("Failed to decode draft firmware release", "tag", tag, "error", err)
		return
	}
	s.applyGithubFirmwareRelease(release, releasesDir, defaultRepo, mapping, client, token)
}

// downloadReleasesFromRepo downloads assets for the most recent releases from a specified GitHub repository.
func (s *Server) downloadReleasesFromRepo(repoURL string, defaultOwner, defaultRepo string, etagKey string, mapping map[string]string, maxReleases int) error {
	owner, repo := parseOwnerRepo(repoURL, defaultOwner, defaultRepo)

	includeAlpha := s.includeFirmwareAlpha()

	// Each depth (startup and manual update) keeps its own ETag. Alpha sync
	// is part of the key so a 304 from a pass without alpha does not block a
	// later FIRMWARE_INCLUDE_ALPHA fetch over the same GitHub list.
	etagKey = fmt.Sprintf("%s_top%d_alpha%t", etagKey, maxReleases, includeAlpha)

	var storedETag string
	if val, err := s.getSetting(etagKey); err == nil {
		storedETag = val
	}

	listURL := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=5", s.githubAPIBaseURL(), owner, repo)

	req, err := http.NewRequest(http.MethodGet, listURL, nil)
	if err != nil {
		return err
	}

	if storedETag != "" {
		req.Header.Set("If-None-Match", storedETag)
	}

	token := s.Config.GitHubToken
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("Failed to close response body", "error", err)
		}
	}()

	downloadClient := firmwareDownloadHTTPClient(token, 30*time.Second)

	releasesDir := filepath.Join(s.DataDir, "firmware", "releases")
	if err := os.MkdirAll(releasesDir, 0755); err != nil {
		return err
	}

	if resp.StatusCode == http.StatusNotModified {
		slog.Info("Firmware releases not modified (ETag match)", "repo", repo)
		if includeAlpha && token != "" {
			s.syncFirmwareDraftReleaseByTag(owner, repo, defaultRepo, mapping, downloadClient, token, releasesDir)
		}
		return nil
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			if entries, err := os.ReadDir(releasesDir); err == nil && len(entries) > 0 {
				slog.Warn("GitHub API rate limit exceeded. Using cached firmware releases.", "repo", repo, "count", len(entries))
				if includeAlpha && token != "" {
					s.syncFirmwareDraftReleaseByTag(owner, repo, defaultRepo, mapping, downloadClient, token, releasesDir)
				}
				return nil
			}
		}
		return fmt.Errorf("GitHub API returned %d for %s/%s", resp.StatusCode, owner, repo)
	}

	var releases []githubFirmwareRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return err
	}

	// The ETag is saved only once every wanted file is on disk. Otherwise the
	// next check gets a 304 and never retries a download that failed.
	complete := true
	downloaded := 0
	for _, release := range releases {
		if release.Draft && !includeAlpha {
			continue
		}
		if release.TagName == "" || !validFirmwareVersionTag(release.TagName) {
			if release.Draft {
				slog.Warn("Skipping draft release without a usable tag", "name", release.Name, "repo", repo)
			}
			continue
		}
		if downloaded >= maxReleases {
			break
		}
		downloaded++
		if !s.applyGithubFirmwareRelease(release, releasesDir, defaultRepo, mapping, downloadClient, token) {
			complete = false
		}
	}

	if newETag := resp.Header.Get("ETag"); newETag != "" && complete {
		if err := s.setSetting(etagKey, newETag); err != nil {
			slog.Error("Failed to save firmware ETag setting", "key", etagKey, "error", err)
		}
	} else if !complete {
		slog.Warn("Some firmware downloads failed; they will be retried on the next check", "repo", repo)
	}

	if includeAlpha && token != "" {
		s.syncFirmwareDraftReleaseByTag(owner, repo, defaultRepo, mapping, downloadClient, token, releasesDir)
	}
	return nil
}

// pruneFirmwareReleases keeps each firmware file named in mapping in only the
// newest keep semver release directories that hold that file, so a device
// type keeps its newest binaries even when newer releases lack them. Once a
// directory holds none of the files in mapping, release-<defaultRepo>.json is
// removed from it, and the directory is removed if only release metadata is
// left. Directories with non-semver tags, such as alpha, are not touched.
func pruneFirmwareReleases(releasesDir, defaultRepo string, mapping map[string]string, keep int) {
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return
	}
	var versions []string
	for _, entry := range entries {
		if entry.IsDir() && semver.IsValid(entry.Name()) {
			versions = append(versions, entry.Name())
		}
	}
	slices.SortFunc(versions, compareFirmwareVersionDesc)

	kept := make(map[string]int, len(mapping))
	for _, version := range versions {
		versionDir := filepath.Join(releasesDir, version)
		holdsFirmware := false
		for _, name := range mapping {
			path := filepath.Join(versionDir, name)
			if _, err := os.Stat(path); err != nil {
				continue
			}
			if kept[name] < keep {
				kept[name]++
				holdsFirmware = true
				continue
			}
			slog.Info("Removing old firmware file", "version", version, "file", name)
			if err := os.Remove(path); err != nil {
				slog.Warn("Failed to remove old firmware file", "version", version, "file", name, "error", err)
				holdsFirmware = true
			}
		}
		if holdsFirmware {
			continue
		}

		if err := os.Remove(filepath.Join(versionDir, fmt.Sprintf("release-%s.json", defaultRepo))); err != nil && !os.IsNotExist(err) {
			slog.Warn("Failed to remove old firmware release metadata", "version", version, "repo", defaultRepo, "error", err)
		}
		rest, err := os.ReadDir(versionDir)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(rest, func(e os.DirEntry) bool {
			metadata, _ := filepath.Match("release*.json", e.Name())
			return !metadata
		}) {
			continue
		}
		slog.Info("Removing old firmware release", "version", version)
		if err := os.RemoveAll(versionDir); err != nil {
			slog.Warn("Failed to remove old firmware release directory", "version", version, "error", err)
		}
	}
}

// UpdateFirmwareBinaries downloads firmware binaries for the most recent
// maxReleases releases. Asset downloads use the public browser download URL,
// which does not count against the GitHub API rate limit; the API asset URL is
// only used as a fallback for private repositories.
// Each repository's firmware is then kept in only the newest
// [FirmwareReleasesToList] releases on disk.
func (s *Server) UpdateFirmwareBinaries(maxReleases int) error {
	s.firmwareUpdateMutex.Lock()
	defer s.firmwareUpdateMutex.Unlock()

	baseFirmwareDir := filepath.Join(s.DataDir, "firmware")
	releasesDir := filepath.Join(baseFirmwareDir, "releases")

	// Cleanup old custom firmware uploads
	if files, err := os.ReadDir(baseFirmwareDir); err == nil {
		for _, f := range files {
			if strings.HasPrefix(f.Name(), "custom_") {
				info, err := f.Info()
				if err != nil {
					slog.Warn("Failed to get file info for custom firmware", "file", f.Name(), "error", err)
					continue
				}
				// Cleanup files older than 24 hours
				if time.Since(info.ModTime()) > 24*time.Hour {
					if err := os.Remove(filepath.Join(baseFirmwareDir, f.Name())); err != nil {
						slog.Warn("Failed to delete old custom firmware", "file", f.Name(), "error", err)
					}
				}
			}
		}
	}

	// Mapping of asset names to local names for ESP32
	espMapping := map[string]string{
		// OTA firmware binaries (app only, flashable at 0x10000)
		"tidbyt-gen1_firmware.bin":               "tidbyt-gen1.bin",
		"tidbyt-gen1_swap_firmware.bin":          "tidbyt-gen1_swap.bin",
		"tidbyt-gen2_firmware.bin":               "tidbyt-gen2.bin",
		"pixoticker_firmware.bin":                "pixoticker.bin",
		"tronbyt-s3_firmware.bin":                "tronbyt-S3.bin",
		"tronbyt-s3-wide_firmware.bin":           "tronbyt-s3-wide.bin",
		"matrixportal-s3_firmware.bin":           "matrixportal-s3.bin",
		"matrixportal-s3-square_firmware.bin":    "matrixportal-s3-square.bin",
		"matrixportal-s3-wide_firmware.bin":      "matrixportal-s3-wide.bin",
		"matrixportal-s3-waveshare_firmware.bin": "matrixportal-s3-waveshare.bin",
		"waveshare-s3_firmware.bin":              "waveshare-s3.bin",
		"waveshare-s3-wide_firmware.bin":         "waveshare-s3-wide.bin",
		"niblet_firmware.bin":                    "niblet.bin",
		// Merged binaries (bootloader + partition + app, flashable at 0x0)
		"tidbyt-gen1_merged.bin":            "tidbyt-gen1_merged.bin",
		"tronbyt-s3_merged.bin":             "tronbyt-S3_merged.bin",
		"matrixportal-s3_merged.bin":        "matrixportal-s3_merged.bin",
		"matrixportal-s3-square_merged.bin": "matrixportal-s3-square_merged.bin",
		"matrixportal-s3-wide_merged.bin":   "matrixportal-s3-wide_merged.bin",
		"waveshare-s3_merged.bin":           "waveshare-s3_merged.bin",
		"waveshare-s3-wide_merged.bin":      "waveshare-s3-wide_merged.bin",
		"niblet_merged.bin":                 "niblet_merged.bin",
	}

	firmwareRepo := os.Getenv("FIRMWARE_REPO")
	var espErr error
	if firmwareRepo != "none" {
		espErr = s.downloadReleasesFromRepo(firmwareRepo, "tronbyt", "firmware-esp32", "firmware_releases_etag", espMapping, maxReleases)
		if espErr != nil {
			slog.Error("Failed to update ESP32 firmware binaries", "error", espErr)
		}
		pruneFirmwareReleases(releasesDir, "firmware-esp32", espMapping, FirmwareReleasesToList)
	}

	// Mapping of asset names to local names for Tronberry (Raspberry Pi)
	tronberryMapping := map[string]string{
		"tronberry": "tronberry",
	}

	tronberryRepo := os.Getenv("TRONBERRY_REPO")
	var tbErr error
	if tronberryRepo != "none" {
		tbErr = s.downloadReleasesFromRepo(tronberryRepo, "tronbyt", "tronberry", "tronberry_releases_etag", tronberryMapping, maxReleases)
		if tbErr != nil {
			slog.Error("Failed to update Tronberry firmware binaries", "error", tbErr)
		}
		pruneFirmwareReleases(releasesDir, "tronberry", tronberryMapping, FirmwareReleasesToList)
	}

	if espErr != nil && tbErr != nil {
		return fmt.Errorf("failed to update firmware binaries: esp32: %v; tronberry: %v", espErr, tbErr)
	}
	if espErr != nil && tronberryRepo == "none" {
		return espErr
	}
	if tbErr != nil && firmwareRepo == "none" {
		return tbErr
	}

	return nil
}

func (s *Server) GetAvailableFirmwareVersions() []string {
	releasesDir := filepath.Join(s.DataDir, "firmware", "releases")
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return nil
	}

	var versions []string
	for _, entry := range entries {
		if entry.IsDir() {
			versions = append(versions, entry.Name())
		}
	}

	slices.SortFunc(versions, func(a, b string) int {
		return compareFirmwareVersionDesc(a, b)
	})

	return versions
}

// GetAvailableFirmwareVersionsForDevice returns all available firmware versions
// that include a binary suitable for the given device.
func (s *Server) GetAvailableFirmwareVersionsForDevice(device *data.Device) []string {
	if device == nil {
		return s.GetAvailableFirmwareVersions()
	}

	binName := device.Type.FirmwareFilename(device.SwapColors)
	if binName == "" {
		return nil
	}

	releasesDir := filepath.Join(s.DataDir, "firmware", "releases")
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return nil
	}

	var versions []string
	for _, entry := range entries {
		if entry.IsDir() {
			binPath := filepath.Join(releasesDir, entry.Name(), binName)
			if info, err := os.Stat(binPath); err == nil && info.Size() > 0 {
				versions = append(versions, entry.Name())
			}
		}
	}

	slices.SortFunc(versions, func(a, b string) int {
		return compareFirmwareVersionDesc(a, b)
	})

	return versions
}

// GetLatestFirmwareVersionForDevice returns the latest stable semver firmware
// version for the given device. Non-semver tags (e.g. draft alpha builds) are
// omitted so they never become the default flash/OTA selection.
func (s *Server) GetLatestFirmwareVersionForDevice(device *data.Device) string {
	for _, v := range s.GetAvailableFirmwareVersionsForDevice(device) {
		if semver.IsValid(v) {
			return v
		}
	}
	return ""
}

// FirmwareUpdateForDevice returns the newest firmware version this server has
// for device when it is newer than the version the device last reported, or
// "" when the device is up to date, its version is unknown, or it takes
// neither Tronbyt firmware nor Tronberry.
func (s *Server) FirmwareUpdateForDevice(device *data.Device) string {
	current := installedFirmwareVersion(device)
	if current == "" {
		return ""
	}
	latest := s.GetLatestFirmwareVersionForDevice(device)
	if !semver.IsValid(latest) || semver.Compare(latest, current) <= 0 {
		return ""
	}
	return latest
}

// FirmwareUpToDateForDevice reports whether device last reported the newest
// firmware version this server has, or a newer one. It is false when the
// device's version is unknown or the server has no firmware for it.
func (s *Server) FirmwareUpToDateForDevice(device *data.Device) bool {
	current := installedFirmwareVersion(device)
	if current == "" {
		return false
	}
	latest := s.GetLatestFirmwareVersionForDevice(device)
	return semver.IsValid(latest) && semver.Compare(current, latest) >= 0
}

// installedFirmwareVersion returns the firmware version device last reported,
// with a "v" prefix to match release tags, or "" when it is unknown, not a
// semantic version, or the device takes neither Tronbyt firmware nor
// Tronberry (Raspberry Pi).
func installedFirmwareVersion(device *data.Device) string {
	if device == nil || (!device.Type.SupportsFirmware() && !device.Type.IsRaspberryPi()) {
		return ""
	}
	current := device.Info.FirmwareVersion
	if current != "" && !strings.HasPrefix(current, "v") {
		current = "v" + current
	}
	if !semver.IsValid(current) {
		return ""
	}
	return current
}

// isTronberryDevice reports whether the device is a Raspberry Pi or Tronberry device.
func isTronberryDevice(device *data.Device) bool {
	if device == nil {
		return false
	}
	return device.Type == data.DeviceRaspberryPi ||
		device.Type == data.DeviceRaspberryPiWide ||
		device.Type == data.DeviceRaspberryPiSquare ||
		strings.EqualFold(device.Info.FirmwareType, "Tronberry")
}

// GetFirmwareReleaseInfo returns metadata and release notes for a firmware release version.
// It checks local cache (release.json) first, then queries the GitHub API if needed.
func (s *Server) GetFirmwareReleaseInfo(version string) (*FirmwareReleaseInfo, error) {
	return s.GetFirmwareReleaseInfoForDevice(nil, version)
}

// GetFirmwareReleaseInfoForDevice returns device-aware metadata and release notes for a firmware release version.
func (s *Server) GetFirmwareReleaseInfoForDevice(device *data.Device, version string) (*FirmwareReleaseInfo, error) {
	if version == "" {
		return nil, errors.New("empty version")
	}
	cleanVersion := filepath.Base(version)
	if !validFirmwareVersionTag(cleanVersion) || cleanVersion != version || strings.ContainsAny(version, `/\`) {
		return nil, errors.New("invalid version")
	}

	isTronberry := isTronberryDevice(device)
	targetRepo := "firmware-esp32"
	if isTronberry {
		targetRepo = "tronberry"
	}

	// 1. Check local repo-specific release file, then fallback to release.json
	if info := s.readFirmwareReleaseInfo(cleanVersion, fmt.Sprintf("release-%s.json", targetRepo), "release.json"); info != nil {
		return info, nil
	}

	// 2. Fetch from GitHub API (try device-specific repo first)
	firmwareRepo := os.Getenv("FIRMWARE_REPO")
	owner, repo := parseOwnerRepo(firmwareRepo, "tronbyt", "firmware-esp32")

	tronberryRepo := os.Getenv("TRONBERRY_REPO")
	tbOwner, tbRepo := parseOwnerRepo(tronberryRepo, "tronbyt", "tronberry")

	fetchRelease := func(o, r string) *FirmwareReleaseInfo {
		apiURL := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", s.githubAPIBaseURL(), o, r, url.PathEscape(cleanVersion))
		req, err := http.NewRequest(http.MethodGet, apiURL, nil)
		if err != nil {
			return nil
		}
		if s.Config.GitHubToken != "" {
			req.Header.Set("Authorization", "Bearer "+s.Config.GitHubToken)
		}
		client := &http.Client{Timeout: 10 * time.Second}
		resp, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				slog.Error("Failed to close response body", "error", err)
			}
		}()

		if resp.StatusCode == http.StatusOK {
			var info FirmwareReleaseInfo
			if err := json.NewDecoder(resp.Body).Decode(&info); err == nil {
				if err := s.writeFirmwareReleaseInfo(cleanVersion, info, fmt.Sprintf("release-%s.json", r), "release.json"); err != nil {
					slog.Warn("Failed to cache firmware release info", "version", cleanVersion, "error", err)
				}
				return &info
			}
		}
		return nil
	}

	if isTronberry {
		if info := fetchRelease(tbOwner, tbRepo); info != nil {
			return info, nil
		}
		if info := fetchRelease(owner, repo); info != nil {
			return info, nil
		}
	} else {
		if info := fetchRelease(owner, repo); info != nil {
			return info, nil
		}
		if info := fetchRelease(tbOwner, tbRepo); info != nil {
			return info, nil
		}
	}

	fallbackOwner, fallbackRepo := owner, repo
	if isTronberry {
		fallbackOwner, fallbackRepo = tbOwner, tbRepo
	} else {
		relDir := filepath.Join(s.DataDir, "firmware", "releases", version)
		if _, err := os.Stat(filepath.Join(relDir, data.DeviceRaspberryPi.FirmwareFilename(false))); err == nil {
			if _, espErr := os.Stat(filepath.Join(relDir, data.DeviceTidbytGen1.FirmwareFilename(false))); os.IsNotExist(espErr) {
				fallbackOwner, fallbackRepo = tbOwner, tbRepo
			}
		}
	}

	return &FirmwareReleaseInfo{
		TagName: version,
		HTMLURL: fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", fallbackOwner, fallbackRepo, version),
	}, nil
}

// GetAllAvailableFirmwareReleaseNotesForDevice retrieves cached release notes for all currently available firmware versions for a specific device.
func (s *Server) GetAllAvailableFirmwareReleaseNotesForDevice(device *data.Device) map[string]FirmwareReleaseInfo {
	versions := s.GetAvailableFirmwareVersions()
	notes := make(map[string]FirmwareReleaseInfo)
	targetRepo := "firmware-esp32"
	if isTronberryDevice(device) {
		targetRepo = "tronberry"
	}

	for _, v := range versions {
		repoPath := filepath.Join(s.DataDir, "firmware", "releases", v, fmt.Sprintf("release-%s.json", targetRepo))
		if data, err := os.ReadFile(repoPath); err == nil {
			var info FirmwareReleaseInfo
			if err := json.Unmarshal(data, &info); err == nil && (info.Body != "" || info.TagName != "") {
				notes[v] = info
				continue
			}
		}
		releasePath := filepath.Join(s.DataDir, "firmware", "releases", v, "release.json")
		if data, err := os.ReadFile(releasePath); err == nil {
			var info FirmwareReleaseInfo
			if err := json.Unmarshal(data, &info); err == nil && (info.Body != "" || info.TagName != "") {
				notes[v] = info
			}
		}
	}
	return notes
}

// GetAllAvailableFirmwareReleaseNotes retrieves cached release notes for all currently available firmware versions.
func (s *Server) GetAllAvailableFirmwareReleaseNotes() map[string]FirmwareReleaseInfo {
	return s.GetAllAvailableFirmwareReleaseNotesForDevice(nil)
}

// handleFirmwareReleaseNotes serves JSON release notes for a specified firmware version.
func (s *Server) handleFirmwareReleaseNotes(w http.ResponseWriter, r *http.Request) {
	version := r.URL.Query().Get("version")
	if version == "" {
		http.Error(w, "version parameter required", http.StatusBadRequest)
		return
	}
	cleanVersion := filepath.Base(version)
	if !validFirmwareVersionTag(cleanVersion) || cleanVersion != version || strings.ContainsAny(version, `/\`) {
		http.Error(w, "invalid version parameter", http.StatusBadRequest)
		return
	}

	device := GetDevice(r)
	info, err := s.GetFirmwareReleaseInfoForDevice(device, cleanVersion)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// handleFirmwareGenerateGet renders the firmware generation and flashing view for a device.
func (s *Server) handleFirmwareGenerateGet(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	// Check firmware availability
	// Default to latest
	version := s.GetLatestFirmwareVersionForDevice(device)
	binsAvailable := false

	if version != "" {
		firmwareDir := filepath.Join(s.DataDir, "firmware", "releases", version)
		if _, err := os.Stat(firmwareDir); err == nil {
			binsAvailable = true
		}
	}

	localizer := s.getLocalizer(r)
	// Check if URL contains localhost
	imgURL := device.ImgURL
	var urlWarning string
	if strings.Contains(imgURL, "localhost") || strings.Contains(imgURL, "127.0.0.1") {
		urlWarning = "localhost"
	}

	firmwareRepoURL := os.Getenv("FIRMWARE_REPO")
	defaultOwner, defaultRepo := "tronbyt", "firmware-esp32"
	if device != nil && device.Type.IsRaspberryPi() {
		firmwareRepoURL = os.Getenv("TRONBERRY_REPO")
		defaultOwner, defaultRepo = "tronbyt", "tronberry"
	}
	owner, repo := parseOwnerRepo(firmwareRepoURL, defaultOwner, defaultRepo)
	releasesURL := fmt.Sprintf("https://github.com/%s/%s/releases", owner, repo)

	s.renderTemplate(w, r, "firmware", TemplateData{
		User:                       user,
		Device:                     device,
		FirmwareBinsAvailable:      binsAvailable,
		FirmwareVersion:            version,
		FirmwareReleasesURL:        releasesURL,
		AvailableFirmwareVersions:  s.GetAvailableFirmwareVersionsForDevice(device),
		FirmwareReleases:           s.GetAllAvailableFirmwareReleaseNotesForDevice(device),
		DeviceTypeChoices:          s.getDeviceTypeChoices(localizer),
		Localizer:                  localizer,
		URLWarning:                 urlWarning,
		FirmwareVersionSelectID:    "ota_firmware_version_select",
		CustomFirmwareFileInputID:  "ota_custom_firmware_file",
		FirmwareOTAFormID:          "device_firmware_ota_form",
		ShowOTAReleaseNotes:        true,
		FirmwareReleaseNotesPrefix: "ota_",
		FirmwareOTAFullSection:     true,
		FirmwareInstalledVersion:   installedFirmwareVersion(device),
		FirmwareUpToDate:           s.FirmwareUpToDateForDevice(device),
		FirmwareUpdateVersion:      s.FirmwareUpdateForDevice(device),
	})
}

// handleFirmwareGeneratePost handles building and downloading customized firmware binaries.
func (s *Server) handleFirmwareGeneratePost(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	ssid := r.FormValue("wifi_ap")
	password := r.FormValue("wifi_password")
	imgURL := r.FormValue("img_url")
	swapColors := r.FormValue("swap_colors") == "on"
	otaOnly := r.FormValue("ota_only") == "on"
	version := r.FormValue("version")

	if ssid == "" || password == "" || imgURL == "" {
		http.Error(w, "Missing fields", http.StatusBadRequest)
		return
	}

	if version == "" {
		version = s.GetLatestFirmwareVersionForDevice(device) // Default to latest
	}

	if version == "" {
		http.Error(w, "No firmware versions available", http.StatusInternalServerError)
		return
	}

	releaseRoot, err := s.openFirmwareReleaseRoot(version)
	if errors.Is(err, errInvalidFirmwareVersion) {
		http.Error(w, "Invalid version", http.StatusBadRequest)
		return
	}

	var binData []byte
	var filename string

	if err == nil {
		defer func() { _ = releaseRoot.Close() }()

		if otaOnly {
			binData, err = firmware.Generate(releaseRoot, device.Type, ssid, password, imgURL, swapColors)
			filename = fmt.Sprintf("%s-firmware.bin", device.Name)
		} else {
			binData, err = firmware.GenerateMerged(releaseRoot, device.Type, ssid, password, imgURL, swapColors)
			filename = fmt.Sprintf("%s-merged.bin", device.Name)
		}
	}

	if err != nil {
		// A release only carries binaries for the device types that existed
		// when it was built, so a newer device type on an older cached release
		// has nothing to flash. That is a missing asset, not a server fault.
		if errors.Is(err, fs.ErrNotExist) {
			slog.Warn("No firmware binary for device type",
				"device_type", device.Type.Slug(), "version", version, "error", err)
			http.Error(w, fmt.Sprintf(
				"No %s firmware in this release. Pick another version, or refresh the firmware binaries from the Admin page.",
				device.Type.String()), http.StatusNotFound)
			return
		}
		slog.Error("Failed to generate firmware",
			"device_type", device.Type.Slug(), "version", version, "error", err)
		http.Error(w, "Failed to generate firmware", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", filename))
	if _, err := w.Write(binData); err != nil {
		slog.Error("Failed to write firmware data to response", "error", err)
	}
}

// otaBaseURL returns the base URL the device should download firmwarePath
// (such as "/static/firmware/releases/v1.7.5/tidbyt-gen2.bin") from.
//
// The browser may reach the server at an address the device can't use (such
// as localhost, an https proxy with a certificate the device can't verify, or
// a VPN name), so the address the device uses comes first: the URL it reports,
// then its configured URL. If that is plain http but the browser is on https
// at a host name the device can reach (the same name, or one that resolves to
// the device's IP when the device connects by address), with a publicly trusted
// certificate, the browser's address is used instead, so the firmware is
// downloaded over https wherever the device can verify it. A VPN-only or other
// name the device cannot resolve is not used when the device uses a LAN address.
// The browser's address is also the last resort when the device has no usable
// URL.
func (s *Server) otaBaseURL(r *http.Request, device *data.Device, firmwarePath string) string {
	deviceBase := ""
	if device.Info.ImageURL != nil {
		deviceBase = deviceURLBase(*device.Info.ImageURL)
	}
	if deviceBase == "" {
		deviceBase = deviceURLBase(device.ImgURL)
	}
	if strings.HasPrefix(deviceBase, "https://") {
		return deviceBase
	}

	browserBase := strings.TrimRight(s.GetBaseURL(r), "/")
	if deviceBase == "" {
		return browserBase
	}
	if strings.HasPrefix(browserBase, "https://") && s.otaHostsCompatible(r.Context(), browserBase, deviceBase) &&
		s.firmwareURLTrusted(r.Context(), browserBase+firmwarePath) {
		return browserBase
	}
	return deviceBase
}

// sameHostname reports whether two base URLs have the same host name, ignoring
// scheme and port.
func sameHostname(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Hostname() == "" {
		return false
	}
	return strings.EqualFold(ua.Hostname(), ub.Hostname())
}

// otaHostsCompatible reports whether the device can reach the browser's host
// for firmware download: the host names match, or the device uses an IP address
// and the browser's host name resolves to that IP (such as sslip.io for a
// public IP).
func (s *Server) otaHostsCompatible(ctx context.Context, browserBase, deviceBase string) bool {
	if sameHostname(browserBase, deviceBase) {
		return true
	}
	deviceHost := baseURLHostname(deviceBase)
	if deviceHost == "" {
		return false
	}
	deviceIP := net.ParseIP(deviceHost)
	if deviceIP == nil {
		return false
	}
	browserHost := baseURLHostname(browserBase)
	if browserHost == "" {
		return false
	}
	lookup := s.otaHostLookup
	if lookup == nil {
		lookup = defaultOTAHostLookup
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := lookup(ctx, browserHost)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		if ip.Equal(deviceIP) {
			return true
		}
	}
	return false
}

func baseURLHostname(base string) string {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

func defaultOTAHostLookup(ctx context.Context, host string) ([]net.IP, error) {
	var resolver net.Resolver
	return resolver.LookupIP(ctx, "ip", host)
}

// firmwareURLTrusted reports whether fileURL can be fetched over https with a
// certificate from a public certificate authority, which the device firmware
// can verify too (it uses a bundle of common root certificates).
func (s *Server) firmwareURLTrusted(ctx context.Context, fileURL string) bool {
	client := http.Client{Timeout: 5 * time.Second}
	if s.otaCheckClient != nil {
		client = *s.otaCheckClient
	}
	// A redirect could lead somewhere the device can't follow; don't trust it.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, fileURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		slog.Info("Not using the browser's https address for OTA", "url", fileURL, "error", err)
		return false
	}
	if err := resp.Body.Close(); err != nil {
		slog.Debug("Failed to close OTA check response body", "error", err)
	}
	if resp.StatusCode != http.StatusOK {
		slog.Info("Not using the browser's https address for OTA", "url", fileURL, "status", resp.StatusCode)
		return false
	}
	return true
}

// handleTriggerOTA stages an over-the-air update for a device and triggers an immediate reboot/poll.
func (s *Server) handleTriggerOTA(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	var updateURL string

	// Check if a file was uploaded
	if err := r.ParseMultipartForm(32 << 20); err == nil { // 32 MB max memory
		file, _, err := r.FormFile("firmware_file")
		if err == nil {
			defer func() {
				if err := file.Close(); err != nil {
					slog.Error("Failed to close uploaded firmware file", "error", err)
				}
			}()

			// Save to temp file in firmware dir
			root, err := s.openFirmwareRoot()
			if err != nil {
				slog.Error("Failed to open firmware dir", "error", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			defer func() { _ = root.Close() }()

			// Use a random filename to avoid conflicts and caching
			randomStr, err := generateSecureToken(8)
			if err != nil {
				slog.Error("Failed to generate secure token for firmware filename", "error", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			tempFilename := fmt.Sprintf("custom_%s_%s.bin", device.ID, randomStr)

			out, err := root.Create(tempFilename)
			if err != nil {
				slog.Error("Failed to create temp firmware file", "error", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			defer func() {
				if err := out.Close(); err != nil {
					slog.Error("Failed to close temp firmware file", "error", err)
				}
			}()

			if _, err := io.Copy(out, file); err != nil {
				slog.Error("Failed to save uploaded firmware", "error", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}

			firmwarePath := "/static/firmware/" + url.PathEscape(tempFilename)
			updateURL = s.otaBaseURL(r, device, firmwarePath) + firmwarePath
			slog.Info("Custom firmware uploaded", "device", device.ID, "url", updateURL)
		}
	}

	if updateURL == "" {
		version := r.FormValue("version")
		if version == "" {
			version = s.GetLatestFirmwareVersionForDevice(device) // Default to latest for this device
		}

		if version == "" {
			s.flashAndRedirect(w, r, "No firmware available.", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
			return
		}

		binName := device.Type.FirmwareFilename(device.SwapColors)
		if binName == "" {
			s.flashAndRedirect(w, r, "OTA not supported for this device type", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
			return
		}

		// Check if file exists in the versioned directory
		releaseRoot, err := s.openFirmwareReleaseRoot(version)
		if errors.Is(err, errInvalidFirmwareVersion) {
			s.flashAndRedirect(w, r, "Invalid firmware version.", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
			return
		}
		if err == nil {
			defer func() { _ = releaseRoot.Close() }()
			_, err = releaseRoot.Stat(binName)
		}
		if err != nil {
			slog.Warn("Firmware binary not available", "version", version, "file", binName, "error", err)
			s.flashAndRedirect(w, r, fmt.Sprintf("Firmware binary not found for version %s.", version), fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
			return
		}

		// Construct URL
		// We need to serve this file via HTTP.
		// Existing /static/firmware/ maps to DataDir/firmware.
		// So we can access it via /static/firmware/releases/<version>/<binName>
		urlPath := fmt.Sprintf("/static/firmware/releases/%s/%s", url.PathEscape(version), url.PathEscape(binName))
		updateURL = s.otaBaseURL(r, device, urlPath) + urlPath
	}

	if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(r.Context(), "pending_update_url", updateURL); err != nil {
		slog.Error("Failed to save pending update", "error", err)
		s.flashAndRedirect(w, r, "Internal Error", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
		return
	}
	device.PendingUpdateURL = updateURL

	// Notify Device (to wake up WS loop)
	payload := map[string]string{"ota_url": updateURL}
	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		slog.Error("Failed to marshal OTA payload", "error", err)
		s.flashAndRedirect(w, r, "Internal Error", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
		return
	}
	s.Broadcaster.Notify(device.ID, DeviceCommandMessage{Payload: jsonPayload})

	s.flashAndRedirect(w, r, "OTA Update queued. Device should update shortly.", fmt.Sprintf("/devices/%s/update", device.ID), http.StatusSeeOther)
}

func (s *Server) GetLatestFirmwareVersion() string {
	for _, v := range s.GetAvailableFirmwareVersions() {
		if semver.IsValid(v) {
			return v
		}
	}
	return ""
}

const (
	defaultOTAAPICooldown       = 5 * time.Minute
	maxAPIReleaseNotesBodyBytes = 16384
)

// validAPIFirmwareVersion reports whether version is a canonical-style semver tag
// safe to use on the REST API (rejects non-semver tags like "alpha", build metadata,
// path separators, and traversal sequences).
func validAPIFirmwareVersion(version string) bool {
	if version == "" || len(version) > 64 {
		return false
	}
	if strings.Contains(version, "..") || strings.ContainsAny(version, `/\`) {
		return false
	}
	return semver.IsValid(version) && firmwareVersionTagPattern.MatchString(version)
}

// latestStableAPIFirmwareVersionForDevice returns the newest stable, API-eligible
// semver firmware version cached for device. Prereleases and API-ineligible tags
// (such as semver build metadata or draft tags) are skipped so they never displace
// an eligible stable release as the API default.
func (s *Server) latestStableAPIFirmwareVersionForDevice(device *data.Device) string {
	for _, v := range s.GetAvailableFirmwareVersionsForDevice(device) {
		if validAPIFirmwareVersion(v) && semver.Prerelease(v) == "" {
			return v
		}
	}
	return ""
}

// latestBetaAPIFirmwareVersionForDevice returns the newest API-eligible semver
// prerelease firmware version cached for device that is strictly newer than
// latestStable (or "" if none exists).
func (s *Server) latestBetaAPIFirmwareVersionForDevice(device *data.Device, latestStable string) string {
	for _, v := range s.GetAvailableFirmwareVersionsForDevice(device) {
		if !validAPIFirmwareVersion(v) || semver.Prerelease(v) == "" {
			continue
		}
		if latestStable != "" && semver.Compare(v, latestStable) <= 0 {
			return ""
		}
		return v
	}
	return ""
}

// safeHTTPSURL returns raw unchanged if it is a valid https:// URL with a host and no
// embedded user credentials, or "" otherwise.
func safeHTTPSURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return raw
}

// truncateUTF8 trims s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

// deviceTrustedOTABaseURL resolves the OTA download base URL strictly from the device's
// stored URL (Info.ImageURL, falling back to ImgURL). It never trusts HTTP request headers.
func deviceTrustedOTABaseURL(device *data.Device) (string, bool) {
	if device == nil {
		return "", false
	}
	candidates := make([]string, 0, 2)
	if device.Info.ImageURL != nil {
		candidates = append(candidates, *device.Info.ImageURL)
	}
	candidates = append(candidates, device.ImgURL)

	for _, raw := range candidates {
		base := deviceURLBase(raw)
		if base == "" {
			continue
		}
		u, err := url.Parse(base)
		if err != nil || u.Hostname() == "" || u.User != nil {
			continue
		}
		return base, true
	}
	return "", false
}

// deviceHasFirmwareBinary verifies via os.Root that a non-empty regular binary for device
// exists in the local release cache for version.
func (s *Server) deviceHasFirmwareBinary(device *data.Device, version string) (string, bool) {
	if device == nil || !validAPIFirmwareVersion(version) {
		return "", false
	}
	binName := device.Type.FirmwareFilename(device.SwapColors)
	if binName == "" {
		return "", false
	}
	releaseRoot, err := s.openFirmwareReleaseRoot(version)
	if err != nil {
		return "", false
	}
	defer func() { _ = releaseRoot.Close() }()

	stat, err := releaseRoot.Stat(binName)
	if err != nil || stat.IsDir() || stat.Size() == 0 {
		return "", false
	}
	return binName, true
}

// readCachedFirmwareReleaseInfoForDevice reads release metadata strictly from local cache
// with zero outbound network requests.
func (s *Server) readCachedFirmwareReleaseInfoForDevice(device *data.Device, version string) *FirmwareReleaseInfo {
	if !validAPIFirmwareVersion(version) {
		return nil
	}
	targetRepo := "firmware-esp32"
	if isTronberryDevice(device) {
		targetRepo = "tronberry"
	}
	return s.readFirmwareReleaseInfo(version, fmt.Sprintf("release-%s.json", targetRepo), "release.json")
}

// firmwareReleaseURLForDevice returns a validated https:// release URL for version from
// local cache (falling back to the configured GitHub release tag URL without network I/O).
func (s *Server) firmwareReleaseURLForDevice(device *data.Device, version string) string {
	if !validAPIFirmwareVersion(version) {
		return ""
	}
	if info := s.readCachedFirmwareReleaseInfoForDevice(device, version); info != nil {
		if safe := safeHTTPSURL(info.HTMLURL); safe != "" {
			return safe
		}
		// Cache explicitly contained an unsafe URL; do not fall through to it.
		if strings.TrimSpace(info.HTMLURL) != "" {
			return ""
		}
	}
	repoURL := os.Getenv("FIRMWARE_REPO")
	defaultOwner, defaultRepo := "tronbyt", "firmware-esp32"
	if isTronberryDevice(device) {
		repoURL = os.Getenv("TRONBERRY_REPO")
		defaultOwner, defaultRepo = "tronbyt", "tronberry"
	}
	if repoURL == "none" {
		return ""
	}
	owner, repo := parseOwnerRepo(repoURL, defaultOwner, defaultRepo)
	return safeHTTPSURL(fmt.Sprintf("https://github.com/%s/%s/releases/tag/%s", owner, repo, url.PathEscape(version)))
}

func (s *Server) otaAPICooldownDuration() time.Duration {
	if s.otaAPICooldown > 0 {
		return s.otaAPICooldown
	}
	return defaultOTAAPICooldown
}

func (s *Server) reserveOTAAPICooldown(deviceID string, now time.Time) (prev time.Time, hadPrev bool, retryAfter time.Duration) {
	s.otaAPICooldownMu.Lock()
	defer s.otaAPICooldownMu.Unlock()
	if s.otaAPILastTriggered == nil {
		s.otaAPILastTriggered = make(map[string]time.Time)
	}
	if last, exists := s.otaAPILastTriggered[deviceID]; exists {
		cooldown := s.otaAPICooldownDuration()
		if elapsed := now.Sub(last); elapsed < cooldown {
			return last, true, cooldown - elapsed
		}
		prev, hadPrev = last, true
	}
	s.otaAPILastTriggered[deviceID] = now
	return prev, hadPrev, 0
}

func (s *Server) rollbackOTAAPICooldown(deviceID string, reservedAt, prev time.Time, hadPrev bool) {
	s.otaAPICooldownMu.Lock()
	defer s.otaAPICooldownMu.Unlock()
	cur, exists := s.otaAPILastTriggered[deviceID]
	if !exists || !cur.Equal(reservedAt) {
		return
	}
	if hadPrev {
		s.otaAPILastTriggered[deviceID] = prev
	} else {
		delete(s.otaAPILastTriggered, deviceID)
	}
}

// stagePendingOTA atomically sets pending_update_url when no OTA is currently pending
// and wakes any connected WebSocket client.
func (s *Server) stagePendingOTA(ctx context.Context, device *data.Device, updateURL string) (alreadyPending bool, err error) {
	jsonPayload, err := json.Marshal(map[string]string{"ota_url": updateURL})
	if err != nil {
		return false, err
	}

	rows, err := gorm.G[data.Device](s.DB).
		Where("id = ? AND (pending_update_url = '' OR pending_update_url IS NULL)", device.ID).
		Update(ctx, "pending_update_url", updateURL)
	if err != nil {
		return false, err
	}
	if rows == 0 {
		return true, nil
	}

	device.PendingUpdateURL = updateURL
	s.Broadcaster.Notify(device.ID, DeviceCommandMessage{Payload: jsonPayload})
	return false, nil
}
