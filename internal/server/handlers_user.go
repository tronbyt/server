package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tronbyt-server/internal/data"
	"tronbyt-server/internal/gitutils"
	"tronbyt-server/internal/legacy"

	"github.com/nicksnyder/go-i18n/v2/i18n"
	"gorm.io/gorm"
)

type settingsDebugAppRefreshResponse struct {
	Config          map[string]any `json:"config"`
	RenderMessages  []string       `json:"renderMessages"`
	Status          string         `json:"status"`
	RenderAttempted bool           `json:"renderAttempted"`
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	slog.Debug("handleIndex called")
	user := GetUser(r)

	targetDeviceID := r.URL.Query().Get("device_id")
	partial := r.URL.Query().Get("partial")

	// Filter devices if targetDeviceID is set, otherwise use all
	var devices []data.Device
	if targetDeviceID != "" {
		for i := range user.Devices {
			if user.Devices[i].ID == targetDeviceID {
				// This creates a new slice that points to the original device, avoiding a copy.
				devices = user.Devices[i : i+1]
				break
			}
		}
	} else {
		devices = user.Devices
	}

	for i := range devices {
		device := &devices[i]
		slog.Debug("handleIndex device", "id", device.ID, "apps_count", len(device.Apps))
	}

	// Build lightweight device list for "Copy to" dropdown
	allDevices := make([]DeviceSummary, len(user.Devices))
	for i, d := range user.Devices {
		allDevices[i] = DeviceSummary{ID: d.ID, Name: d.Name}
	}

	// Devices: filtered list for rendering, AllDevices: lightweight list for "Copy to" dropdown
	tmplData := TemplateData{User: user, Devices: devices, AllDevices: allDevices}
	for i := range devices {
		if v := s.FirmwareUpdateForDevice(&devices[i]); v != "" {
			if tmplData.FirmwareUpdates == nil {
				tmplData.FirmwareUpdates = make(map[string]string)
			}
			tmplData.FirmwareUpdates[devices[i].ID] = v
		}
	}
	if partial == "device_card" && len(devices) == 1 {
		tmplData.Partial = "device_card"
		tmplData.Item = &devices[0]
	}

	s.renderTemplate(w, r, "index", tmplData)
}

