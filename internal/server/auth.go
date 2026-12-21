package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"tronbyt-server/internal/auth"
	"tronbyt-server/internal/data"
	"tronbyt-server/internal/gitutils"

	"github.com/nicksnyder/go-i18n/v2/i18n"
	"gorm.io/gorm"
)

func (s *Server) loadSettingsUser(r *http.Request) (*data.User, bool) {
	session, _ := s.Store.Get(r, "session-name")
	username, ok := session.Values["username"].(string)
	if !ok {
		return nil, false
	}

	user, err := gorm.G[data.User](s.DB).Preload("Credentials", nil).Preload("OIDCIdentities", nil).Where("username = ?", username).First(r.Context())
	if err != nil {
		slog.Error("Failed to fetch user for settings", "username", username, "error", err)
		return nil, false
	}

	return &user, true
}

func (s *Server) getSettingsContentData(user *data.User) TemplateData {
	var firmwareVersion string
	if user.IsAdmin {
		firmwareVersion = s.GetLatestFirmwareVersion()
	}
	if firmwareVersion == "" {
		firmwareVersion = "unknown"
	}

	var systemRepoInfo *gitutils.RepoInfo
	if s.Config.SystemAppsRepo != "" {
		path := filepath.Join(s.DataDir, "system-apps")
		info, err := gitutils.GetRepoInfo(path, s.Config.SystemAppsRepo)
		if err != nil {
			slog.Error("Failed to get system repo info", "error", err)
		} else {
			systemRepoInfo = info
		}
	}

	var userRepoInfo *gitutils.RepoInfo
	if user.AppRepoURL != "" {
		path := filepath.Join(s.DataDir, "users", user.Username, "repo")
		info, err := gitutils.GetRepoInfo(path, user.AppRepoURL)
		if err != nil {
			slog.Error("Failed to get user repo info", "error", err)
		} else {
			userRepoInfo = info
		}
	}

	screenyURL := s.Config.ScreenyStudioURL
	screenyFilter := s.Config.ScreenyScaleFilter
	if screenyFilter == "" {
		screenyFilter = "bicubic"
	}
	var screenyConnected bool
	var screenyPatchCount int
	var screenyStatus string

	if screenyURL != "" {
		if provider := s.GetExternalProvider("screeny"); provider != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			extApps, err := provider.ListApps(ctx)
			cancel()
			if err == nil {
				screenyConnected = true
				screenyPatchCount = len(extApps)
				screenyStatus = fmt.Sprintf("Connected (%d patches available)", len(extApps))
			} else {
				screenyStatus = fmt.Sprintf("Error connecting: %v", err)
			}
		} else {
			screenyStatus = "Configured but not initialized"
		}
	} else {
		screenyStatus = "Not Configured"
	}

	awtrixURL := s.Config.AwtrixURL
	awtrixFilter := s.Config.AwtrixScaleFilter
	if awtrixFilter == "" {
		awtrixFilter = "bicubic"
	}
	awtrixLayout := s.Config.AwtrixLayout
	if awtrixLayout == "" {
		awtrixLayout = "center"
	}
	var awtrixConnected bool
	var awtrixAppCount int
	var awtrixStatus string

	if awtrixURL != "" {
		if provider := s.GetExternalProvider("awtrix"); provider != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			extApps, err := provider.ListApps(ctx)
			cancel()
			if err == nil {
				awtrixConnected = true
				awtrixAppCount = len(extApps)
				awtrixStatus = fmt.Sprintf("Connected (%d apps available)", len(extApps))
			} else {
				awtrixStatus = fmt.Sprintf("Error connecting: %v", err)
			}
		} else {
			awtrixStatus = "Configured but not initialized"
		}
	} else {
		awtrixStatus = "Not Configured"
	}

	return TemplateData{
		User:                  user,
		FirmwareVersion:       firmwareVersion,
		SystemRepoInfo:        systemRepoInfo,
		UserRepoInfo:          userRepoInfo,
		GlobalSystemRepoURL:   s.Config.SystemAppsRepo,
		SystemAppsAutoRefresh: s.isSystemAppsAutoRefreshEnabled(),
		ScreenyStudioURL:      screenyURL,
		ScreenyScaleFilter:    screenyFilter,
		ScreenyConnected:      screenyConnected,
		ScreenyPatchCount:     screenyPatchCount,
		ScreenyStatus:         screenyStatus,
		AwtrixURL:             awtrixURL,
		AwtrixScaleFilter:     awtrixFilter,
		AwtrixLayout:          awtrixLayout,
		AwtrixConnected:       awtrixConnected,
		AwtrixAppCount:        awtrixAppCount,
		AwtrixStatus:          awtrixStatus,
		SettingsSection:       "content",
	}
}

