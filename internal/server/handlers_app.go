package server

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"tronbyt-server/internal/apps"
	"tronbyt-server/internal/chunker"
	"tronbyt-server/internal/config"
	"tronbyt-server/internal/data"
	"tronbyt-server/internal/gitutils"
	"tronbyt-server/internal/providers"
	"tronbyt-server/internal/renderer"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var packageNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// handleAddAppGet renders the app catalog page listing system apps, user apps, and external provider apps.
func (s *Server) handleAddAppGet(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	systemApps := s.ListSystemApps()
	// Use cached install counts; browsing never calls Niblet Cloud.
	s.systemAppsCacheMutex.RLock()
	for i := range systemApps {
		if count, ok := s.installCounts[systemApps[i].ID]; ok {
			systemApps[i].InstallCount = &count
		}
	}
	s.systemAppsCacheMutex.RUnlock()
	customApps := apps.ListUserApps(s.DataDir, user.Username)

	// External Provider Apps (e.g. Screeny)
	titleCaser := cases.Title(language.English)
	providerNames := []string{"Tronbyt"}

	for _, provider := range s.ListExternalProviders() {
		extApps, err := provider.ListApps(r.Context())
		if err != nil {
			slog.Warn("Failed to list external apps", "provider", provider.Name(), "error", err)
			continue
		}
		if len(extApps) > 0 {
			providerNames = append(providerNames, titleCaser.String(provider.Name()))
			s.warmExternalAppThumbnails(provider, extApps)
		}
		for _, ext := range extApps {
			if ext.Disabled {
				continue
			}
			category := "Visuals"
			if strings.HasPrefix(ext.ID, "clocks") {
				category = "Clocks"
			}
			manifest := apps.Manifest{
				ID:                  fmt.Sprintf("%s:%s", provider.Name(), ext.ID),
				Name:                ext.Name,
				Summary:             ext.Summary,
				Desc:                ext.Desc,
				Author:              ext.Author,
				FileName:            ext.ID,
				PackageName:         ext.ID,
				Supports2x:          ext.Supports2x,
				Category:            category,
				Tags:                ext.Tags,
				Provider:            provider.Name(),
				RecommendedInterval: 10,
			}
			appMeta := apps.AppMetadata{
				Manifest: manifest,
				Path:     fmt.Sprintf("%s:%s", provider.Name(), ext.ID),
			}
			systemApps = append(systemApps, appMeta)
		}
	}

	var availableProviders []string
	if len(providerNames) > 1 {
		availableProviders = providerNames
	}

	s.markInstalledApps(device, systemApps, customApps)

	var systemRepoInfo *gitutils.RepoInfo
	if s.Config.SystemAppsRepo != "" {
		path := filepath.Join(s.DataDir, "system-apps")
		info, err := gitutils.GetRepoInfo(path, s.Config.SystemAppsRepo)
		if err != nil {
			slog.Error("Failed to get system repo info for addapp", "error", err)
		} else {
			systemRepoInfo = info
		}
	}

	s.renderTemplate(w, r, "addapp", TemplateData{
		User:              user,
		Device:            device,
		SystemApps:        systemApps,
		CustomApps:        customApps,
		Providers:         availableProviders,
		SystemRepoInfo:    systemRepoInfo,
		PublicAppsCatalog: apps.UsesPublicAppsCatalog(s.Config.SystemAppsRepo),
		Config:            &config.TemplateConfig{Production: s.Config.Production},
	})
}

func (s *Server) markInstalledApps(device *data.Device, systemApps []apps.AppMetadata, customApps []apps.AppMetadata) {
	// Mark installed apps
	installedNames := make(map[string]bool)
	installedPaths := make(map[string]bool)
	for _, da := range device.Apps {
		isExt := da.Path != nil && s.isExternalAppPath(*da.Path)
		if !isExt {
			installedNames[da.Name] = true
		}
		if da.Path != nil && *da.Path != "" {
			p := *da.Path
			installedPaths[p] = true
			installedPaths[filepath.ToSlash(filepath.Dir(p))] = true

			// Also track relative path to ensure matching works if DB has absolute paths
			// but ListSystemApps returns relative paths.
			if rel, err := filepath.Rel(s.DataDir, p); err == nil {
				installedPaths[rel] = true
				installedPaths[filepath.ToSlash(filepath.Dir(rel))] = true
			}
		}
	}

	for i := range systemApps {
		isExt := systemApps[i].Provider != "" || s.isExternalAppPath(systemApps[i].Path)
		if isExt {
			if installedPaths[systemApps[i].Path] {
				systemApps[i].IsInstalled = true
			}
			continue
		}
		fullPath := filepath.Join(systemApps[i].Path, systemApps[i].FileName)
		if installedNames[systemApps[i].ID] || installedNames[systemApps[i].Name] ||
			installedPaths[systemApps[i].Path] || installedPaths[fullPath] {
			systemApps[i].IsInstalled = true
		}
	}
	for i := range customApps {
		isExt := customApps[i].Provider != "" || s.isExternalAppPath(customApps[i].Path)
		if isExt {
			if installedPaths[customApps[i].Path] {
				customApps[i].IsInstalled = true
			}
			continue
		}
		if installedNames[customApps[i].ID] || installedNames[customApps[i].Name] ||
			installedPaths[customApps[i].Path] || installedPaths[filepath.ToSlash(filepath.Dir(customApps[i].Path))] {
			customApps[i].IsInstalled = true
		}
	}
}

func (s *Server) handleAddAppPost(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	appName := r.FormValue("name")
	appPath := r.FormValue("path")
	notes := r.FormValue("notes")
	uintervalStr := r.FormValue("uinterval")
	displayTimeStr := r.FormValue("display_time")

	if appName == "" {
		http.Error(w, "App name required", http.StatusBadRequest)
		return
	}

	// Get uinterval from form: -1 means not set (use recommended/default)
	uinterval := -1
	if uintervalStr != "" {
		if val, err := strconv.Atoi(uintervalStr); err == nil {
			uinterval = val
		}
	}
	// If not set (was -1) or negative, default to 10
	if uinterval < 0 {
		uinterval = 10
	}

	displayTime, _ := strconv.Atoi(displayTimeStr)
	s.addAppToDevice(w, r, user, device, appName, appPath, notes, uinterval, displayTime)
}

// appUpdatedSinceStoreRefresh reports whether a link's "updated" time (Unix
// seconds, from the App Viewer's catalogue) is newer than this server's copy
// of the app store. It only decides whether to show a note, so a missing or
// odd value just means no note.
func (s *Server) appUpdatedSinceStoreRefresh(updated string) bool {
	seconds, err := strconv.ParseInt(updated, 10, 64)
	if err != nil || seconds <= 0 {
		return false
	}
	s.systemAppsCacheMutex.RLock()
	storeTime := s.systemAppsCommitTime
	s.systemAppsCacheMutex.RUnlock()
	return !storeTime.IsZero() && time.Unix(seconds, 0).After(storeTime)
}

func (s *Server) communityAppByFolder(folder string) *apps.AppMetadata {
	if folder == "" || filepath.Base(folder) != folder || folder == "." {
		return nil
	}

	for _, app := range s.ListSystemApps() {
		if filepath.Base(app.Path) == folder {
			matched := app
			return &matched
		}
	}

	return nil
}

func deviceOwnedByUser(user *data.User, id string) *data.Device {
	for i := range user.Devices {
		if user.Devices[i].ID == id {
			return &user.Devices[i]
		}
	}

	return nil
}

var appsViewerStatePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// isLocalNetworkHost reports whether a host is on the local network: a loopback, private or link-local IP address, or
// a local name (localhost, .local, .home.arpa, or a single word). IP addresses are checked first, as a public IPv6
// address has no dots either.
func isLocalNetworkHost(hostname string) bool {
	hostname = strings.ToLower(strings.TrimSuffix(hostname, "."))
	if ip := net.ParseIP(hostname); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") ||
		strings.HasSuffix(hostname, ".local") || strings.HasSuffix(hostname, ".home.arpa") ||
		!strings.Contains(hostname, ".")
}

// appsViewerBaseURL is the configured APPS_VIEWER_URL, if it's a usable address.
func (s *Server) appsViewerBaseURL() (*url.URL, error) {
	viewer, err := url.Parse(s.Config.AppsViewerURL)
	if err != nil || (viewer.Scheme != "http" && viewer.Scheme != "https") || viewer.Host == "" || viewer.User != nil {
		return nil, fmt.Errorf("invalid APPS_VIEWER_URL")
	}
	if viewer.Scheme == "http" && !isLocalNetworkHost(viewer.Hostname()) {
		return nil, fmt.Errorf("APPS_VIEWER_URL must use HTTPS for public hosts")
	}
	return viewer, nil
}

// appsViewerAppURL is the app's page in the App Viewer, or "" when no usable APPS_VIEWER_URL is set. It's built only
// from the server's own setting, never from the request.
func (s *Server) appsViewerAppURL(appSlug string) string {
	viewer, err := s.appsViewerBaseURL()
	if err != nil {
		return ""
	}
	page := viewer.JoinPath("details", appSlug)
	page.RawQuery = ""
	page.Fragment = ""
	return page.String()
}

func (s *Server) appsViewerCallbackURL(state string) (string, error) {
	callback, err := s.appsViewerBaseURL()
	if err != nil {
		return "", err
	}

	query := callback.Query()
	query.Set("tronbyt_connection", "confirmed")
	query.Set("state", state)
	callback.RawQuery = query.Encode()
	callback.Fragment = ""
	return callback.String(), nil
}

