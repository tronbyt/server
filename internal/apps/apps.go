package apps

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"log/slog"

	"gopkg.in/yaml.v3"
)

// Manifest reflects the structure of manifest.yaml for system apps.
type Manifest struct {
	ID                  string   `yaml:"id"`
	Name                string   `yaml:"name"`
	Summary             string   `yaml:"summary"`
	Desc                string   `yaml:"desc"`
	Author              string   `yaml:"author"`
	FileName            string   `yaml:"fileName"`
	PackageName         string   `yaml:"packageName"`
	RecommendedInterval int      `yaml:"recommendedInterval"`
	Supports2x          bool     `yaml:"supports2x"`
	Supports64x64       bool     `yaml:"supports64x64"`
	Broken              bool     `yaml:"broken"`
	BrokenReason        string   `yaml:"brokenReason"`
	Category            string   `yaml:"category"`
	Tags                []string `yaml:"tags"`
	Published           string   `yaml:"published"`
	Updated             string   `yaml:"updated"`
	Provider            string   `yaml:"provider"`
}

type AppMetadata struct {
	Manifest

	// Fields populated by logic
	InstallCount  *int64 // nil when no count is known
	Path          string
	IsInstalled   bool
	Date          string
	Preview       string
	Preview2x     string
	PreviewSquare string
}

func ListSystemApps(dataDir string) ([]AppMetadata, error) {
	var apps []AppMetadata
	var err error

	// Always scan the directory
	apps, err = scanSystemApps(dataDir)
	if err != nil {
		return nil, err
	}

	if len(apps) == 0 {
		return apps, nil
	}

	appsRoot, err := os.OpenRoot(filepath.Join(dataDir, "system-apps", "apps"))
	if err != nil {
		return nil, fmt.Errorf("failed to open system apps dir: %w", err)
	}
	defer func() { _ = appsRoot.Close() }()

	// Now, for each app, try to read from its manifest.yaml (overrides or supplements)
	for i := range apps {
		dirName := apps[i].ID // Capture directory name (initially set to ID)
		appDir := filepath.Join(dataDir, "system-apps", "apps", dirName)

		apps[i].RecommendedInterval = 10
		loadManifest(appsRoot, path.Join(dirName, "manifest.yaml"), &apps[i].Manifest)

		// Finalize paths and defaults
		if apps[i].ID == "" {
			apps[i].ID = dirName
		}
		if apps[i].Name == "" {
			apps[i].Name = apps[i].ID
		}
		if apps[i].PackageName == "" {
			apps[i].PackageName = dirName
		}
		if apps[i].FileName == "" {
			apps[i].FileName = apps[i].PackageName + ".star"
		}
		apps[i].Path = filepath.Join("system-apps", "apps", dirName)

		// Populate Date from Updated field (if set), falling back to file modification time
		if apps[i].Updated != "" {
			apps[i].Date = apps[i].Updated
		} else {
			starPath := filepath.Join(appDir, apps[i].FileName)
			if info, err := os.Stat(starPath); err == nil {
				apps[i].Date = info.ModTime().Format("2006-01-02 15:04")
			}
		}

		// Derive Preview if not set
		if apps[i].Preview == "" {
			candidates := []string{apps[i].PackageName}
			starStem := strings.TrimSuffix(apps[i].FileName, ".star")
			if starStem != apps[i].PackageName {
				candidates = append(candidates, starStem)
			}
			candidates = append(candidates, "screenshot")

			found := false
			for _, base := range candidates {
				if found {
					break
				}
				for _, ext := range []string{".webp", ".gif", ".png"} {
					fname := base + ext
					fpath := filepath.Join(appDir, fname)
					if _, err := os.Stat(fpath); err == nil {
						apps[i].Preview = filepath.Join(dirName, fname)

						// Check 2x
						fname2x := base + "@2x" + ext
						fpath2x := filepath.Join(appDir, fname2x)
						if _, err := os.Stat(fpath2x); err == nil {
							apps[i].Preview2x = filepath.Join(dirName, fname2x)
							apps[i].Supports2x = true
						}

						// Check square. Unlike @2x this does NOT set the
						// capability flag: a screenshot is evidence that a
						// preview exists, not that the author checked the app
						// on a square panel. supports64x64 stays a manifest
						// assertion.
						fnameSq := base + "@64x64" + ext
						fpathSq := filepath.Join(appDir, fnameSq)
						if _, err := os.Stat(fpathSq); err == nil {
							apps[i].PreviewSquare = filepath.Join(dirName, fnameSq)
						}
						found = true

						break
					}
				}
			}
		}
	}

	return apps, nil
}

// loadManifest reads the manifest at name within root into m. Keys present in the file
// override m's fields; absent keys leave them untouched, so callers can set
// defaults first. A missing or invalid manifest leaves m unchanged.
func loadManifest(root *os.Root, name string, m *Manifest) {
	path := filepath.Join(root.Name(), name)
	manifestData, err := root.ReadFile(name)
	if err != nil {
		slog.Debug("manifest.yaml not found for app", "path", path, "error", err)
		return
	}
	// Validate into a scratch value first so a bad file can't half-apply to m.
	var parsed Manifest
	if err := yaml.Unmarshal(manifestData, &parsed); err != nil {
		slog.Warn("Failed to parse manifest.yaml", "path", path, "error", err)
		return
	}
	if err := yaml.Unmarshal(manifestData, m); err != nil {
		slog.Warn("Failed to parse manifest.yaml", "path", path, "error", err)
	}
}