// handleExternalProviderConfig parses, validates, and updates external provider settings from an HTTP POST request.
func (s *Server) handleExternalProviderConfig(
	w http.ResponseWriter,
	r *http.Request,
	displayName, providerKey, urlParam, filterParam, itemNoun string,
	updateFn func(url, filter string) error,
) {
	user := GetUser(r)
	if !user.IsAdmin {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	targetURL := strings.TrimSpace(r.FormValue(urlParam))
	scaleFilter := strings.TrimSpace(r.FormValue(filterParam))

	if err := updateFn(targetURL, scaleFilter); err != nil {
		slog.Error("Failed to update "+displayName+" settings", "error", err)
		s.flashAndRedirect(w, r, fmt.Sprintf("Failed to save %s settings.", displayName), "/settings/content", http.StatusSeeOther)
		return
	}

	if targetURL != "" {
		if provider := s.GetExternalProvider(providerKey); provider != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			extApps, err := provider.ListApps(ctx)
			cancel()
			if err != nil {
				slog.Warn("External provider connection test failed", "provider", displayName, "error", err)
				s.flashAndRedirect(w, r, fmt.Sprintf("Saved %s settings, but connection test failed. Please verify the URL.", displayName), "/settings/content", http.StatusSeeOther)
				return
			}
			s.flashAndRedirect(w, r, fmt.Sprintf("Connected to %s successfully (%d %s discovered).", displayName, len(extApps), itemNoun), "/settings/content", http.StatusSeeOther)
			return
		}
	}

	s.flashAndRedirect(w, r, fmt.Sprintf("%s settings updated.", displayName), "/settings/content", http.StatusSeeOther)
}

// handleSetScreenyConfig handles POST requests to configure Screeny settings.
func (s *Server) handleSetScreenyConfig(w http.ResponseWriter, r *http.Request) {
	s.handleExternalProviderConfig(w, r, "Screeny", "screeny", "screeny_studio_url", "screeny_scale_filter", "patches", s.updateScreenyConfig)
}

// handleSetAwtrixConfig handles POST requests to configure AWTRIX NG settings.
func (s *Server) handleSetAwtrixConfig(w http.ResponseWriter, r *http.Request) {
	layout := strings.TrimSpace(r.FormValue("awtrix_layout"))
	s.handleExternalProviderConfig(w, r, "Awtrix NG", "awtrix", "awtrix_url", "awtrix_scale_filter", "apps", func(u, f string) error {
		return s.updateAwtrixConfig(u, f, layout)
	})
}