func (s *Server) handleAppsViewerConnection(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if !appsViewerStatePattern.MatchString(state) {
		http.Error(w, "Invalid connection request", http.StatusBadRequest)
		return
	}

	callback, err := s.appsViewerCallbackURL(state)
	if err != nil {
		slog.Error("Invalid App Viewer callback configuration", "error", err)
		http.Error(w, "App Viewer connection is not configured", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, callback, http.StatusSeeOther)
}

func (s *Server) handleCommunityAppInstallGet(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	appSlug := r.PathValue("app")
	if appSlug == "" || filepath.Base(appSlug) != appSlug || appSlug == "." || appSlug == ".." {
		http.Error(w, "Invalid app name", http.StatusBadRequest)
		return
	}
	officialStore := apps.UsesPublicAppsCatalog(s.Config.SystemAppsRepo)
	autoUpdates := s.isSystemAppsAutoRefreshEnabled()

	// Opening this page never changes anything: an app that isn't in this
	// server's copy of the app store yet only gets a message, and admins a
	// button to refresh the app store themselves. Other users are told when
	// the app should arrive (within 12 hours with automatic updates on) or to
	// ask their admin.
	app := s.communityAppByFolder(appSlug)
	if app == nil {
		s.renderTemplate(w, r, "installapp", TemplateData{
			User:                   user,
			InstallAppSlug:         appSlug,
			InstallAppMissing:      true,
			InstallAppOfficialRepo: officialStore,
			InstallAppAutoUpdates:  autoUpdates,
			InstallAppViewerURL:    s.appsViewerAppURL(appSlug),
		})
		return
	}
	if app.Broken {
		http.Error(w, "This community app is currently marked as broken", http.StatusConflict)
		return
	}

	installDevices := s.communityInstallDevices(user.Devices, app)

	s.renderTemplate(w, r, "installapp", TemplateData{
		User:                   user,
		Devices:                user.Devices,
		AppMetadata:            app,
		InstallAppSlug:         appSlug,
		InstallAppPublished:    formatManifestDate(app.Published),
		InstallAppUpdated:      formatManifestDate(app.Updated),
		InstallDevices:         installDevices,
		InstallAppNewer:        s.appUpdatedSinceStoreRefresh(r.URL.Query().Get("updated")),
		InstallAppOfficialRepo: officialStore,
		InstallAppAutoUpdates:  autoUpdates,
		InstallAppViewerURL:    s.appsViewerAppURL(appSlug),
	})
}

func (s *Server) communityInstallDevices(devices []data.Device, app *apps.AppMetadata) []CommunityInstallDevice {
	choices := make([]CommunityInstallDevice, 0, len(devices))
	for _, device := range devices {
		displayWidth, displayHeight := device.Type.DisplaySize()
		appForDevice := *app
		appForDevice.IsInstalled = false
		installedApps := []apps.AppMetadata{appForDevice}
		s.markInstalledApps(&device, installedApps, nil)
		choice := CommunityInstallDevice{
			ID:            device.ID,
			Name:          device.Name,
			DisplayWidth:  displayWidth,
			DisplayHeight: displayHeight,
			PreviewWidth:  displayWidth * 2,
			Compatible:    true,
			Installed:     installedApps[0].IsInstalled,
		}

		switch {
		case displayWidth == displayHeight:
			choice.DisplayLabel = "Square"
			if app.Supports64x64 {
				if app.PreviewSquare != "" {
					choice.PreviewURL = fmt.Sprintf("/preview/app/%s?display=square", url.PathEscape(app.ID))
				}
			} else {
				choice.Compatible = false
				choice.IncompatibilityReason = "This app is not compatible with Square displays."
			}
		case device.Type.Supports2x():
			choice.DisplayLabel = "Wide / 2x"
			if app.Preview != "" {
				choice.PreviewURL = fmt.Sprintf("/preview/app/%s?display=wide", url.PathEscape(app.ID))
			}
		default:
			choice.DisplayLabel = "Standard / 1x"
			if app.Preview != "" {
				choice.PreviewURL = fmt.Sprintf("/preview/app/%s?display=standard", url.PathEscape(app.ID))
			}
		}

		choices = append(choices, choice)
	}
	return choices
}

func communityAppCompatibleWithDevice(app *apps.AppMetadata, device *data.Device) bool {
	width, height := device.Type.DisplaySize()
	return width != height || app.Supports64x64
}

func formatManifestDate(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	for _, layout := range []string{time.RFC3339Nano, "2006-01-02", "2006-01-02 15:04"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.Format("2 January 2006")
		}
	}

	return value
}

func (s *Server) handleCommunityAppInstallPost(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	app := s.communityAppByFolder(r.PathValue("app"))
	if app == nil {
		http.Error(w, "Community app not found on this server", http.StatusNotFound)
		return
	}
	if app.Broken {
		http.Error(w, "This community app is currently marked as broken", http.StatusConflict)
		return
	}

	device := deviceOwnedByUser(user, r.FormValue("device_id"))
	if device == nil {
		http.Error(w, "Device not found", http.StatusNotFound)
		return
	}
	if !communityAppCompatibleWithDevice(app, device) {
		http.Error(w, "This app is not compatible with the selected device", http.StatusConflict)
		return
	}

	uinterval := app.RecommendedInterval
	if uinterval < 0 {
		uinterval = 10
	}

	s.addAppToDevice(w, r, user, device, app.ID, app.Path, "", uinterval, 0)
}

// insertInstallation assigns an installation ID and applies the user's
// placement preference in the same transaction as the insert.
func (s *Server) insertInstallation(ctx context.Context, user *data.User, app *data.App) error {
	s.installationMu.Lock()
	defer s.installationMu.Unlock()

	return s.DB.Transaction(func(tx *gorm.DB) error {
		iname, err := generateUniqueIname(tx, app.DeviceID)
		if err != nil {
			return err
		}
		app.Iname = iname
		if user.AddAppsToTop {
			if _, err := gorm.G[data.App](tx).
				Where("device_id = ?", app.DeviceID).
				Update(ctx, "order", gorm.Expr("? + 1", clause.Column{Name: "order"})); err != nil {
				return err
			}
			app.Order = 0
		} else {
			maxOrder, err := getMaxAppOrder(tx, app.DeviceID)
			if err != nil {
				return err
			}
			app.Order = maxOrder + 1
		}
		return gorm.G[data.App](tx).Create(ctx, app)
	})
}