// handleAdminIndex renders the primary server administration dashboard.
func (s *Server) handleAdminIndex(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	users, err := gorm.G[data.User](s.DB).
		Preload("Devices", func(db gorm.PreloadBuilder) error {
			db.Order("name ASC")
			return nil
		}).
		Preload("Devices.Apps", orderedAppsPreload).
		Find(r.Context())
	if err != nil {
		slog.Error("Failed to list users", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	customSounds, _ := s.GetCustomSounds()

	// We need to inject the current admin user into TemplateData for the header/nav
	s.renderTemplate(w, r, "settings_admin", TemplateData{
		User:                 user,
		Users:                users,
		SettingsSection:      "admin",
		UsageSharing:         s.usageSharingStatus(),
		OIDCEnabled:          s.Config.OIDCEnabled,
		OIDCIssuerURL:        s.Config.OIDCIssuerURL,
		OIDCClientID:         s.Config.OIDCClientID,
		OIDCClientSecret:     s.Config.OIDCClientSecret,
		OIDCAdditionalScopes: s.Config.OIDCAdditionalScopes,
		OIDCAllowAutoCreate:  s.Config.OIDCAllowAutoCreate,
		OIDCUsernameClaim:    s.Config.OIDCUsernameClaim,
		OIDCAdminGroupClaim:  s.Config.OIDCAdminGroupClaim,
		OIDCAdminGroupValue:  s.Config.OIDCAdminGroupValue,
		DefaultSounds:        GetDefaultSounds(),
		CustomSounds:         customSounds,
	})
}

// handleSettingsDebugGet shows stored pixlet render debug output for installed apps.
func (s *Server) handleSettingsDebugGet(w http.ResponseWriter, r *http.Request) {
	user, ok := s.loadSettingsUser(r)
	if !ok {
		s.redirectToLogin(w, r)
		return
	}

	users, err := s.loadUsersForRenderDebug(r.Context(), user)
	if err != nil {
		slog.Error("Failed to load apps for render debug", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.renderTemplate(w, r, "settings_debug", TemplateData{
		User:            user,
		Users:           users,
		SettingsSection: "debug",
	})
}

func (s *Server) loadUsersForRenderDebug(ctx context.Context, viewer *data.User) ([]data.User, error) {
	preloads := func(db gorm.PreloadBuilder) error {
		db.Order("name ASC")
		return nil
	}
	if viewer.IsAdmin {
		return gorm.G[data.User](s.DB).
			Preload("Devices", preloads).
			Preload("Devices.Apps", orderedAppsPreload).
			Order("username ASC").
			Find(ctx)
	}
	u, err := gorm.G[data.User](s.DB).
		Preload("Devices", preloads).
		Preload("Devices.Apps", orderedAppsPreload).
		Where("username = ?", viewer.Username).
		First(ctx)
	if err != nil {
		return nil, err
	}
	return []data.User{u}, nil
}

func (s *Server) handleSettingsDebugAppRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	viewer, ok := s.loadSettingsUser(r)
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	deviceID := r.PathValue("id")
	iname := r.PathValue("iname")
	device, app, owner, err := s.loadDeviceAppForSettingsDebug(r.Context(), viewer, deviceID, iname)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		if errors.Is(err, errSettingsDebugForbidden) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		slog.Error("Failed to load app for debug refresh", "device", deviceID, "iname", iname, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	renderAttempted := s.forceRefreshAppRender(r.Context(), app, device, owner)

	refreshed, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).First(r.Context())
	if err != nil {
		slog.Error("Failed to reload app after debug refresh", "app", app.ID, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	localizer := s.getLocalizer(r)
	resp := settingsDebugAppRefreshResponse{
		Config:          refreshed.Config,
		RenderMessages:  refreshed.RenderMessages,
		Status:          appRenderDebugStatus(localizer, &refreshed),
		RenderAttempted: renderAttempted,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("Failed to encode debug refresh response", "error", err)
	}
}

var errSettingsDebugForbidden = errors.New("settings debug forbidden")

func (s *Server) loadDeviceAppForSettingsDebug(ctx context.Context, viewer *data.User, deviceID, iname string) (*data.Device, *data.App, *data.User, error) {
	device, err := gorm.G[data.Device](s.DB).
		Preload("Apps", orderedAppsPreload).
		Where("id = ?", deviceID).
		First(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if viewer.Username != device.Username && !viewer.IsAdmin {
		return nil, nil, nil, errSettingsDebugForbidden
	}

	var app *data.App
	for _, candidate := range device.Apps {
		if candidate.Iname == iname {
			app = candidate
			break
		}
	}
	if app == nil {
		return nil, nil, nil, gorm.ErrRecordNotFound
	}

	owner, err := gorm.G[data.User](s.DB).Where("username = ?", device.Username).First(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	return &device, app, &owner, nil
}

func (s *Server) forceRefreshAppRender(ctx context.Context, app *data.App, device *data.Device, owner *data.User) bool {
	if app.Pushed {
		return false
	}
	if _, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).Update(ctx, "LastRender", time.Time{}); err != nil {
		slog.Error("Failed to reset last render for debug refresh", "app", app.ID, "error", err)
		return false
	}
	fresh, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).First(ctx)
	if err != nil {
		slog.Error("Failed to reload app before debug refresh render", "app", app.ID, "error", err)
		return false
	}
	return s.possiblyRender(ctx, &fresh, device, owner)
}

func appRenderDebugStatus(localizer *i18n.Localizer, app *data.App) string {
	if app.LastRender.IsZero() {
		return tmplT(localizer, "Not rendered yet")
	}
	if app.EmptyLastRender {
		ref := app.LastRender
		if app.LastSuccessfulRender != nil {
			ref = *app.LastSuccessfulRender
		}
		return tmplT(localizer, "No output for:") + " " + tmplTimeSince(localizer, ref)
	}
	return tmplT(localizer, "Last:") + " " + tmplTimeAgo(localizer, app.LastRender) +
		" (" + tmplT(localizer, "in") + " " + tmplDuration(app.LastRenderDur) + ")"
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	targetUsername := r.PathValue("username")
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if targetUsername == user.Username {
		http.Error(w, "Cannot delete yourself", http.StatusBadRequest)
		return
	}

	targetUser, err := gorm.G[data.User](s.DB).Preload("Devices", nil).Where("username = ?", targetUsername).First(r.Context())
	if err != nil {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	// Clean up files
	for _, d := range targetUser.Devices {
		if !isSinglePathComponent(d.ID) {
			// Devices created by older versions may have an empty ID.
			slog.Warn("Skipping webp cleanup for device with unsafe ID", "device_id", d.ID)
			continue
		}
		deviceWebpDir, err := s.ensureDeviceImageDir(d.ID)
		if err != nil {
			slog.Error("Failed to get device webp directory for deletion", "device_id", d.ID, "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if err := os.RemoveAll(deviceWebpDir); err != nil {
			slog.Error("Failed to remove device webp directory", "device_id", d.ID, "error", err)
		}
	}
	// Only remove the directory when the stored username is a single path component.
	if isSinglePathComponent(targetUsername) {
		userAppsDir := filepath.Join(s.DataDir, "users", targetUsername)
		if err := os.RemoveAll(userAppsDir); err != nil {
			slog.Error("Failed to remove user apps directory", "username", targetUsername, "error", err)
		}
	} else {
		slog.Warn("Skipping removal of user directory for unsafe username", "username", targetUsername)
	}

	err = s.DB.Transaction(func(tx *gorm.DB) error {
		// 1. Delete Apps for all user's devices
		deviceIDs := make([]string, 0, len(targetUser.Devices))
		for _, d := range targetUser.Devices {
			deviceIDs = append(deviceIDs, d.ID)
		}
		if err := deleteOAuthTokensForDevices(r.Context(), tx, deviceIDs); err != nil {
			return err
		}
		if len(deviceIDs) > 0 {
			if _, err := gorm.G[data.App](tx).Where("device_id IN ?", deviceIDs).Delete(r.Context()); err != nil {
				return err
			}
		}

		// 2. Delete Devices
		if _, err := gorm.G[data.Device](tx).Where("username = ?", targetUsername).Delete(r.Context()); err != nil {
			return err
		}

		// 3. Delete Credentials
		if _, err := gorm.G[data.WebAuthnCredential](tx).Where("user_id = ?", targetUsername).Delete(r.Context()); err != nil {
			return err
		}

		// 4. Delete OAuth clients the user owns, with the tokens issued through them
		ownedClients, err := gorm.G[data.OAuthClient](tx).Where("owner_username = ?", targetUsername).Find(r.Context())
		if err != nil {
			return err
		}
		clientIDs := make([]string, 0, len(ownedClients))
		for _, c := range ownedClients {
			clientIDs = append(clientIDs, c.ID)
		}
		if err := deleteOAuthClients(r.Context(), tx, clientIDs); err != nil {
			return err
		}

		// 5. Delete User
		if _, err := gorm.G[data.User](tx).Where("username = ?", targetUsername).Delete(r.Context()); err != nil {
			return err
		}
		return nil
	})

	if err != nil {
		slog.Error("Failed to delete user", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/settings/admin", http.StatusSeeOther)
}

func (s *Server) handleAdminUpdateUserEmail(w http.ResponseWriter, r *http.Request) {
	targetUsername := r.PathValue("username")
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	targetUser, err := gorm.G[data.User](s.DB).Where("username = ?", targetUsername).First(r.Context())
	if err != nil {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	email := strings.TrimSpace(r.FormValue("email"))
	if email == "" {
		targetUser.Email = nil
	} else {
		targetUser.Email = &email
	}

	updates := data.User{Email: targetUser.Email}
	if _, err := gorm.G[data.User](s.DB).Where("username = ?", targetUsername).Select("Email").Updates(r.Context(), updates); err != nil {
		slog.Error("Failed to update user email", "username", targetUsername, "error", err)
		s.flashAndRedirect(w, r, "That email address is already in use.", "/settings/admin", http.StatusSeeOther)
		return
	}

	http.Redirect(w, r, "/settings/admin", http.StatusSeeOther)
}

func (s *Server) handleSetThemePreference(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)

	theme := r.FormValue("theme")
	if theme == "" && r.Header.Get("Content-Type") == "application/json" {
		var req struct {
			Theme string `json:"theme"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			theme = req.Theme
		}
	}

	if theme == "" {
		http.Error(w, "Theme required", http.StatusBadRequest)
		return
	}

	if _, err := gorm.G[data.User](s.DB).Where("username = ?", user.Username).Update(r.Context(), "theme_preference", theme); err != nil {
		slog.Error("Failed to update theme preference", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	if r.Header.Get("Accept") == "application/json" {
		if err := json.NewEncoder(w).Encode(map[string]string{"status": "success"}); err != nil {
			slog.Error("Failed to encode theme preference response", "error", err)
		}
	}
}

func (s *Server) handleSetUserRepo(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)

	repoURL := r.FormValue("app_repo_url")
	// Removing an existing repo is still allowed so users can clean up.
	if repoURL != "" && !s.customAppsAllowed(user) {
		http.Error(w, "Custom apps are disabled on this server", http.StatusForbidden)
		return
	}
	if _, err := gorm.G[data.User](s.DB).Where("username = ?", user.Username).Update(r.Context(), "app_repo_url", repoURL); err != nil {
		slog.Error("Failed to update user repo URL", "error", err)
		s.flashAndRedirect(w, r, "Failed to update repository URL.", "/settings/content", http.StatusSeeOther)
		return
	}

	appsPath := filepath.Join(s.DataDir, "users", user.Username, "repo")
	if repoURL == "" {
		if err := os.RemoveAll(appsPath); err != nil {
			slog.Error("Failed to remove user repo directory", "error", err)
			s.flashAndRedirect(w, r, "Failed to remove user repository. Check server logs.", "/settings/content", http.StatusSeeOther)
			return
		}
	} else {
		if err := gitutils.EnsureRepo(appsPath, repoURL, s.Config.GitHubToken, true, s.Config.MaxRepoSize()); err != nil {
			slog.Error("Failed to sync user repo", "error", err)
			s.flashAndRedirect(w, r, "Failed to sync user repository. Check server logs.", "/settings/content", http.StatusSeeOther)
			return
		}
	}

	s.flashAndRedirect(w, r, "User repository updated successfully.", "/settings/content", http.StatusSeeOther)
}

func (s *Server) handleRefreshUserRepo(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)

	if user.AppRepoURL != "" {
		appsPath := filepath.Join(s.DataDir, "users", user.Username, "repo")
		if err := gitutils.EnsureRepo(appsPath, user.AppRepoURL, s.Config.GitHubToken, true, s.Config.MaxRepoSize()); err != nil {
			slog.Error("Failed to refresh user repo", "error", err)
			s.flashAndRedirect(w, r, "Failed to refresh user repository. Check server logs.", "/settings/content", http.StatusSeeOther)
			return
		}
	}

	s.flashAndRedirect(w, r, "User repository refreshed successfully.", "/settings/content", http.StatusSeeOther)
}

// autoRefreshCustomAppsRepos periodically re-pulls every user's custom apps
// repo, mirroring autoRefreshSystemRepo for the per-user equivalent.
func (s *Server) autoRefreshCustomAppsRepos() {
	if !s.Config.CustomAppsAutoRefresh {
		return
	}

	slog.Info("Scheduled custom apps auto-refresh enabled (every 12h)")

	ticker := time.NewTicker(12 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		if !s.Config.CustomAppsAutoRefresh {
			slog.Info("Custom apps auto-refresh disabled, stopping ticker")
			return
		}
		slog.Info("Performing scheduled custom apps refresh")
		s.refreshAllCustomAppsRepos()
	}
}

// refreshAllCustomAppsRepos re-pulls the custom apps repo for every user that
// has one configured. A failure for one user is logged and does not stop the
// others from refreshing.
func (s *Server) refreshAllCustomAppsRepos() {
	users, err := gorm.G[data.User](s.DB).Where("app_repo_url <> ?", "").Find(context.Background())
	if err != nil {
		slog.Error("Failed to list users with custom apps repos", "error", err)
		return
	}

	for _, user := range users {
		if !s.customAppsAllowed(&user) {
			continue
		}
		appsPath := filepath.Join(s.DataDir, "users", user.Username, "repo")
		if err := gitutils.EnsureRepo(appsPath, user.AppRepoURL, s.Config.GitHubToken, true, s.Config.MaxRepoSize()); err != nil {
			slog.Error("Scheduled refresh of custom apps repo failed", "user", user.Username, "error", err)
		}
	}
}

func (s *Server) handleExportUserConfig(w http.ResponseWriter, r *http.Request) {
	userContext := GetUser(r)

	user, err := gorm.G[data.User](s.DB).
		Preload("Devices", nil).
		Preload("Devices.Apps", nil).
		Preload("Credentials", nil).
		Where("username = ?", userContext.Username).
		First(r.Context())
	if err != nil {
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}

	// Scrub sensitive data
	user.Password = ""
	user.APIKey = ""

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": user.Username + "_config.json"}))

	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(user); err != nil {
		slog.Error("Failed to export user config", "error", err)
	}
}

func (s *Server) handleImportUserConfig(w http.ResponseWriter, r *http.Request) {
	userContext := GetUser(r)

	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "File required", http.StatusBadRequest)
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			slog.Error("Failed to close uploaded config file", "error", err)
		}
	}()

	// Read file content
	content, err := io.ReadAll(file)
	if err != nil {
		slog.Error("Failed to read uploaded file", "error", err)
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	var importedUser data.User

	// Try standard format first
	errStandard := json.Unmarshal(content, &importedUser)
	if errStandard != nil || importedUser.Username == "" {
		// Try legacy format
		var legacyUser legacy.LegacyUser
		if errLegacy := json.Unmarshal(content, &legacyUser); errLegacy == nil && legacyUser.Username != "" {
			slog.Info("Detected legacy user config format")
			// Map LegacyUser to data.User
			importedUser = legacyUser.ToDataUser()
		} else {
			// Both failed
			slog.Error("Failed to decode imported user JSON (both standard and legacy)", "standard_error", errStandard, "legacy_error", errLegacy)
			s.flashAndRedirect(w, r, "Invalid JSON file or unsupported format.", "/settings/admin", http.StatusSeeOther)
			return
		}
	}
	for _, dev := range importedUser.Devices {
		// Device IDs name files and directories, so they must be a single path component.
		if !isSinglePathComponent(dev.ID) || strings.ContainsRune(dev.ID, 0) {
			slog.Error("Imported device has an invalid ID", "device", dev.Name, "id", dev.ID)
			s.flashAndRedirect(w, r, "Invalid device ID in file", "/settings/admin", http.StatusSeeOther)
			return
		}
		if err := dev.ValidateSchedules(); err != nil {
			slog.Error("Imported device has an invalid night or dim schedule", "device", dev.Name, "error", err)
			s.flashAndRedirect(w, r, "Invalid night or dim mode schedule in file", "/settings/admin", http.StatusSeeOther)
			return
		}
		if err := validateImportedApps(dev.Apps); err != nil {
			slog.Error("Imported device has an invalid app", "device", dev.Name, "error", err)
			s.flashAndRedirect(w, r, "Invalid app installation ID in file", "/settings/admin", http.StatusSeeOther)
			return
		}
	}

	currentUser, err := gorm.G[data.User](s.DB).Preload("Devices", nil).Where("username = ?", userContext.Username).First(r.Context())
	if err != nil {
		slog.Error("User not found during import", "username", userContext.Username, "error", err)
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}

	// Update fields
	currentUser.Email = importedUser.Email
	currentUser.ThemePreference = importedUser.ThemePreference
	currentUser.SystemRepoURL = importedUser.SystemRepoURL
	if s.customAppsAllowed(&currentUser) {
		currentUser.AppRepoURL = importedUser.AppRepoURL
	}
	if importedUser.APIKey != "" {
		currentUser.APIKey = importedUser.APIKey
	}

	// Clean up files for all existing devices
	for _, d := range currentUser.Devices {
		deviceWebpDir, err := s.ensureDeviceImageDir(d.ID)
		if err != nil {
			slog.Error("Failed to get device webp directory for cleanup", "device_id", d.ID, "error", err)
			s.flashAndRedirect(w, r, "Import failed: internal server error.", "/settings/admin", http.StatusSeeOther)
			return
		}
		if err := os.RemoveAll(deviceWebpDir); err != nil {
			slog.Error("Failed to remove device webp directory", "device_id", d.ID, "error", err)
		}
	}

	err = s.DB.Transaction(func(tx *gorm.DB) error {
		// Delete existing devices and apps
		deviceIDs := make([]string, 0, len(currentUser.Devices))
		for _, d := range currentUser.Devices {
			deviceIDs = append(deviceIDs, d.ID)
		}
		if len(deviceIDs) > 0 {
			if err := deleteOAuthTokensForDevices(r.Context(), tx, deviceIDs); err != nil {
				return err
			}
			if _, err := gorm.G[data.App](tx).Where("device_id IN ?", deviceIDs).Delete(r.Context()); err != nil {
				return err
			}
			if _, err := gorm.G[data.Device](tx).Where("id IN ?", deviceIDs).Delete(r.Context()); err != nil {
				return err
			}
		}

		if _, err := gorm.G[data.User](tx).Where("username = ?", currentUser.Username).
			Select("Email", "APIKey", "ThemePreference", "SystemRepoURL", "AppRepoURL").
			Updates(r.Context(), currentUser); err != nil {
			return err
		}

		for _, dev := range importedUser.Devices {
			dev.Username = currentUser.Username
			// Reset App IDs so the DB generates new ones (prevents sequence desync)
			for i := range dev.Apps {
				dev.Apps[i].ID = 0
			}

			if err := gorm.G[data.Device](tx).Create(r.Context(), &dev); err != nil {
				return err
			}
		}
		return nil
	})

	if err != nil {
		slog.Error("Import failed", "error", err)
		s.flashAndRedirect(w, r, "Import failed. Check server logs.", "/settings/admin", http.StatusSeeOther)
		return
	}

	s.flashAndRedirect(w, r, "Configuration imported successfully.", "/settings/admin", http.StatusSeeOther)
}

func (s *Server) handleSetSystemRepo(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	repoURL := strings.TrimSpace(r.FormValue("app_repo_url"))
	if repoURL == "" {
		repoURL = s.Config.SystemAppsRepo
	}

	previousURL := s.Config.SystemAppsRepo
	if repoURL == previousURL {
		http.Redirect(w, r, "/settings/content", http.StatusSeeOther)
		return
	}

	s.Config.SystemAppsRepo = repoURL
	if err := s.refreshSystemRepo(); err != nil {
		slog.Error("Failed to update system repo", "error", err)
		s.Config.SystemAppsRepo = previousURL
		s.flashAndRedirect(w, r, "Failed to update system repository. The previous URL is unchanged. Check server logs.", "/settings/content", http.StatusSeeOther)
		return
	}

	if err := s.setSetting("system_apps_repo", repoURL); err != nil {
		slog.Error("Failed to save system repo setting", "error", err)
		s.Config.SystemAppsRepo = previousURL
		s.flashAndRedirect(w, r, "Failed to save system repository setting.", "/settings/content", http.StatusSeeOther)
		return
	}

	s.flashAndRedirect(w, r, "System repository updated successfully.", "/settings/content", http.StatusSeeOther)
}

func (s *Server) handleRefreshSystemRepo(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	if err := s.refreshSystemRepo(); err != nil {
		slog.Error("Failed to refresh system repo", "error", err)
		if r.Header.Get("Accept") == "application/json" {
			http.Error(w, "Failed to refresh system repository", http.StatusInternalServerError)
			return
		}
		s.flashAndRedirect(w, r, "Failed to refresh system repository. Check server logs.", "/settings/content", http.StatusSeeOther)
		return
	}

	if r.Header.Get("Accept") == "application/json" {
		repoURL := s.Config.SystemAppsRepo
		appsPath := filepath.Join(s.DataDir, "system-apps")
		repoInfo, err := gitutils.GetRepoInfo(appsPath, repoURL)
		if err != nil {
			slog.Error("Failed to get repo info", "error", err)
			http.Error(w, "Failed to get repository information", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(repoInfo); err != nil {
			slog.Error("Failed to encode repo info", "error", err)
		}
		return
	}

	http.Redirect(w, r, "/settings/content", http.StatusSeeOther)
}

func (s *Server) handleClearSystemAppsRepo(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	wantsJSON := r.Header.Get("Accept") == "application/json"
	if err := s.clearSystemAppsRepo(); err != nil {
		slog.Error("Failed to clear system apps repo", "error", err)
		if wantsJSON {
			http.Error(w, "Failed to clear system apps repository", http.StatusInternalServerError)
			return
		}
		s.flashAndRedirect(w, r, "Failed to clear system apps repository. Check server logs.", "/settings/content", http.StatusSeeOther)
		return
	}

	if wantsJSON {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]bool{"success": true}); err != nil {
			slog.Error("Failed to encode clear system apps repo response", "error", err)
		}
		return
	}

	s.flashAndRedirect(w, r, "System apps repository cleared from disk.", "/settings/content", http.StatusSeeOther)
}

func (s *Server) handleSetSystemAppsAutoRefresh(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	wantsJSON := r.Header.Get("Accept") == "application/json"
	enabled := r.FormValue("system_apps_auto_refresh") == "1"
	if err := s.setSystemAppsAutoRefresh(enabled); err != nil {
		slog.Error("Failed to save system apps auto-refresh setting", "error", err)
		if wantsJSON {
			http.Error(w, "Failed to save automatic update preference", http.StatusInternalServerError)
			return
		}
		s.flashAndRedirect(w, r, "Failed to save automatic update preference.", "/settings/content", http.StatusSeeOther)
		return
	}

	if wantsJSON {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]bool{"enabled": enabled}); err != nil {
			slog.Error("Failed to encode system apps auto-refresh response", "error", err)
		}
		return
	}
	s.flashAndRedirect(w, r, "Automatic update preference saved.", "/settings/content", http.StatusSeeOther)
}

func (s *Server) setSystemAppsAutoRefresh(enabled bool) error {
	s.systemAppsAutoRefreshPreferenceMutex.Lock()
	defer s.systemAppsAutoRefreshPreferenceMutex.Unlock()

	if err := s.setSetting(systemAppsAutoRefreshSettingKey, strconv.FormatBool(enabled)); err != nil {
		return err
	}
	s.systemAppsAutoRefresh.Store(enabled)
	return nil
}