func scanSystemApps(dataDir string) ([]AppMetadata, error) {
	appsDir := filepath.Join(dataDir, "system-apps", "apps")
	var apps []AppMetadata

	entries, err := os.ReadDir(appsDir)
	if os.IsNotExist(err) {
		return nil, nil // Return empty if dir doesn't exist
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read system apps dir: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			appID := entry.Name()
			// Basic default metadata
			app := AppMetadata{
				ID: appID,
			}
			apps = append(apps, app)
		}
	}

	return apps, nil
}

func ListUserApps(dataDir, username string) []AppMetadata {
	var allApps []AppMetadata

	// 1. Uploaded Apps
	uploaded, err := scanUserAppsDir(dataDir, username, "apps", "User uploaded app")
	if err != nil {
		// Just log error, don't fail completely
		slog.Warn("Failed to list uploaded user apps", "error", err)
	} else {
		allApps = append(allApps, uploaded...)
	}

	// 2. Repo Apps
	repoApps, err := scanUserAppsDir(dataDir, username, filepath.Join("repo", "apps"), "Git Repository app")
	if err != nil {
		slog.Warn("Failed to list user repo apps", "error", err)
	} else {
		allApps = append(allApps, repoApps...)
	}

	return allApps
}

func scanUserAppsDir(dataDir, username, subDir, defaultSummary string) ([]AppMetadata, error) {
	// Walk the user's directory through os.Root so symlinks in a user's git repo
	// can't lead into other users' files.
	usersRoot, err := os.OpenRoot(filepath.Join(dataDir, "users"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open users directory: %w", err)
	}
	defer func() { _ = usersRoot.Close() }()

	userRoot, err := usersRoot.OpenRoot(username)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open user directory: %w", err)
	}
	defer func() { _ = userRoot.Close() }()

	appsRoot, err := userRoot.OpenRoot(subDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to open user apps directory %s: %w", subDir, err)
	}
	defer func() { _ = appsRoot.Close() }()

	entries, err := fs.ReadDir(appsRoot.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("failed to read user apps directory %s: %w", subDir, err)
	}

	var apps []AppMetadata
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if userApp, ok := scanUserApp(appsRoot, entry.Name(), username, subDir, defaultSummary); ok {
			apps = append(apps, userApp)
		}
	}

	return apps, nil
}

func scanUserApp(appsRoot *os.Root, appName, username, subDir, defaultSummary string) (AppMetadata, bool) {
	appRoot, err := appsRoot.OpenRoot(appName)
	if err != nil {
		slog.Warn("Failed to open user app directory", "app", appName, "error", err)
		return AppMetadata{}, false
	}
	defer func() { _ = appRoot.Close() }()

	// Default AppMetadata for user app
	userApp := AppMetadata{
		ID:          appName,
		Name:        appName,
		PackageName: appName,
		Author:      username,
		Summary:     defaultSummary,
	}

	// List contents of this app directory
	files, err := fs.ReadDir(appRoot.FS(), ".")
	if err != nil {
		slog.Warn("Failed to read user app directory", "app", appName, "error", err)
		return AppMetadata{}, false
	}
	// Pick up category, tags, broken flag, etc. from an optional
	// manifest. The identity fields stay tied to the directory: the
	// add/delete/preview routes address user apps by directory name.
	loadManifest(appRoot, "manifest.yaml", &userApp.Manifest)
	userApp.ID = appName
	userApp.PackageName = appName
	if userApp.Name == "" {
		userApp.Name = appName
	}

	var starFile string
	var webpFile string
	for _, f := range files {
		if filepath.Ext(f.Name()) == ".star" {
			starFile = f.Name()
			break
		}
		// Also check for a webp file with the same name as the app
		if f.Name() == appName+".webp" {
			webpFile = f.Name()
		}
	}

	switch {
	case starFile != "":
		userApp.FileName = starFile
		userApp.Path = filepath.Join("users", username, subDir, appName, starFile)

		// Infer Preview/Preview2x from convention if files exist
		baseFileName := strings.TrimSuffix(starFile, ".star")
		previewWebP := baseFileName + ".webp"
		preview2xWebP := baseFileName + "@2x.webp"

		if _, err := appRoot.Stat(previewWebP); err == nil {
			userApp.Preview = previewWebP
		}
		if _, err := appRoot.Stat(preview2xWebP); err == nil {
			userApp.Preview2x = preview2xWebP
		}
	case webpFile != "":
		// No .star file, but we have a .webp file matching the app name
		userApp.FileName = webpFile
		userApp.Path = filepath.Join("users", username, subDir, appName, webpFile)
		userApp.Preview = webpFile
	default:
		return AppMetadata{}, false
	}

	// Prefer the manifest's updated date, falling back to file mod time
	if userApp.Updated != "" {
		userApp.Date = userApp.Updated
	} else if info, err := appRoot.Stat(userApp.FileName); err == nil {
		userApp.Date = info.ModTime().Format("2006-01-02 15:04")
	}
	return userApp, true
}