func (s *Server) addAppToDevice(w http.ResponseWriter, r *http.Request, user *data.User, device *data.Device, appName, appPath, notes string, uinterval, displayTime int) {
	var src *appSource
	if !s.isExternalAppPath(appPath) {
		var err error
		src, err = s.openAppSource(device.Username, appPath)
		if err != nil {
			slog.Warn("Invalid app path", "path", appPath, "user", user.Username, "error", err)
			http.Error(w, "Invalid path", http.StatusBadRequest)
			return
		}
		defer func() { _ = src.Close() }()
	}

	if s.isExternalAppPath(appPath) {
		_, extAppID, ok := s.parseExternalAppPath(appPath)
		if !ok {
			http.Error(w, "Invalid app path", http.StatusBadRequest)
			return
		}
		if _, err := sanitizeAppID(extAppID); err != nil {
			http.Error(w, "Invalid external app ID", http.StatusBadRequest)
			return
		}
		if meta := s.getAppMetadata(r.Context(), device.Username, appPath); meta != nil && meta.Name != "" {
			appName = meta.Name
		}
	}

	newApp := data.App{
		DeviceID:    device.ID,
		Name:        appName,
		UInterval:   uinterval,
		DisplayTime: displayTime,
		Notes:       notes,
		Enabled:     true,
		Path:        &appPath,
	}

	if err := s.insertInstallation(r.Context(), user, &newApp); err != nil {
		slog.Error("Failed to save app", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// If WebP, copy file and redirect to index
	if src != nil && src.IsWebP() {
		destRoot, err := s.openDeviceImageRoot(device.ID)
		if err != nil {
			slog.Error("Failed to open device webp directory for app copy", "device_id", device.ID, "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		defer func() { _ = destRoot.Close() }()

		srcFile, err := src.Root.Open(src.Name)
		if err == nil {
			defer func() {
				if err := srcFile.Close(); err != nil {
					slog.Error("Failed to close source webp", "error", err)
				}
			}()
			destFile, err := destRoot.Create(appWebpName(&newApp))
			if err == nil {
				defer func() {
					if err := destFile.Close(); err != nil {
						slog.Error("Failed to close destination webp", "error", err)
					}
				}()
				if _, err := io.Copy(destFile, srcFile); err != nil {
					slog.Error("Failed to copy webp content", "error", err)
				}
			} else {
				slog.Error("Failed to create destination webp", "error", err)
			}
		} else {
			slog.Error("Failed to open source webp", "error", err)
		}

		s.possiblyRender(r.Context(), &newApp, device, user)

		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	// Trigger initial render
	if !s.isExternalAppPath(appPath) {
		s.possiblyRender(r.Context(), &newApp, device, user)
	}

	// Notify Dashboard & Device
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	http.Redirect(w, r, fmt.Sprintf("/devices/%s/%s/config?delete_on_cancel=true", device.ID, newApp.Iname), http.StatusSeeOther)
}

func (s *Server) handleAppThumbnail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "App ID required", http.StatusBadRequest)
		return
	}

	// External Provider Thumbnail (e.g. "screeny:clocks-numerals")
	if provider, appID, ok := s.parseExternalAppPath(id); ok {
		s.serveExternalAppThumbnail(w, r, provider, appID)
		return
	}

	user, _ := UserFromContext(r.Context())

	var appMeta *apps.AppMetadata

	// 1. Check system apps cache
	s.systemAppsCacheMutex.RLock()
	for i := range s.systemAppsCache {
		if s.systemAppsCache[i].ID == id {
			meta := s.systemAppsCache[i]
			appMeta = &meta
			break
		}
	}
	s.systemAppsCacheMutex.RUnlock()

	// 2. If not found in system apps, check user apps (if logged in)
	if appMeta == nil && user != nil {
		userApps := apps.ListUserApps(s.DataDir, user.Username)
		for i := range userApps {
			if userApps[i].ID == id {
				meta := userApps[i]
				appMeta = &meta
				break
			}
		}
	}

	if appMeta == nil {
		http.NotFound(w, r)
		return
	}

	// 3. Determine file to serve
	// Pick the best preview from metadata.
	// A square panel is a different shape, not a bigger one, so a square
	// preview wins over the 2x preview when the caller asks for one.
	var file string
	switch {
	case r.URL.Query().Get("display") == "standard":
		file = appMeta.Preview
	case r.URL.Query().Get("display") == "square":
		file = appMeta.PreviewSquare
	case r.URL.Query().Get("display") == "wide" && appMeta.Supports2x && appMeta.Preview2x != "":
		file = appMeta.Preview2x
	case r.URL.Query().Get("display") == "wide":
		file = appMeta.Preview
	case r.URL.Query().Get("square") == "1" && appMeta.PreviewSquare != "":
		file = appMeta.PreviewSquare
	case appMeta.Supports2x && appMeta.Preview2x != "":
		file = appMeta.Preview2x
	default:
		file = appMeta.Preview
	}

	if file == "" {
		http.NotFound(w, r)
		return
	}

	// 4. Resolve full path
	// apps.AppMetadata.Path is relative to DataDir
	// For System Apps: Path=".../clock", Dir(Path)=".../apps", file="clock/preview.webp" -> Join=".../apps/clock/preview.webp" (Correct)
	// For User Apps: Path=".../app.star", Dir(Path)=".../app", file="preview.webp" -> Join=".../app/preview.webp" (Correct)
	thumbPath := path.Join(path.Dir(filepath.ToSlash(appMeta.Path)), filepath.ToSlash(file))

	var owner string
	if user != nil {
		owner = user.Username
	}
	f, err := s.openAppFile(owner, thumbPath)
	if err != nil {
		slog.Warn("Invalid thumbnail path", "error", err, "path", thumbPath)
		http.NotFound(w, r)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

const externalAppThumbnailDurationMs = 3000

// ensureCleanPreviewCache ensures the provider's preview cache directory exists and is invalidated when marker version changes.
func (s *Server) ensureCleanPreviewCache(providerName string) {
	root, err := s.openPreviewCacheRoot()
	if err != nil {
		slog.Error("Failed to open preview cache", "error", err)
		return
	}
	defer func() { _ = root.Close() }()

	markerFile := path.Join(providerName, ".previews_v9")
	if _, err := root.Stat(markerFile); errors.Is(err, fs.ErrNotExist) {
		_ = root.RemoveAll(providerName)
		_ = root.MkdirAll(providerName, 0755)
		_ = root.WriteFile(markerFile, []byte("v9"), 0644)

		var providerApps []data.App
		if s.DB != nil {
			providerApps, _ = gorm.G[data.App](s.DB).Where("path LIKE ?", providerName+":%").Find(context.Background())
			_, _ = gorm.G[data.App](s.DB).Where("path LIKE ?", providerName+":%").
				Update(context.Background(), "LastRender", time.Time{})
		}

		for _, app := range providerApps {
			s.cleanupAppChunks(app.DeviceID, &app)
		}
	}
}

// openPreviewCacheRoot opens the external app preview cache, which has one directory per provider.
// Providers' directories are replaced when the cache is invalidated, so don't keep roots within it open.
func (s *Server) openPreviewCacheRoot() (*os.Root, error) {
	return openOrCreateRoot(filepath.Join(s.DataDir, "cache", "previews"))
}

// readCachedPreview returns an external app's cached preview, or nil if there is none.
func (s *Server) readCachedPreview(providerName, appID string) []byte {
	root, err := s.openPreviewCacheRoot()
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	b, err := root.ReadFile(path.Join(providerName, appID+".webp"))
	if err != nil {
		return nil
	}
	return b
}

// writeCachedPreview caches an external app's preview. Failures only cost a later re-render, so they are logged.
func (s *Server) writeCachedPreview(providerName, appID string, b []byte) {
	root, err := s.openPreviewCacheRoot()
	if err == nil {
		defer func() { _ = root.Close() }()
		if err = root.MkdirAll(providerName, 0755); err == nil {
			err = root.WriteFile(path.Join(providerName, appID+".webp"), b, 0644)
		}
	}
	if err != nil {
		slog.Warn("Failed to cache external app preview", "provider", providerName, "app", appID, "error", err)
	}
}

// serveExternalAppThumbnail handles HTTP requests to serve or render thumbnail previews of external apps.
func (s *Server) serveExternalAppThumbnail(w http.ResponseWriter, r *http.Request, provider providers.ExternalAppProvider, appID string) {
	safeAppID, err := sanitizeAppID(appID)
	if err != nil {
		http.Error(w, "Invalid app ID", http.StatusBadRequest)
		return
	}
	s.ensureCleanPreviewCache(provider.Name())

	forceRefresh := r.URL.Query().Get("refresh") == "true"

	// 1. Serve from disk cache if available and not explicitly refreshing
	if !forceRefresh {
		if b := s.readCachedPreview(provider.Name(), safeAppID); len(b) > 0 {
			s.serveThumbnailBytes(w, r, b)
			return
		}
	}

	// 2. Render preview chunk on demand using singleflight to deduplicate concurrent requests
	key := fmt.Sprintf("%s:%s", provider.Name(), safeAppID)
	val, err, _ := s.thumbnailSingleFlight.Do(key, func() (any, error) {
		// Re-check disk cache inside singleflight
		if !forceRefresh {
			if b := s.readCachedPreview(provider.Name(), safeAppID); len(b) > 0 {
				return b, nil
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()

		req := providers.RenderRequest{
			AppID:        safeAppID,
			Width:        64,
			Height:       32,
			FPS:          15,
			DurationMs:   externalAppThumbnailDurationMs, // 3000ms = smooth 3.0s animation
			MaxChunkSize: 524288,
		}

		chunks, err := provider.RenderAppChunks(ctx, req)
		if err != nil || len(chunks) == 0 || len(chunks[0].WebPBytes) == 0 {
			return nil, fmt.Errorf("rendering external app thumbnail: %w", err)
		}

		s.writeCachedPreview(provider.Name(), safeAppID, chunks[0].WebPBytes)
		return chunks[0].WebPBytes, nil
	})

	if err != nil {
		slog.Warn("Failed to render external app thumbnail", "provider", provider.Name(), "app", safeAppID, "error", err)
		http.NotFound(w, r)
		return
	}

	if b, ok := val.([]byte); ok && len(b) > 0 {
		s.serveThumbnailBytes(w, r, b)
		return
	}

	http.NotFound(w, r)
}

// serveThumbnailBytes writes thumbnail bytes to the HTTP response with ETag and caching headers.
func (s *Server) serveThumbnailBytes(w http.ResponseWriter, r *http.Request, b []byte) {
	h := sha256.Sum256(b)
	etag := fmt.Sprintf("\"%x\"", h[:16])
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=3600, must-revalidate")

	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "image/webp")
	_, _ = w.Write(b)
}

// warmExternalAppThumbnails asynchronously pre-renders thumbnails for discovered external apps.
func (s *Server) warmExternalAppThumbnails(provider providers.ExternalAppProvider, apps []providers.ExternalAppMeta) {
	s.ensureCleanPreviewCache(provider.Name())
	s.backgroundRenders.Go(func() {
		for _, app := range apps {
			if app.Disabled {
				continue
			}
			safeAppID, err := sanitizeAppID(app.ID)
			if err != nil {
				continue
			}
			if len(s.readCachedPreview(provider.Name(), safeAppID)) > 0 {
				continue // already cached
			}
			key := fmt.Sprintf("%s:%s", provider.Name(), safeAppID)
			_, _, _ = s.thumbnailSingleFlight.Do(key, func() (any, error) {
				if b := s.readCachedPreview(provider.Name(), safeAppID); len(b) > 0 {
					return b, nil
				}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				req := providers.RenderRequest{
					AppID:        safeAppID,
					Width:        64,
					Height:       32,
					FPS:          15,
					DurationMs:   externalAppThumbnailDurationMs,
					MaxChunkSize: 524288,
				}
				chunks, err := provider.RenderAppChunks(ctx, req)
				if err != nil || len(chunks) == 0 || len(chunks[0].WebPBytes) == 0 {
					return nil, err
				}
				s.writeCachedPreview(provider.Name(), safeAppID, chunks[0].WebPBytes)
				return chunks[0].WebPBytes, nil
			})
		}
	})
}

func (s *Server) preheatExternalAppThumbnails() {
	s.externalProvidersMu.RLock()
	providersList := make([]providers.ExternalAppProvider, 0, len(s.externalProviders))
	for _, p := range s.externalProviders {
		providersList = append(providersList, p)
	}
	s.externalProvidersMu.RUnlock()

	for _, provider := range providersList {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		apps, err := provider.ListApps(ctx)
		cancel()
		if err != nil {
			slog.Warn("Failed to list external apps for preview preheating", "provider", provider.Name(), "error", err)
			continue
		}
		s.warmExternalAppThumbnails(provider, apps)
	}
}

// handleConfigAppGet renders the app configuration page, injecting the schema and available sounds.
// isConfigEqual normalizes map types and nil values when comparing incoming config with app.Config.
func isConfigEqual(a map[string]any, b data.JSONMap) bool {
	var ma map[string]any
	if len(a) > 0 {
		ma = a
	} else {
		ma = make(map[string]any)
	}
	mb := map[string]any(b)
	if len(mb) == 0 {
		mb = make(map[string]any)
	}
	return reflect.DeepEqual(ma, mb)
}

func (s *Server) handleConfigAppGet(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	app := GetApp(r)

	// The schema (including dynamically-fetched dropdown options) is rendered
	// into the page once, server-side. Prevent the browser from serving a stale
	// cached page so a reload always re-runs get_schema.
	w.Header().Set("Cache-Control", "no-cache")

	// Get Schema
	var schemaBytes []byte
	if app.Path != nil && *app.Path != "" {
		if provider, appID, ok := s.parseExternalAppPath(*app.Path); ok {
			var err error
			ctx := context.WithValue(r.Context(), providers.Supports2xKey, device.Type.Supports2x())
			schemaBytes, err = provider.GetAppSchema(ctx, appID)
			if err != nil {
				slog.Error("Failed to get external app schema", "provider", provider.Name(), "appID", appID, "error", err)
			}
		} else {
			src, err := s.openAppSource(device.Username, *app.Path)
			if err != nil {
				slog.Error("Failed to open app source", "path", *app.Path, "error", err)
				http.Error(w, "Invalid app path", http.StatusBadRequest)
				return
			}
			defer func() { _ = src.Close() }()
			schemaBytes, err = s.appSchema(r.Context(), device, src)
			if err != nil {
				slog.Error("Failed to get app schema", "error", err)
				// Fall through with empty schema
			}
		}
	}
	if len(schemaBytes) == 0 {
		schemaBytes = []byte("{}")
	}

	deleteOnCancel := r.URL.Query().Get("delete_on_cancel") == "true"

	var externalAppURL string
	var externalProviderName string
	isExternalApp := app.Path != nil && s.isExternalAppPath(*app.Path)
	if isExternalApp {
		if provider, _, ok := s.parseExternalAppPath(*app.Path); ok {
			if provider.Name() == "screeny" && s.Config.ScreenyStudioURL != "" {
				externalAppURL = s.Config.ScreenyStudioURL
				externalProviderName = "Screeny"
			}
		}
	}

	var appMetadata *apps.AppMetadata
	if app.Path != nil {
		appMetadata = s.getAppMetadata(r.Context(), device.Username, *app.Path)
	}

	appID := app.Name
	if appMetadata != nil && appMetadata.ID != "" {
		appID = appMetadata.ID
	}
	appSounds := extractAppSounds(schemaBytes, appID)

	var appCatalogURL string
	publicCatalog := apps.UsesPublicAppsCatalog(s.Config.SystemAppsRepo)
	if publicCatalog && app.Path != nil && apps.IsSystemCatalogPath(*app.Path) && !app.Pushed {
		if appMetadata != nil {
			appCatalogURL = appMetadata.PublicCatalogDetailsURL(true)
		} else {
			dir := filepath.Base(filepath.Dir(filepath.ToSlash(*app.Path)))
			appCatalogURL = apps.CatalogDetailsURL(dir)
		}
	}

	customSounds, _ := s.GetCustomSounds()

	s.renderTemplate(w, r, "configapp", TemplateData{
		User:                     user,
		Device:                   device,
		App:                      app,
		Schema:                   template.JS(schemaBytes),
		AppConfig:                app.Config,
		OAuthFields:              s.oauthFieldViews(r.Context(), user, device, app, schemaBytes),
		DeleteOnCancel:           deleteOnCancel,
		ColorFilterOptions:       s.getColorFilterChoices(),
		ShowFullAnimationOptions: s.getShowFullAnimationChoices(),
		AppMetadata:              appMetadata,
		AppCatalogURL:            appCatalogURL,
		ExternalAppURL:           externalAppURL,
		ExternalProviderName:     externalProviderName,
		IsExternalApp:            isExternalApp,
		DefaultSounds:            GetDefaultSounds(),
		CustomSounds:             customSounds,
		AppSounds:                appSounds,
	})
}

// extractAppSounds extracts sound metadata declared in Pixlet app schema definitions.
func extractAppSounds(schemaBytes []byte, appID string) []SoundItem {
	if len(schemaBytes) == 0 || string(schemaBytes) == "{}" {
		return nil
	}

	var schemaData struct {
		Schema []struct {
			Type   string `json:"type"`
			Sounds []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
				Path  string `json:"path"`
			} `json:"sounds"`
		} `json:"schema"`
		Notifications []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Sounds []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
				Path  string `json:"path"`
			} `json:"sounds"`
		} `json:"notifications"`
	}

	if err := json.Unmarshal(schemaBytes, &schemaData); err != nil {
		return nil
	}

	var items []SoundItem
	seen := make(map[string]bool)

	addSound := func(title, path string) {
		filename := filepath.Base(path)
		if filename == "" || filename == "." || seen[filename] {
			return
		}
		seen[filename] = true

		name := title
		if name == "" {
			name = strings.TrimSuffix(filename, filepath.Ext(filename))
			if len(name) > 0 {
				name = strings.ToUpper(name[:1]) + name[1:]
			}
		}

		fullID := fmt.Sprintf("app:%s:%s", appID, filename)
		soundURL := fmt.Sprintf("/sounds/%s/%s", url.PathEscape(appID), url.PathEscape(filename))
		items = append(items, SoundItem{
			ID:        fullID,
			Name:      name,
			URL:       soundURL,
			Tone:      MapSoundToTone(filename),
			IsDefault: false,
		})
	}

	for _, field := range schemaData.Schema {
		if field.Type == "notification" {
			for _, s := range field.Sounds {
				addSound(s.Title, s.Path)
			}
		}
	}
	for _, notif := range schemaData.Notifications {
		for _, s := range notif.Sounds {
			addSound(s.Title, s.Path)
		}
	}

	return items
}

// handleAppSchemaGet returns the app's schema JSON (same shape as the schema
// embedded in the config page). With ?refresh=true it forces the app's cached
// HTTP responses to be refetched so dynamic dropdown options reflect the latest
// upstream data without waiting out the app's http.get TTL.
func (s *Server) handleAppSchemaGet(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)
	app := GetApp(r)

	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/json")

	schemaBytes := []byte("{}")
	if app.Path != nil && *app.Path != "" {
		if provider, appID, ok := s.parseExternalAppPath(*app.Path); ok {
			ctx := context.WithValue(r.Context(), providers.Supports2xKey, device.Type.Supports2x())
			b, err := provider.GetAppSchema(ctx, appID)
			if err != nil {
				slog.Error("Failed to get external app schema", "provider", provider.Name(), "appID", appID, "error", err)
				http.Error(w, "Failed to load schema", http.StatusBadGateway)
				return
			}
			if len(b) > 0 {
				schemaBytes = b
			}
		} else {
			src, err := s.openAppSource(device.Username, *app.Path)
			if err != nil {
				slog.Error("Failed to open app source", "path", *app.Path, "error", err)
				http.Error(w, "Invalid app path", http.StatusBadRequest)
				return
			}
			defer func() { _ = src.Close() }()

			if !src.IsWebP() {
				schemaWidth, schemaHeight := device.Type.CanvasSize()
				getSchema := func() error {
					b, err := renderer.GetSchema(r.Context(), src.Root, src.Name, schemaWidth, schemaHeight, device.Type.Supports2x(), s.hostInfo(device))
					if err != nil {
						return err
					}
					if len(b) > 0 {
						schemaBytes = b
					}
					return nil
				}

				// On refresh, bypass the cached http.get responses for this app so
				// get_schema refetches dropdown data from origin. The cache key
				// prefix mirrors pixlet's: "httpcache:<app id>:" where the app id is
				// the base name of the applet path (see runtime/httpcache.go).
				if r.URL.Query().Get("refresh") == "true" && s.SchemaCache != nil {
					prefix := fmt.Sprintf("httpcache:%s:", src.Name)
					err = s.SchemaCache.WithBypass(prefix, getSchema)
				} else {
					err = getSchema()
				}
				if err != nil {
					// Return an error so the client keeps the currently-rendered
					// options instead of replacing them with an empty form.
					slog.Error("Failed to get app schema", "error", err)
					http.Error(w, "Failed to load schema", http.StatusBadGateway)
					return
				}
			}
		}
	}

	if _, err := w.Write(schemaBytes); err != nil {
		slog.Error("Failed to write schema response", "error", err)
	}
}

// handleConfigAppPost processes app configuration updates including scheduling, display time, and notification sounds.
func (s *Server) handleConfigAppPost(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	app := GetApp(r)

	// Parse JSON body
	var payload struct {
		Enabled                  bool           `json:"enabled"`
		AutoPin                  bool           `json:"autopin"`
		UInterval                int            `json:"uinterval"`
		DisplayTime              int            `json:"display_time"`
		Notes                    string         `json:"notes"`
		Config                   map[string]any `json:"config"`
		UseCustomRecurrence      bool           `json:"use_custom_recurrence"`
		ColorFilter              string         `json:"color_filter"`
		ShowFullAnimation        string         `json:"show_full_animation"`
		NotificationSound        string         `json:"notification_sound"`
		NotificationSoundTrigger string         `json:"notification_sound_trigger"`

		StartTime string   `json:"start_time"`
		EndTime   string   `json:"end_time"`
		Days      []string `json:"days"`

		RecurrenceType      data.RecurrenceType `json:"recurrence_type"`
		RecurrenceInterval  int                 `json:"recurrence_interval"`
		RecurrencePattern   map[string]any      `json:"recurrence_pattern"`
		RecurrenceStartDate string              `json:"recurrence_start_date"`
		RecurrenceEndDate   string              `json:"recurrence_end_date"`
	}

	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Update App
	app.Enabled = payload.Enabled
	app.AutoPin = payload.AutoPin
	if payload.UInterval < 0 {
		payload.UInterval = 10
	}
	app.UInterval = payload.UInterval
	app.DisplayTime = payload.DisplayTime
	app.Notes = payload.Notes
	app.Config = payload.Config
	app.UseCustomRecurrence = payload.UseCustomRecurrence
	app.RecurrenceType = payload.RecurrenceType
	app.RecurrenceInterval = payload.RecurrenceInterval
	app.RecurrencePattern = payload.RecurrencePattern

	// Handle optional string pointers
	if payload.StartTime != "" {
		parsed, err := parseTimeInput(payload.StartTime)
		if err != nil {
			slog.Warn("Invalid start time", "time", payload.StartTime, "error", err)
			http.Error(w, fmt.Sprintf("Invalid start time: %v", err), http.StatusBadRequest)
			return
		}
		app.StartTime = &parsed
	} else {
		app.StartTime = nil
	}
	if payload.EndTime != "" {
		parsed, err := parseTimeInput(payload.EndTime)
		if err != nil {
			slog.Warn("Invalid end time", "time", payload.EndTime, "error", err)
			http.Error(w, fmt.Sprintf("Invalid end time: %v", err), http.StatusBadRequest)
			return
		}
		app.EndTime = &parsed
	} else {
		app.EndTime = nil
	}
	if payload.RecurrenceStartDate != "" {
		app.RecurrenceStartDate = &payload.RecurrenceStartDate
	} else {
		app.RecurrenceStartDate = nil
	}
	if payload.RecurrenceEndDate != "" {
		app.RecurrenceEndDate = &payload.RecurrenceEndDate
	} else {
		app.RecurrenceEndDate = nil
	}

	// Handle Days slice
	app.Days = payload.Days

	switch payload.ColorFilter {
	case "", "inherit", "none":
		app.ColorFilter = nil
	default:
		val := data.ColorFilter(payload.ColorFilter)
		app.ColorFilter = &val
	}

	switch payload.ShowFullAnimation {
	case "", "auto":
		app.ShowFullAnimation = nil
	default:
		if val, err := strconv.ParseBool(payload.ShowFullAnimation); err != nil {
			slog.Warn("Failed to parse ShowFullAnimation", "error", err)
		} else {
			app.ShowFullAnimation = &val
		}
	}

	cleanSound := strings.TrimSpace(payload.NotificationSound)
	if cleanSound != "" && cleanSound != "none" {
		app.NotificationSound = &cleanSound
	} else {
		app.NotificationSound = nil
	}

	if app.NotificationSound == nil {
		app.NotificationSoundTrigger = ""
	} else if payload.NotificationSoundTrigger == "on_change" || payload.NotificationSoundTrigger == "app_request" {
		app.NotificationSoundTrigger = payload.NotificationSoundTrigger
	} else {
		app.NotificationSoundTrigger = "every_display"
	}

	// Invalidate chunk cache and current device chunk playback for this app
	s.invalidateAppChunks(device.ID, app.Iname)
	s.endChunkPlaybackOf(device.ID, app.Iname)

	// Force render by resetting LastRender before saving to DB
	app.LastRender = time.Time{}

	// Save to DB
	if err := s.DB.Save(app).Error; err != nil {
		slog.Error("Failed to save app config", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Trigger Render
	if app.Path != nil && s.isExternalAppPath(*app.Path) {
		appKey := fmt.Sprintf("%s:%s", device.ID, app.Iname)
		s.inFlightRendersMu.Lock()
		if s.renderPending == nil {
			s.renderPending = make(map[string]bool)
		}
		if _, inFlight := s.inFlightRenders[appKey]; inFlight {
			s.renderPending[appKey] = true
		}
		s.inFlightRendersMu.Unlock()

		appCopy := *app
		devCopy := *device
		userCopy := *user
		s.backgroundRenders.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.possiblyRender(ctx, &appCopy, &devCopy, &userCopy)
			s.notifyDashboard(userCopy.Username, WSEvent{Type: "apps_changed", DeviceID: devCopy.ID})
			s.notifyDashboard(userCopy.Username, WSEvent{Type: "image_updated", DeviceID: devCopy.ID})
		})
	} else {
		s.possiblyRender(r.Context(), app, device, user)
		s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})
		s.notifyDashboard(user.Username, WSEvent{Type: "image_updated", DeviceID: device.ID})
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleSchemaHandler(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)
	app := GetApp(r)
	handler := r.PathValue("handler")

	// Parse Body
	var payload struct {
		Param  string         `json:"param"`
		Config map[string]any `json:"config"`
	}

	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Read Script
	if app.Path == nil || *app.Path == "" {
		http.Error(w, "App path not set", http.StatusBadRequest)
		return
	}
	src, err := s.openAppSource(device.Username, *app.Path)
	if err != nil {
		slog.Error("Failed to open app source", "path", *app.Path, "error", err)
		http.Error(w, "Invalid app path", http.StatusBadRequest)
		return
	}
	defer func() { _ = src.Close() }()

	// Call Handler
	handlerWidth, handlerHeight := device.Type.CanvasSize()
	result, err := renderer.CallSchemaHandler(
		r.Context(),
		src.Root,
		src.Name,
		payload.Config,
		handlerWidth, handlerHeight,
		device.Type.Supports2x(),
		handler,
		payload.Param,
		s.hostInfo(device))
	if err != nil {
		slog.Error("Schema handler failed", "handler", handler, "error", err)
		http.Error(w, "Schema handler failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write([]byte(result)); err != nil {
		slog.Error("Failed to write schema handler response", "error", err)
	}
}

func (s *Server) handleCurrentApp(w http.ResponseWriter, r *http.Request) {
	// The device and user are already in context due to RequireLogin and RequireDevice
	device := GetDevice(r)

	imgData, app, err := s.GetCurrentAppImage(r.Context(), device)
	if err != nil {
		s.sendDefaultImage(w, r, device)
		return
	}

	// For apps with multi-chunk animations, serve the full animation to the browser if available
	if app != nil {
		if fullBytes, err := s.readDeviceImage(device.ID, appFullWebpName(app)); err == nil && len(fullBytes) > 0 {
			imgData = fullBytes
		}
	}

	h := sha256.Sum256(imgData)
	etag := fmt.Sprintf("\"%x\"", h[:16])
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "image/webp")
	if _, err := w.Write(imgData); err != nil {
		slog.Error("Failed to write current app image", "error", err)
	}
}