func (s *Server) loginTemplateData(r *http.Request, flashes []string) TemplateData {
	return TemplateData{
		OIDCEnabled: s.Config.OIDCEnabled,
		Flashes:     flashes,
	}
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	slog.Debug("handleLoginGet called")

	// Check session
	session, _ := s.Store.Get(r, "session-name")
	if username, ok := session.Values["username"].(string); ok {
		// Validate user exists in DB
		// Use First (logger configured to ignore not found)
		if _, err := gorm.G[data.User](s.DB).Where("username = ?", username).First(r.Context()); err == nil {
			// User exists, redirect to home
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		} else {
			// User not found in DB, invalidate session
			slog.Info("User in session not found in DB, invalidating session", "username", username)
			session.Options.MaxAge = -1 // Expire cookie
			if err := s.saveSession(w, r, session); err != nil {
				slog.Error("Failed to save session after invalidation", "error", err)
			}
			// Fall through to login logic
		}
	}

	// Auto-Login Check
	if s.Config.SingleUserAutoLogin {
		count, err := gorm.G[data.User](s.DB).Count(r.Context(), "*")
		if err == nil && count == 1 {
			if s.isTrustedNetwork(r) {
				user, err := gorm.G[data.User](s.DB).First(r.Context())
				if err != nil {
					slog.Error("Failed to fetch single user for auto-login", "error", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				session.Values["username"] = user.Username
				session.Options.MaxAge = 86400 * 30
				redirectTo := consumePostLoginRedirect(session)
				if err := s.saveSession(w, r, session); err != nil {
					slog.Error("Failed to save session for auto-login", "error", err)
				}
				slog.Info("Auto-logged in single user from trusted network", "username", user.Username, "ip", s.getRealIP(r))
				http.Redirect(w, r, redirectTo, http.StatusSeeOther)
				return
			}
		}
	}

	count, err := gorm.G[data.User](s.DB).Count(r.Context(), "*")
	if err != nil {
		slog.Error("Failed to count users", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if count == 0 {
		slog.Info("No users found, redirecting to registration for owner setup")
		http.Redirect(w, r, "/auth/register", http.StatusSeeOther)
		return
	}

	s.renderTemplate(w, r, "login", s.loginTemplateData(r, nil))
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	slog.Debug("handleLoginPost called")
	username := r.FormValue("username")
	password := r.FormValue("password")

	user, err := gorm.G[data.User](s.DB).Where("username = ?", username).First(r.Context())
	if err != nil {
		slog.Warn("Login failed: user not found", "username", username)
		localizer := s.getLocalizer(r)
		s.renderTemplate(w, r, "login", s.loginTemplateData(r, []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Invalid username or password"})}))
		return
	}

	valid, legacy, err := auth.VerifyPassword(user.Password, password)
	if err != nil {
		slog.Error("Password check error", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if !valid {
		slog.Warn("Login failed: invalid password", "username", username)
		localizer := s.getLocalizer(r)
		s.renderTemplate(w, r, "login", s.loginTemplateData(r, []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Invalid username or password"})}))
		return
	}

	// Upgrade password if legacy
	if legacy {
		slog.Info("Upgrading password hash", "username", username)
		newHash, err := auth.HashPassword(password)
		if err == nil {
			if _, err := gorm.G[data.User](s.DB).Where("username = ?", user.Username).Update(r.Context(), "password", newHash); err != nil {
				slog.Error("Failed to upgrade password hash", "error", err)
			}
		} else {
			slog.Error("Failed to upgrade password hash", "error", err)
		}
	}

	// Login successful
	slog.Info("Login successful", "username", username)
	session, _ := s.Store.Get(r, "session-name")
	session.Values["username"] = user.Username

	if r.FormValue("remember") == "on" {
		session.Options.MaxAge = 86400 * 30
	} else {
		session.Options.MaxAge = 0
	}
	redirectTo := consumePostLoginRedirect(session)

	if err := s.saveSession(w, r, session); err != nil {
		slog.Error("Failed to save session", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, redirectTo, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	session, _ := s.Store.Get(r, "session-name")
	delete(session.Values, "username")
	if err := s.saveSession(w, r, session); err != nil {
		slog.Error("Failed to save session on logout", "error", err)
		// Non-fatal, redirect anyway
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func (s *Server) handleRegisterGet(w http.ResponseWriter, r *http.Request) {
	count, err := gorm.G[data.User](s.DB).Count(r.Context(), "*")
	if err != nil {
		slog.Error("Failed to count users for registration check", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if !s.Config.EnableUserRegistration && count > 0 {
		session, _ := s.Store.Get(r, "session-name")
		currentUsername, ok := session.Values["username"].(string)
		if !ok {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
		user, err := gorm.G[data.User](s.DB).Where("username = ?", currentUsername).First(r.Context())
		if err != nil || !user.IsAdmin {
			http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
			return
		}
	}

	var flashes []string
	if count == 0 {
		localizer := s.getLocalizer(r)
		flashes = append(flashes, localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "System Setup: Please create the 'admin' user."}))
	}

	s.renderTemplate(w, r, "register", TemplateData{Flashes: flashes, UserCount: int(count)})
}

func (s *Server) handleRegisterPost(w http.ResponseWriter, r *http.Request) {
	username := r.FormValue("username")
	password := r.FormValue("password")
	email := r.FormValue("email")

	count, err := gorm.G[data.User](s.DB).Count(r.Context(), "*")
	if err != nil {
		slog.Error("Failed to count users for registration", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	localizer := s.getLocalizer(r)

	if !s.Config.EnableUserRegistration && count > 0 {
		session, _ := s.Store.Get(r, "session-name")
		currentUsername, ok := session.Values["username"].(string)
		if !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		currentUser, err := gorm.G[data.User](s.DB).Where("username = ?", currentUsername).First(r.Context())
		if err != nil || !currentUser.IsAdmin {
			http.Error(w, localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "User registration is not enabled."}), http.StatusForbidden)
			return
		}
	}

	if username == "" || password == "" {
		s.renderTemplate(w, r, "register", TemplateData{Flashes: []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Username and password required"})}})
		return
	}

	if !isValidUsername(username) {
		slog.Warn("Registration rejected: invalid username", "username", username)
		s.renderTemplate(w, r, "register", TemplateData{Flashes: []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Invalid username."})}})
		return
	}

	if _, err := gorm.G[data.User](s.DB).Where("username = ?", username).First(r.Context()); err == nil {
		s.renderTemplate(w, r, "register", TemplateData{Flashes: []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Username already exists"})}})
		return
	}

	hashedPassword, err := auth.HashPassword(password)
	if err != nil {
		slog.Error("Failed to hash password", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Determine if requester is admin
	var requesterIsAdmin bool
	if count == 0 {
		requesterIsAdmin = true
	} else {
		session, _ := s.Store.Get(r, "session-name")
		if currentUsername, ok := session.Values["username"].(string); ok {
			if currentUser, err := gorm.G[data.User](s.DB).Where("username = ?", currentUsername).First(r.Context()); err == nil {
				requesterIsAdmin = currentUser.IsAdmin
			}
		}
	}

	isAdmin := false
	if count == 0 {
		isAdmin = true
	} else if requesterIsAdmin {
		isAdmin = r.FormValue("is_admin") == "on"
	}

	apiKey, _ := generateSecureToken(32)

	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}

	newUser := data.User{
		Username: username,
		Password: hashedPassword,
		Email:    emailPtr,
		APIKey:   apiKey,
		IsAdmin:  isAdmin,
	}

	if err := gorm.G[data.User](s.DB).Create(r.Context(), &newUser); err != nil {
		slog.Error("Failed to create user", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// The first admin answers the app usage sharing question during setup.
	if count == 0 && s.isNibletCloudEnabled() {
		if err := s.saveUsageConsent(r, r.FormValue("usage_sharing") == "true"); err != nil {
			slog.Error("Failed to save app usage sharing choice", "error", err)
		}
	}

	// Auto-login the first created user
	if count == 0 {
		session, _ := s.Store.Get(r, "session-name")
		session.Values["username"] = newUser.Username
		redirectTo := consumePostLoginRedirect(session)
		if err := s.saveSession(w, r, session); err != nil {
			slog.Error("Failed to save session for auto-login", "error", err)
		}
		http.Redirect(w, r, redirectTo, http.StatusSeeOther)
		return
	}

	if requesterIsAdmin {
		http.Redirect(w, r, "/settings/admin", http.StatusSeeOther)
		return
	}

	session, _ := s.Store.Get(r, "session-name")
	delete(session.Values, postLoginRedirectSessionKey)
	if err := s.saveSession(w, r, session); err != nil {
		slog.Error("Failed to clear post-login redirect after registration", "error", err)
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func (s *Server) handleEditUserGet(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/settings/account", http.StatusSeeOther)
}

func (s *Server) handleSettingsAccountGet(w http.ResponseWriter, r *http.Request) {
	user, ok := s.loadSettingsUser(r)
	if !ok {
		s.redirectToLogin(w, r)
		return
	}

	s.renderTemplate(w, r, "settings_account", TemplateData{
		User:            user,
		SettingsSection: "account",
	})
}

func (s *Server) handleSettingsContentGet(w http.ResponseWriter, r *http.Request) {
	user, ok := s.loadSettingsUser(r)
	if !ok {
		s.redirectToLogin(w, r)
		return
	}

	s.renderTemplate(w, r, "settings_content", s.getSettingsContentData(user))
}

func (s *Server) handleEditUserPost(w http.ResponseWriter, r *http.Request) {
	session, _ := s.Store.Get(r, "session-name")
	username, ok := session.Values["username"].(string)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}

	user, err := gorm.G[data.User](s.DB).Where("username = ?", username).First(r.Context())
	if err != nil {
		http.Error(w, "User not found", http.StatusNotFound)
		return
	}

	oldPassword := r.FormValue("old_password")
	newPassword := r.FormValue("password")
	email := strings.TrimSpace(r.FormValue("email"))

	needsSave := false

	if oldPassword != "" && newPassword != "" {
		valid, _, err := auth.VerifyPassword(user.Password, oldPassword)
		if err != nil || !valid {
			localizer := s.getLocalizer(r)
			s.renderTemplate(w, r, "settings_account", TemplateData{
				User:            &user,
				Flashes:         []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "Invalid old password"})},
				SettingsSection: "account",
			})
			return
		}

		hash, err := auth.HashPassword(newPassword)
		if err != nil {
			http.Error(w, "Failed to hash password", http.StatusInternalServerError)
			return
		}
		user.Password = hash
		needsSave = true
	}

	// Update Email
	currentEmail := ""
	if user.Email != nil {
		currentEmail = *user.Email
	}

	if currentEmail != email {
		needsSave = true
		if email == "" {
			user.Email = nil
		} else {
			user.Email = &email
		}
	}

	// Update AddAppsToTop preference
	addAppsToTop := r.FormValue("add_apps_to_top") == "1"
	if user.AddAppsToTop != addAppsToTop {
		user.AddAppsToTop = addAppsToTop
		needsSave = true
	}

	if needsSave {
		updates := data.User{
			Password:     user.Password,
			Email:        user.Email,
			AddAppsToTop: user.AddAppsToTop,
		}
		if _, err := gorm.G[data.User](s.DB).Where("username = ?", user.Username).Select("Password", "Email", "AddAppsToTop").Updates(r.Context(), updates); err != nil {
			localizer := s.getLocalizer(r)
			slog.Error("Failed to update user profile", "error", err)
			s.renderTemplate(w, r, "settings_account", TemplateData{
				User:            &user,
				Flashes:         []string{localizer.MustLocalize(&i18n.LocalizeConfig{MessageID: "That email address is already in use."})},
				SettingsSection: "account",
			})
			return
		}
	}

	http.Redirect(w, r, "/settings/account", http.StatusSeeOther)
}

func (s *Server) handleGenerateAPIKey(w http.ResponseWriter, r *http.Request) {
	session, _ := s.Store.Get(r, "session-name")
	username, ok := session.Values["username"].(string)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}

	apiKey, err := generateSecureToken(32)
	if err != nil {
		http.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}

	if _, err := gorm.G[data.User](s.DB).Where("username = ?", username).Update(r.Context(), "api_key", apiKey); err != nil {
		slog.Error("Failed to update API key", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, "/settings/account", http.StatusSeeOther)
}

func (s *Server) handleSetAPIKey(w http.ResponseWriter, r *http.Request) {
	session, _ := s.Store.Get(r, "session-name")
	username, ok := session.Values["username"].(string)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}

	apiKey := r.FormValue("api_key")
	if apiKey == "" {
		http.Redirect(w, r, "/settings/account", http.StatusSeeOther)
		return
	}

	if _, err := gorm.G[data.User](s.DB).Where("username = ?", username).Update(r.Context(), "api_key", apiKey); err != nil {
		slog.Error("Failed to update API key", "error", err)
	}

	http.Redirect(w, r, "/settings/account", http.StatusSeeOther)
}

func (s *Server) SetupAuthRoutes() {
	s.Router.HandleFunc("GET /auth/login", s.handleLoginGet)
	s.Router.HandleFunc("POST /auth/login", s.handleLoginPost)
	s.Router.HandleFunc("GET /auth/logout", s.handleLogout)
	s.Router.HandleFunc("GET /auth/register", s.handleRegisterGet)
	s.Router.HandleFunc("POST /auth/register", s.handleRegisterPost)
	s.Router.HandleFunc("GET /auth/edit", s.handleEditUserGet)
	s.Router.HandleFunc("POST /auth/edit", s.handleEditUserPost)
	s.Router.HandleFunc("GET /settings/account", s.handleSettingsAccountGet)
	s.Router.HandleFunc("POST /settings/account", s.handleEditUserPost)
	s.Router.HandleFunc("GET /settings/content", s.handleSettingsContentGet)
	s.Router.HandleFunc("GET /settings/debug", s.handleSettingsDebugGet)
	s.Router.HandleFunc("POST /settings/debug/apps/{id}/{iname}/refresh", s.handleSettingsDebugAppRefresh)
	s.Router.HandleFunc("POST /auth/generate_api_key", s.handleGenerateAPIKey)
	s.Router.HandleFunc("POST /auth/set_api_key", s.handleSetAPIKey)

	// WebAuthn
	s.Router.HandleFunc("GET /auth/webauthn/register/begin", s.handleWebAuthnRegisterBegin)
	s.Router.HandleFunc("POST /auth/webauthn/register/finish", s.handleWebAuthnRegisterFinish)
	s.Router.HandleFunc("GET /auth/webauthn/login/begin", s.handleWebAuthnLoginBegin)
	s.Router.HandleFunc("POST /auth/webauthn/login/finish", s.handleWebAuthnLoginFinish)
	s.Router.HandleFunc("POST /auth/webauthn/delete/{id}", s.handleDeleteWebAuthnCredential)

	// OIDC
	s.Router.HandleFunc("GET /auth/oidc/login", s.handleOIDCLogin)
	s.Router.HandleFunc("GET /auth/oidc/link", s.RequireLogin(http.HandlerFunc(s.handleOIDCLink)).ServeHTTP)
	s.Router.HandleFunc("POST /auth/oidc/unlink/{id}", s.RequireLogin(http.HandlerFunc(s.handleOIDCUnlink)).ServeHTTP)
	s.Router.HandleFunc("GET /auth/oidc/callback", s.handleOIDCCallback)
}