// handleRenderConfigPreview renders or serves an on-the-fly preview of an app with the requested configuration.
func (s *Server) handleRenderConfigPreview(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	device := GetDevice(r)
	app := GetApp(r)

	// For pushed apps, skip rendering and serve the existing image directly
	if app.Pushed {
		if app.Path != nil && strings.HasPrefix(*app.Path, "pushed:") {
			if s.serveDeviceImage(w, r, id, appWebpName(app)) {
				return
			}
		}
		s.sendDefaultImage(w, r, device)
		return
	}

	// Check for 'config' query param
	configParam := r.URL.Query().Get("config")
	if configParam != "" {
		// Render on-the-fly
		var configData map[string]any
		if err := json.Unmarshal([]byte(configParam), &configData); err != nil {
			http.Error(w, "Invalid config JSON", http.StatusBadRequest)
			return
		}

		if app.Path == nil || *app.Path == "" {
			http.Error(w, "App path not set", http.StatusBadRequest)
			return
		}

		if provider, appID, ok := s.parseExternalAppPath(*app.Path); ok {
			safeAppID, err := sanitizeAppID(appID)
			if err != nil {
				http.Error(w, "Invalid external app ID", http.StatusBadRequest)
				return
			}
			// If the app has already been rendered with this exact saved config, serve existing full-dwell preview
			if !app.LastRender.IsZero() && isConfigEqual(configData, app.Config) {
				if b, err := s.readDeviceImage(device.ID, appFullWebpName(app)); err == nil && len(b) > 0 {
					w.Header().Set("Content-Type", "image/webp")
					w.Header().Set("Cache-Control", "no-cache")
					_, _ = w.Write(b)
					return
				}
			}
			width, height := device.Type.CanvasSize()
			if device.Type.Supports2x() {
				width *= 2
				height *= 2
			}
			fps := s.getExternalProviderFPS(provider)
			dwellSecs := 10
			if device != nil {
				dwellSecs = device.GetEffectiveDwellTime(app)
			}
			if dwellSecs <= 0 {
				dwellSecs = 10
			}
			previewDurationMs := min(max(dwellSecs*1000, 5000), 60000)
			req := providers.RenderRequest{
				AppID:        safeAppID,
				Width:        width,
				Height:       height,
				FPS:          fps,
				DurationMs:   previewDurationMs,
				MaxChunkSize: 0, // Unchunked for full browser preview
				Timezone:     device.GetTimezone(),
				Config:       configData,
			}
			renderTimeout := max(30*time.Second, time.Duration(previewDurationMs)*time.Millisecond+15*time.Second)
			ctx, cancel := context.WithTimeout(r.Context(), renderTimeout)
			defer cancel()
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(renderTimeout))

			chunks, err := provider.RenderAppChunks(ctx, req)
			if err != nil || len(chunks) == 0 {
				slog.Error("Preview render failed for external app", "provider", provider.Name(), "app", safeAppID, "error", err)
				http.Error(w, "Render failed", http.StatusInternalServerError)
				return
			}

			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Cache-Control", "no-cache")
			previewBytes := chunks[0].WebPBytes
			if len(chunks[0].FullWebPBytes) > 0 {
				previewBytes = chunks[0].FullWebPBytes
			}
			if _, err := w.Write(previewBytes); err != nil {
				slog.Error("Failed to write image bytes for render config preview", "error", err)
			}
			return
		}

		src, err := s.openAppSource(device.Username, *app.Path)
		if err != nil {
			slog.Error("Failed to open app source", "path", *app.Path, "error", err)
			http.Error(w, "Invalid app path", http.StatusBadRequest)
			return
		}
		defer func() { _ = src.Close() }()

		imgBytes, _, err := s.RenderApp(r.Context(), device, app, src, configData)
		if err != nil {
			slog.Error("Preview render failed", "error", err)
			http.Error(w, "Render failed", http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "image/webp")
		w.Header().Set("Cache-Control", "no-cache")
		if _, err := w.Write(imgBytes); err != nil {
			slog.Error("Failed to write image bytes for render config preview", "error", err)
		}
		return
	}

	if app.Path != nil && s.isExternalAppPath(*app.Path) {
		provider, appID, ok := s.parseExternalAppPath(*app.Path)
		if ok {
			safeAppID, err := sanitizeAppID(appID)
			if err != nil {
				http.Error(w, "Invalid external app ID", http.StatusBadRequest)
				return
			}
			fullName := appFullWebpName(app)
			if b, err := s.readDeviceImage(device.ID, fullName); err == nil && len(b) > 0 {
				s.serveThumbnailBytes(w, r, b)
				return
			}

			// If existing in-memory chunks have FullWebPBytes, serve it directly
			if existing := s.getAppChunks(device.ID, app); len(existing) > 0 && len(existing[0].FullWebPBytes) > 0 {
				s.serveThumbnailBytes(w, r, existing[0].FullWebPBytes)
				return
			}

			// Render on-demand with saved app.Config for the full dwell time window
			width, height := device.Type.CanvasSize()
			if device.Type.Supports2x() {
				width *= 2
				height *= 2
			}
			fps := s.getExternalProviderFPS(provider)
			dwellSecs := 10
			if device != nil {
				dwellSecs = device.GetEffectiveDwellTime(app)
			}
			if dwellSecs <= 0 {
				dwellSecs = 10
			}
			previewDurationMs := min(max(dwellSecs*1000, 5000), 60000)
			req := providers.RenderRequest{
				AppID:        safeAppID,
				Width:        width,
				Height:       height,
				FPS:          fps,
				DurationMs:   previewDurationMs,
				MaxChunkSize: 0, // Unchunked for full browser preview
				Timezone:     device.GetTimezone(),
				Config:       app.Config,
			}
			renderTimeout := max(30*time.Second, time.Duration(previewDurationMs)*time.Millisecond+15*time.Second)
			ctx, cancel := context.WithTimeout(r.Context(), renderTimeout)
			defer cancel()
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(renderTimeout))

			chunks, err := provider.RenderAppChunks(ctx, req)
			if err == nil && len(chunks) > 0 {
				previewBytes := chunks[0].WebPBytes
				if len(chunks[0].FullWebPBytes) > 0 {
					previewBytes = chunks[0].FullWebPBytes
				}
				if webpRoot, err := s.openDeviceImageRoot(device.ID); err == nil {
					_ = webpRoot.WriteFile(fullName, previewBytes, 0644)
					_ = webpRoot.Close()
				}
				s.serveThumbnailBytes(w, r, previewBytes)
				return
			}
		}
		s.sendDefaultImage(w, r, device)
		return
	}

	// Fallback to serving existing file. For pushed apps, appWebpName looks up
	// by installationID (stored in path as "pushed:{installationID}").
	if app.Pushed && s.serveDeviceImage(w, r, id, appWebpName(app)) {
		return
	}

	// Standard app preview - prefer full unchunked animation for browser preview if available,
	// then the primary image, then the pushed subdirectory with iname as fallback.
	for _, name := range []string{appFullWebpName(app), appImageBase(app) + ".webp", pushedWebpName(app.Iname)} {
		if s.serveDeviceImage(w, r, id, name) {
			return
		}
	}
	s.sendDefaultImage(w, r, device)
}

func (s *Server) handlePushPreview(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)
	app := GetApp(r)

	// For pushed apps, serve the existing image directly without rendering
	if app.Pushed && app.Path != nil && strings.HasPrefix(*app.Path, "pushed:") {
		pushedImageName := appWebpName(app)
		imgBytes, err := s.readDeviceImage(device.ID, pushedImageName)
		if err != nil {
			slog.Error("Failed to read pushed image for preview", "device_id", device.ID, "name", pushedImageName, "error", err)
			http.Error(w, "Image not found", http.StatusNotFound)
			return
		}
		// Notify device via Websocket (Broadcaster) - no need to re-save, image already exists
		s.Broadcaster.Notify(device.ID, imgBytes)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Parse Config from Body
	var configBody map[string]any
	if r.Body != nil {
		err := json.NewDecoder(r.Body).Decode(&configBody)
		if err != nil && err != io.EOF {
			http.Error(w, "Invalid JSON", http.StatusBadRequest)
			return
		}
	}

	// Render
	if app.Path == nil || *app.Path == "" {
		http.Error(w, "App path not set", http.StatusBadRequest)
		return
	}

	if provider, appID, ok := s.parseExternalAppPath(*app.Path); ok {
		width, height := device.Type.CanvasSize()
		fps := s.getExternalProviderFPS(provider)
		maxChunkSize := s.GetMaxChunkSizeForDevice(device)
		previewConfig := app.Config
		if configBody != nil {
			previewConfig = configBody
		}
		dwellSecs := 5
		if device != nil {
			dwellSecs = device.GetEffectiveDwellTime(app)
		}
		if dwellSecs <= 0 {
			dwellSecs = 5
		}
		previewDurationMs := min(max(dwellSecs*1000, 5000), 60000)
		maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
		req := providers.RenderRequest{
			AppID:              appID,
			Width:              width,
			Height:             height,
			FPS:                fps,
			DurationMs:         previewDurationMs,
			MaxChunkSize:       maxChunkSize,
			MaxChunkDurationMs: maxChunkDurationMs,
			Timezone:           device.GetTimezone(),
			Config:             previewConfig,
		}
		chunks, err := provider.RenderAppChunks(r.Context(), req)
		if err != nil || len(chunks) == 0 {
			slog.Error("Preview render failed for external app", "provider", provider.Name(), "app", appID, "error", err)
			http.Error(w, "Render failed", http.StatusInternalServerError)
			return
		}

		isSavedConfig := configBody == nil || isConfigEqual(configBody, app.Config)
		if isSavedConfig {
			// Save app chunks to disk and cache so _full.webp exists for browser preview,
			// and chunk_*.webp exist for hardware playback.
			if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
				slog.Error("Failed to save app chunks on push preview", "device", device.ID, "app", app.Iname, "error", err)
			}

			// If multi-chunk and device is polling HTTP /next, set active chunk sequence
			if len(chunks) > 1 {
				s.armChunkPlayback(device.ID, app.Iname, 0)
			}
		}

		// Single-chunk or draft preview fallback for HTTP device polling
		primaryBytes := chunks[0].WebPBytes
		if len(chunks[0].FullWebPBytes) > 0 && len(chunks[0].FullWebPBytes) <= maxChunkSize {
			primaryBytes = chunks[0].FullWebPBytes
		}
		if err := s.savePushedImage(device.ID, app.Iname, "", primaryBytes); err != nil {
			slog.Warn("Failed to save pushed fallback image", "error", err)
		}

		// Stream preview to WebSocket device
		s.Broadcaster.Notify(device.ID, DevicePreviewMessage{
			App:    app,
			Chunks: chunks,
		})
		w.WriteHeader(http.StatusOK)
		return
	}
	src, err := s.openAppSource(device.Username, *app.Path)
	if err != nil {
		slog.Error("Failed to open app source", "path", *app.Path, "error", err)
		http.Error(w, "Invalid app path", http.StatusBadRequest)
		return
	}
	defer func() { _ = src.Close() }()

	imgBytes, messages, err := s.RenderApp(r.Context(), device, app, src, configBody)
	if err != nil {
		slog.Error("Preview render failed", "error", err)
		http.Error(w, "Render failed", http.StatusInternalServerError)
		return
	}
	for _, msg := range messages {
		slog.Debug("Preview render message", "message", msg)
	}

	// If animation exceeds hardware chunk size budget, partition into chunks for preview
	maxChunkSize := s.GetMaxChunkSizeForDevice(device)
	if maxChunkSize > 0 && len(imgBytes) > maxChunkSize {
		maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
		dwellSecs := 5
		if device != nil {
			dwellSecs = device.GetEffectiveDwellTime(app)
		}
		chunks, chunkErr := chunker.SplitWebPBytesIntoChunks(imgBytes, maxChunkSize, maxChunkDurationMs, dwellSecs*1000)
		if chunkErr == nil && len(chunks) > 1 {
			// Save chunk 0 as the ephemeral push image (safely fits within device buffer limit)
			if err := s.savePushedImage(device.ID, app.Iname, "", chunks[0].WebPBytes); err != nil {
				http.Error(w, "Failed to push preview", http.StatusInternalServerError)
				return
			}

			s.Broadcaster.Notify(device.ID, DevicePreviewMessage{
				App:    app,
				Chunks: chunks,
			})
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	// Push preview image to device (ephemeral)
	if err := s.savePushedImage(device.ID, app.Iname, "", imgBytes); err != nil {
		http.Error(w, "Failed to push preview", http.StatusInternalServerError)
		return
	}

	// Notify device via Websocket (Broadcaster)
	s.Broadcaster.Notify(device.ID, imgBytes)

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)
	app := GetApp(r)

	err := s.DB.Transaction(func(tx *gorm.DB) error {
		// Unpin if pinned
		if device.PinnedApp != nil && *device.PinnedApp == app.Iname {
			if _, err := gorm.G[data.Device](tx).Where("id = ?", device.ID).Update(r.Context(), "pinned_app", nil); err != nil {
				return err
			}
		}

		// Unset Night Mode App if it matches
		if device.NightModeApp == app.Iname {
			if _, err := gorm.G[data.Device](tx).Where("id = ?", device.ID).Update(r.Context(), "night_mode_app", ""); err != nil {
				return err
			}
		}

		// Delete App
		if err := deleteOAuthTokensForApp(r.Context(), tx, app); err != nil {
			return err
		}
		if _, err := gorm.G[data.App](tx).Where("id = ?", app.ID).Delete(r.Context()); err != nil {
			return err
		}
		return nil
	})

	if err != nil {
		slog.Error("Failed to delete app", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Clean up webp (outside transaction, as file system ops can't be rolled back easily)
	webpRoot, err := s.openDeviceImageRoot(device.ID)
	if err != nil {
		slog.Error("Failed to open device webp directory for app delete cleanup", "device_id", device.ID, "error", err)
		// Don't error out the request if file cleanup fails, but log it
	} else {
		removeAppWebps(webpRoot, app.Iname)
		_ = webpRoot.Close()
		s.cleanupAppChunks(device.ID, app)
	}

	// Invalidate chunk cache and current device chunk playback for this app
	s.invalidateAppChunks(device.ID, app.Iname)
	s.endChunkPlaybackOf(device.ID, app.Iname)

	// Notify Dashboard
	// We need the user to notify. GetUser(r) gets it from context.
	user := GetUser(r)
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleTogglePin(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	app := GetApp(r)

	// Logic
	newPinned := app.Iname
	if device.PinnedApp != nil && *device.PinnedApp == app.Iname {
		newPinned = ""
	}

	if newPinned == "" {
		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(r.Context(), "pinned_app", nil); err != nil {
			slog.Error("Failed to unpin app", "error", err)
		}
	} else {
		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(r.Context(), "pinned_app", newPinned); err != nil {
			slog.Error("Failed to pin app", "error", err)
		}
	}

	// Notify Dashboard
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleToggleEnabled(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	app := GetApp(r)

	app.Enabled = !app.Enabled
	if _, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).Update(r.Context(), "enabled", app.Enabled); err != nil {
		slog.Error("Failed to toggle enabled", "error", err)
		http.Error(w, "Failed to toggle enabled status", http.StatusInternalServerError)
		return
	}

	// Notify Dashboard
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: app.DeviceID})

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleMoveApp(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	targetApp := GetApp(r)
	direction := r.FormValue("direction")

	// Sort
	appsList := slices.Clone(device.Apps)
	sort.Slice(appsList, func(i, j int) bool {
		return appsList[i].Order < appsList[j].Order
	})

	idx := -1
	for i, app := range appsList {
		if app.Iname == targetApp.Iname {
			idx = i
			break
		}
	}

	if idx == -1 {
		http.Error(w, "App not found in sorted list", http.StatusInternalServerError)
		return
	}

	switch direction {
	case "up":
		if idx > 0 {
			appsList[idx], appsList[idx-1] = appsList[idx-1], appsList[idx]
		}
	case "down":
		if idx < len(appsList)-1 {
			appsList[idx], appsList[idx+1] = appsList[idx+1], appsList[idx]
		}
	case "top":
		if idx > 0 {
			app := appsList[idx]
			// Shift others down
			copy(appsList[1:idx+1], appsList[0:idx])
			appsList[0] = app
		}
	case "bottom":
		if idx < len(appsList)-1 {
			app := appsList[idx]
			// Shift others up
			copy(appsList[idx:len(appsList)-1], appsList[idx+1:])
			appsList[len(appsList)-1] = app
		}
	}

	// Save new order
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		for i := range appsList {
			if appsList[i].Order != i {
				if _, err := gorm.G[data.App](tx).Where("id = ?", appsList[i].ID).Update(r.Context(), "order", i); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		slog.Error("Failed to update app order", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Notify Dashboard
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDuplicateApp(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	originalApp := GetApp(r)

	// insertAfter is implicitly true for simple duplication
	if err := s.performAppDuplication(r.Context(), user, device, originalApp, device, originalApp.Iname, true); err != nil {
		slog.Error("Failed to duplicate app", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Notify Dashboard
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleDuplicateAppToDevice(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)

	sourceDeviceID := r.PathValue("source_device_id")
	targetDeviceID := r.PathValue("id")
	iname := r.PathValue("iname")

	targetIname := r.FormValue("target_iname")
	insertAfterStr := r.FormValue("insert_after")
	insertAfter := insertAfterStr == "true"

	if sourceDeviceID == "" || targetDeviceID == "" || iname == "" {
		http.Error(w, "Missing required parameters", http.StatusBadRequest)
		return
	}

	var sourceDevice *data.Device
	var targetDevice *data.Device
	var originalApp *data.App

	// Find source and target devices
	for i := range user.Devices {
		if user.Devices[i].ID == sourceDeviceID {
			sourceDevice = &user.Devices[i]
		}
		if user.Devices[i].ID == targetDeviceID {
			targetDevice = &user.Devices[i]
		}
	}

	if sourceDevice == nil {
		http.Error(w, "Source device not found", http.StatusNotFound)
		return
	}
	if targetDevice == nil {
		http.Error(w, "Target device not found", http.StatusNotFound)
		return
	}

	// Find the original app on the source device
	for i := range sourceDevice.Apps {
		if sourceDevice.Apps[i].Iname == iname {
			originalApp = sourceDevice.Apps[i]
			break
		}
	}

	if originalApp == nil {
		http.Error(w, "Source app not found on device", http.StatusNotFound)
		return
	}

	if err := s.performAppDuplication(r.Context(), user, sourceDevice, originalApp, targetDevice, targetIname, insertAfter); err != nil {
		slog.Error("Failed to duplicate app", "error", err)
		http.Error(w, fmt.Sprintf("Failed to duplicate app: %v", err), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("OK")); err != nil {
		slog.Error("Failed to write OK response", "error", err)
	}
}

func (s *Server) handleReorderApps(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)
	draggedIname := r.FormValue("dragged_iname")
	targetIname := r.FormValue("target_iname")
	insertAfter := r.FormValue("insert_after") == "true"

	appsList := slices.Clone(device.Apps)
	sort.Slice(appsList, func(i, j int) bool {
		return appsList[i].Order < appsList[j].Order
	})

	draggedIdx := -1
	targetIdx := -1

	for i, app := range appsList {
		if app.Iname == draggedIname {
			draggedIdx = i
		}
		if app.Iname == targetIname {
			targetIdx = i
		}
	}

	if draggedIdx == -1 || targetIdx == -1 {
		http.Error(w, "App not found", http.StatusBadRequest)
		return
	}

	app := appsList[draggedIdx]
	appsList = append(appsList[:draggedIdx], appsList[draggedIdx+1:]...)

	if draggedIdx < targetIdx {
		targetIdx--
	}

	if insertAfter {
		targetIdx++
	}

	if targetIdx >= len(appsList) {
		appsList = append(appsList, app)
	} else {
		appsList = append(appsList[:targetIdx+1], appsList[targetIdx:]...)
		appsList[targetIdx] = app
	}

	// Save new order
	err := s.DB.Transaction(func(tx *gorm.DB) error {
		for i := range appsList {
			if appsList[i].Order != i {
				if _, err := gorm.G[data.App](tx).Where("id = ?", appsList[i].ID).Update(r.Context(), "order", i); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		slog.Error("Failed to update app order", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Notify Dashboard
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleUploadAppGet(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	s.renderTemplate(w, r, "uploadapp", TemplateData{User: user, Device: device})
}

func (s *Server) handleUploadAppPost(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	if err := r.ParseMultipartForm(10 << 20); err != nil {
		http.Error(w, "File too large", http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "File required", http.StatusBadRequest)
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			slog.Error("Failed to close uploaded file", "error", err)
		}
	}()

	filename := filepath.Base(header.Filename)
	ext := filepath.Ext(filename)
	if ext != ".star" && ext != ".webp" && ext != ".zip" {
		http.Error(w, "Invalid file type", http.StatusBadRequest)
		return
	}

	appName := strings.TrimSuffix(filename, ext)

	if err := validateUploadName(appName); err != nil {
		slog.Warn("Rejected upload with invalid app name", "filename", filename, "error", err)
		http.Error(w, "Invalid app name", http.StatusBadRequest)
		return
	}

	// Handle zip files specifically
	if ext == ".zip" {
		if err := s.handleZipUpload(w, r, user, device, file, header, appName); err != nil {
			slog.Error("Failed to handle zip upload", "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
		return
	}

	appsRoot, err := s.openUserAppsRoot(user.Username)
	if err != nil {
		slog.Error("Failed to open user apps dir", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = appsRoot.Close() }()

	if err := appsRoot.MkdirAll(appName, 0755); err != nil {
		slog.Error("Failed to create app dir", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	dstPath := path.Join(appName, filename)
	dst, err := appsRoot.Create(dstPath)
	if err != nil {
		slog.Error("Failed to create dest file", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer func() {
		if err := dst.Close(); err != nil {
			slog.Error("Failed to close destination file", "error", err)
		}
	}()

	if _, err := io.Copy(dst, file); err != nil {
		slog.Error("Failed to copy file", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	_ = dst.Sync()

	switch ext {
	case ".star":
		imgBytes, _, err := s.renderUploadedApp(r.Context(), device, appsRoot, dstPath)

		if err == nil && len(imgBytes) > 0 {
			previewPath := path.Join(appName, appName+".webp")
			if err := appsRoot.WriteFile(previewPath, imgBytes, 0644); err != nil {
				slog.Error("Failed to write preview image", "error", err)
			}
		} else {
			slog.Error("Failed to render preview", "error", err)
		}
	}

	http.Redirect(w, r, fmt.Sprintf("/devices/%s/addapp", device.ID), http.StatusSeeOther)
}

// validateUploadName checks that an uploaded app's name can be used as its directory.
// It must be a single path component and must not start with a dot, so it can't
// refer to the apps directory itself or its parent.
func validateUploadName(appName string) error {
	if strings.TrimSpace(appName) == "" || strings.HasPrefix(appName, ".") || !isSinglePathComponent(appName) {
		return fmt.Errorf("invalid app name %q", appName)
	}
	return nil
}

// openUserAppsRoot opens the user's directory of uploaded apps, creating it if needed.
func (s *Server) openUserAppsRoot(username string) (*os.Root, error) {
	if !isSinglePathComponent(username) {
		return nil, fmt.Errorf("invalid username for apps directory: %q", username)
	}

	dataRoot, err := os.OpenRoot(s.DataDir)
	if err != nil {
		return nil, fmt.Errorf("opening data dir: %w", err)
	}
	defer func() { _ = dataRoot.Close() }()

	dir := path.Join("users", username, "apps")
	if err := dataRoot.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	return dataRoot.OpenRoot(dir)
}

func (s *Server) parseManifest(root *os.Root) (string, error) {
	data, err := root.ReadFile("manifest.yaml")
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("Failed to read manifest.yaml", "error", err)
		}
		return "", nil // No manifest or read failed, continue with default name
	}

	var m apps.Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		slog.Warn("Failed to parse manifest.yaml", "error", err)
		return "", nil
	}

	if m.PackageName != "" && packageNameRegex.MatchString(m.PackageName) {
		return m.PackageName, nil
	}
	return "", nil
}

func (s *Server) handleZipUpload(w http.ResponseWriter, r *http.Request, user *data.User, device *data.Device, file io.Reader, header *multipart.FileHeader, appName string) error {
	tmpDir := s.GetTmpDir()

	// Save the zip file temporarily
	tempZip, err := os.CreateTemp(tmpDir, "upload-*.zip")
	if err != nil {
		slog.Error("Failed to create temp zip file", "error", err)
		return err
	}
	defer func() {
		if err := os.Remove(tempZip.Name()); err != nil {
			slog.Error("Failed to remove temp zip file", "error", err)
		}
	}()

	if _, err := io.Copy(tempZip, file); err != nil {
		slog.Error("Failed to write temp zip file", "error", err)
		if cerr := tempZip.Close(); cerr != nil {
			slog.Error("Failed to close temp zip file after error", "error", cerr)
		}
		return err
	}
	if err := tempZip.Close(); err != nil {
		slog.Error("Failed to close temp zip file", "error", err)
		return err
	}

	// Create a temp dir for extraction
	tempExtractDir, err := os.MkdirTemp(tmpDir, "app-extract-*")
	if err != nil {
		slog.Error("Failed to create temp extract dir", "error", err)
		return err
	}
	defer func() {
		if err := os.RemoveAll(tempExtractDir); err != nil {
			slog.Error("Failed to remove temp extract dir", "error", err)
		}
	}()

	extractRoot, err := os.OpenRoot(tempExtractDir)
	if err != nil {
		slog.Error("Failed to open temp extract dir", "error", err)
		return err
	}
	defer func() { _ = extractRoot.Close() }()

	// Unzip contents to temp dir
	if err := unzip(tempZip.Name(), extractRoot); err != nil {
		slog.Error("Failed to unzip file", "error", err)
		return err
	}

	if parsedName, _ := s.parseManifest(extractRoot); parsedName != "" {
		appName = parsedName
	}

	// Validate again, since the manifest may have changed appName
	if err := validateUploadName(appName); err != nil {
		slog.Warn("Rejected zip upload with invalid app name", "app_name", appName, "error", err)
		return err
	}

	// Replace existing directory
	appsRoot, err := s.openUserAppsRoot(user.Username)
	if err != nil {
		slog.Error("Failed to open user apps dir", "error", err)
		return err
	}
	defer func() { _ = appsRoot.Close() }()

	if err := appsRoot.RemoveAll(appName); err != nil {
		slog.Error("Failed to remove existing app dir", "app_name", appName, "error", err)
		return err
	}
	if err := appsRoot.MkdirAll(appName, 0755); err != nil {
		slog.Error("Failed to create app dir", "error", err)
		return err
	}

	// Copy the extracted files into the app dir
	if err := copyToRoot(appsRoot, appName, extractRoot.FS()); err != nil {
		slog.Error("Failed to copy extracted files", "error", err)
		return err
	}

	s.generatePreview(r.Context(), device, appsRoot, appName)

	http.Redirect(w, r, fmt.Sprintf("/devices/%s/addapp", device.ID), http.StatusSeeOther)
	return nil
}

// generatePreview makes sure the uploaded app in appsRoot has an "<appName>.webp" preview.
func (s *Server) generatePreview(ctx context.Context, device *data.Device, appsRoot *os.Root, appName string) {
	entries, err := fs.ReadDir(appsRoot.FS(), appName)
	if err != nil {
		slog.Error("Failed to read app dir for preview generation", "app_name", appName, "error", err)
		return
	}

	// Check for a .webp preview image to copy
	previewName := appName + ".webp"
	var webpName string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".webp") {
			if webpName == "" || entry.Name() == previewName {
				webpName = entry.Name()
			}
		}
	}

	// Note: The UI expects [AppName].webp in the app dir
	previewPath := path.Join(appName, previewName)
	switch webpName {
	case previewName:
		// Already in place
	case "":
		// If no webp, try to render the app directory
		imgBytes, _, err := s.renderUploadedApp(ctx, device, appsRoot, appName)
		if err == nil && len(imgBytes) > 0 {
			if err := appsRoot.WriteFile(previewPath, imgBytes, 0644); err != nil {
				slog.Error("Failed to write preview image", "error", err)
			}
		} else {
			slog.Error("Failed to render preview", "error", err)
		}
	default:
		if err := copyFileToRoot(appsRoot, previewPath, appsRoot.FS(), path.Join(appName, webpName)); err != nil {
			slog.Error("Failed to copy preview image from zip", "error", err)
		}
	}
}

// copyToRoot copies the contents of src into the directory dir within root.
func copyToRoot(root *os.Root, dir string, src fs.FS) error {
	return fs.WalkDir(src, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		dst := path.Join(dir, name)
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			return root.MkdirAll(dst, info.Mode().Perm())
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			// Skip symlinks for safety
			return nil
		}

		return copyFileToRoot(root, dst, src, name)
	})
}

// copyFileToRoot copies the file srcName in src to dst within root.
func copyFileToRoot(root *os.Root, dst string, src fs.FS, srcName string) (err error) {
	in, err := src.Open(srcName)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := root.Create(dst)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()

	_, err = io.Copy(out, in)
	return err
}

// unzip extracts the zip file at src into dest. Entries that would escape dest are an error.
func unzip(src string, dest *os.Root) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer func() {
		if err := r.Close(); err != nil {
			slog.Error("Failed to close zip reader", "error", err)
		}
	}()
	for _, f := range r.File {
		fpath := path.Clean(f.Name)

		if f.FileInfo().IsDir() {
			// Zips made without Unix permissions can yield directories we couldn't write into.
			if err := dest.MkdirAll(fpath, f.Mode().Perm()|0700); err != nil {
				return err
			}
			continue
		}

		if err = dest.MkdirAll(path.Dir(fpath), 0755); err != nil {
			return err
		}

		outFile, err := dest.OpenFile(fpath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, f.Mode().Perm())
		if err != nil {
			return err
		}

		rc, err := f.Open()
		if err != nil {
			// Ensure outFile is closed if rc.Open() fails
			if closeErr := outFile.Close(); closeErr != nil {
				slog.Error("Failed to close extracted file after rc.Open() failed", "error", closeErr)
			}
			return err
		}

		_, err = io.Copy(outFile, rc)
		copyErr := err // Preserve copy error

		// Attempt to close both files, logging errors if they occur
		outFileCloseErr := outFile.Close()
		rcCloseErr := rc.Close()

		// Prioritize copy error
		if copyErr != nil {
			if outFileCloseErr != nil {
				slog.Error("Failed to close extracted file after copy error", "error", outFileCloseErr)
			}
			if rcCloseErr != nil {
				slog.Error("Failed to close zip file reader after copy error", "error", rcCloseErr)
			}
			return copyErr
		}

		// If copy was successful, return close errors if any
		if outFileCloseErr != nil {
			return outFileCloseErr
		}
		if rcCloseErr != nil {
			return rcCloseErr
		}
	}
	return nil
}

func (s *Server) handleDeleteUpload(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	filename := filepath.Base(r.PathValue("filename"))

	user := GetUser(r)

	// user.Devices is already preloaded by RequireLogin -> RequireDevice -> RequireUser, but GetUser in current implementation doesn't preload.
	// We need to fetch user with devices and apps here.
	userWithDevices, err := gorm.G[data.User](s.DB).Preload("Devices.Apps", nil).Where("username = ?", user.Username).First(r.Context())
	if err != nil {
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}

	inUse := false
	for _, dev := range userWithDevices.Devices {
		for _, app := range dev.Apps {
			if app.Path != nil && filepath.Base(*app.Path) == filename {
				inUse = true
				break
			}
		}
		if inUse {
			break
		}
	}

	if inUse {
		s.flashAndRedirect(w, r, fmt.Sprintf("Cannot delete %s because it is installed on a device.", filename), fmt.Sprintf("/devices/%s/addapp", id), http.StatusSeeOther)
		return
	}

	// Names like ".." and ".star" would otherwise resolve to the apps directory
	// itself and remove all of the user's uploads.
	appName := strings.TrimSuffix(filename, filepath.Ext(filename))
	if err := validateUploadName(appName); err != nil {
		slog.Warn("Rejected invalid upload name in delete", "filename", filename, "error", err)
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	appsRoot, err := s.openUserAppsRoot(userWithDevices.Username)
	if err != nil {
		slog.Error("Failed to open user apps dir", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = appsRoot.Close() }()

	if err := appsRoot.RemoveAll(appName); err != nil {
		slog.Error("Failed to remove app upload dir", "app_name", appName, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, fmt.Sprintf("/devices/%s/addapp", id), http.StatusSeeOther)
}

func (s *Server) performAppDuplication(ctx context.Context, user *data.User, sourceDevice *data.Device, originalApp *data.App, targetDevice *data.Device, targetAppIname string, insertAfter bool) error {
	newIname, err := generateUniqueIname(s.DB, targetDevice.ID)
	if err != nil {
		return fmt.Errorf("failed to generate unique iname: %w", err)
	}

	duplicatedApp := *originalApp
	duplicatedApp.ID = 0
	duplicatedApp.DeviceID = targetDevice.ID
	duplicatedApp.Iname = newIname
	duplicatedApp.LastRender = time.Time{}
	duplicatedApp.Order = 0 // Will be set later
	duplicatedApp.AutoPin = false
	duplicatedApp.LastSoundRequestID = "" // the copy hasn't played any app-requested sound yet

	if originalApp.Config != nil {
		newConfig := make(data.JSONMap)
		maps.Copy(newConfig, originalApp.Config)
		duplicatedApp.Config = newConfig
	}

	// Pushed Apps: We don't have a source file, but we have a pushed image.
	// Non-Pushed Apps: We reference the existing path (no copy).
	if !originalApp.Pushed && originalApp.Path != nil && *originalApp.Path != "" {
		duplicatedApp.Pushed = false
		pathCopy := *originalApp.Path
		duplicatedApp.Path = &pathCopy
	}

	// Determine new order and insert into DB using transaction
	err = s.DB.Transaction(func(tx *gorm.DB) error {
		// Fetch current apps for target device to ensure up-to-date order
		currentApps, err := gorm.G[data.App](tx).Where("device_id = ?", targetDevice.ID).Order(clause.OrderByColumn{Column: clause.Column{Name: "order"}, Desc: false}).Find(ctx)
		if err != nil {
			return err
		}

		// Calculate insertion order
		insertOrder := 0
		if len(currentApps) > 0 {
			insertOrder = currentApps[len(currentApps)-1].Order + 1 // Default append
		}

		if targetAppIname != "" {
			for _, app := range currentApps {
				if app.Iname == targetAppIname {
					if insertAfter {
						insertOrder = app.Order + 1
					} else {
						insertOrder = app.Order
					}
					break
				}
			}
		}

		duplicatedApp.Order = insertOrder
		if err := gorm.G[data.App](tx).Create(ctx, &duplicatedApp); err != nil {
			return err
		}

		// Efficient SQL update for subsequent apps
		if _, err := gorm.G[data.App](tx).
			Where("device_id = ? AND id != ?", targetDevice.ID, duplicatedApp.ID).
			Where(gorm.Expr("? >= ?", clause.Column{Name: "order"}, insertOrder)).
			Update(ctx, "order", gorm.Expr("? + ?", clause.Column{Name: "order"}, 1)); err != nil {
			return err
		}

		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to save duplicated app: %w", err)
	}

	// Reload app to ensure ID is set
	reloaded, err := gorm.G[data.App](s.DB).Where("device_id = ? AND iname = ?", targetDevice.ID, newIname).First(ctx)
	if err != nil {
		return fmt.Errorf("failed to reload duplicated app: %w", err)
	}
	duplicatedApp = reloaded

	// Pushed App Image Copying
	if originalApp.Pushed {
		sourceName := pushedWebpName(originalApp.Iname)
		if b, err := s.readDeviceImage(sourceDevice.ID, sourceName); err == nil {
			if err := s.writeDeviceImage(targetDevice.ID, pushedWebpName(newIname), b); err != nil {
				slog.Error("Failed to copy pushed image", "source", sourceName, "target_device", targetDevice.ID, "error", err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			slog.Error("Failed to read source pushed image", "device_id", sourceDevice.ID, "name", sourceName, "error", err)
		}
	}
	if duplicatedApp.Path != nil && s.isExternalAppPath(*duplicatedApp.Path) {
		appCopy := duplicatedApp
		devCopy := *targetDevice
		userCopy := *user
		s.backgroundRenders.Go(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.possiblyRender(bgCtx, &appCopy, &devCopy, &userCopy)
		})
	} else {
		s.possiblyRender(ctx, &duplicatedApp, targetDevice, user)
	}

	return nil
}
