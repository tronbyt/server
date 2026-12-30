package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"tronbyt-server/internal/apps"
	"tronbyt-server/internal/config"
	"tronbyt-server/internal/data"
	"tronbyt-server/internal/gitutils"
	"tronbyt-server/internal/providers"
	"tronbyt-server/internal/version"

	"github.com/gorilla/sessions"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"
	"gopkg.in/yaml.v3"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ColorFilterOption struct {
	Value string
	Name  string
}

type ShowFullAnimationOption struct {
	Value string
	Name  string
}

const postLoginRedirectSessionKey = "post_login_redirect"

func safeLocalRedirect(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(raw, "//") {
		return "/"
	}
	if parsed.Path == "/ws" || strings.HasSuffix(parsed.Path, "/ws") {
		return "/"
	}
	return parsed.RequestURI()
}

func consumePostLoginRedirect(session *sessions.Session) string {
	redirectTo, _ := session.Values[postLoginRedirectSessionKey].(string)
	delete(session.Values, postLoginRedirectSessionKey)
	return safeLocalRedirect(redirectTo)
}

type DeviceTypeOption struct {
	Value data.DeviceType
	Label string
}

// DeviceTypeGroup collects the device types that drive the same size of panel.
// The picker separates them because the choice is not cosmetic: apps are drawn
// for a given canvas, so a 64x64 device is not a drop-in for a 64x32 one.
type DeviceTypeGroup struct {
	Label   string
	Options []DeviceTypeOption
}

// DeviceSummary is a lightweight struct for "Copy to" dropdown targets.
type DeviceSummary struct {
	ID   string
	Name string
}

// CommunityInstallDevice describes one device choice on the community app
// install page, including the preview that matches its physical panel.
type CommunityInstallDevice struct {
	ID                    string
	Name                  string
	DisplayLabel          string
	PreviewURL            string
	PreviewWidth          int
	DisplayWidth          int
	DisplayHeight         int
	Compatible            bool
	Installed             bool
	IncompatibilityReason string
}

// TemplateData is a struct to pass data to HTML templates.
type TemplateData struct {
	ShowUsagePrompt       bool // first-run app usage sharing prompt for admins
	UsageSharingAvailable bool
	UsageSharing          UsageSharingStatus
	NibletCloudConfigured bool // NIBLET_CLOUD_URL is set
	NibletCloudEnabled    bool // admin allows Niblet Cloud traffic
	User                  *data.User
	CustomAppsAllowed     bool        // user may upload apps and configure a custom repo
	Users                 []data.User // For admin view
	Config                *config.TemplateConfig
	Flashes               []string
	Devices               []data.Device     // Filtered devices for rendering
	AllDevices            []DeviceSummary   // Lightweight list for "Copy to" dropdown
	Item                  *data.Device      // For single item partials
	FirmwareUpdates       map[string]string // Device ID -> newer firmware version available
	Localizer             *i18n.Localizer

	UpdateAvailable  bool
	LatestReleaseURL string

	// Page-specific data
	Device            *data.Device
	SystemApps        []apps.AppMetadata
	CustomApps        []apps.AppMetadata
	PublicAppsCatalog bool
	Providers         []string
	DeviceTypeChoices []DeviceTypeGroup
	Form              CreateDeviceFormData

	// Repo Info for Admin/User Settings
	SystemRepoInfo        *gitutils.RepoInfo
	UserRepoInfo          *gitutils.RepoInfo
	GlobalSystemRepoURL   string
	SystemAppsAutoRefresh bool

	// Screeny Provider Settings
	ScreenyStudioURL   string
	ScreenyScaleFilter string
	ScreenyConnected   bool
	ScreenyPatchCount  int
	ScreenyStatus      string

	// Awtrix Provider Settings
	AwtrixURL         string
	AwtrixScaleFilter string
	AwtrixLayout      string
	AwtrixConnected   bool
	AwtrixAppCount    int
	AwtrixStatus      string

	// App Config
	App                  *data.App
	Schema               template.JS
	AppConfig            map[string]any
	AppMetadata          *apps.AppMetadata
	AppCatalogURL        string
	ExternalAppURL       string
	ExternalProviderName string
	IsExternalApp        bool
	OAuthFields          template.JS // per OAuth2 field: clients and connection state

	// OAuth Clients settings
	OAuthClients    []oauthClientRow
	OAuthClientForm oauthClientForm

	// Device Update Extras
	ColorFilterOptions       []ColorFilterOption
	ShowFullAnimationOptions []ShowFullAnimationOption
	AvailableLocales         []string
	DefaultImgURL            string
	DefaultWsURL             string
	FirmwareImgURL           string
	BrightnessUI             int
	NightBrightnessUI        int
	DimBrightnessUI          int
	DefaultBrightnessScale   string

	// Firmware
	FirmwareBinsAvailable      bool
	FirmwareAvailable          bool
	FirmwareVersion            string
	FirmwareReleasesURL        string
	AvailableFirmwareVersions  []string
	FirmwareReleases           map[string]FirmwareReleaseInfo
	FirmwareVersionSelectID    string // HTML id for OTA version <select>
	CustomFirmwareFileInputID  string // HTML id for custom OTA file input
	FirmwareOTAFormID          string // HTML id for the OTA upload form
	ShowOTAReleaseNotes        bool   // show release notes under the OTA version select
	FirmwareReleaseNotesPrefix string // DOM id prefix for release notes (e.g. "ota_")
	FirmwareOTAFullSection     bool   // render OTA block as a top-level settings card
	FirmwareInstalledVersion   string // version the device last reported ("v" prefix), "" if unknown
	FirmwareUpToDate           bool   // device runs the newest firmware the server has
	FirmwareUpdateVersion      string // newer firmware version available for the device, if any
	ServerVersion              string
	CommitHash                 string
	CommitURL                  string
	Branch                     string
	ShowBranchTag              bool
	IsAutoLoginActive          bool   // Indicate if single-user auto-login is active
	UserCount                  int    // Number of users, for registration logic
	DeleteOnCancel             bool   // Indicate if app should be deleted on cancel
	APIBaseURL                 string // External base URL for API example commands
	URLWarning                 string // Warning about localhost in image URL
	SunToday                   data.TodaySunEvents
	SunTodayOK                 bool   // plain sunrise/sunset for the device's local today
	DetectedAccessURL          string // Suggested URL (LAN IP) to use instead of localhost
	ReadOnly                   bool   // Indicate if the view should be read-only
	Partial                    string
	SettingsSection            string
	InstallAppSlug             string
	InstallAppPublished        string
	InstallAppUpdated          string
	InstallDevices             []CommunityInstallDevice
	InstallAppMissing          bool   // the app isn't in this server's app store (yet)
	InstallAppNewer            bool   // the link says the app changed after this server's app store was updated
	InstallAppOfficialRepo     bool   // the server uses the official tronbyt/apps app store
	InstallAppAutoUpdates      bool   // the server updates its app store by itself every 12 hours
	InstallAppViewerURL        string // the app's page in the App Viewer (from APPS_VIEWER_URL), or ""

	// OIDC Support
	OIDCEnabled          bool
	OIDCIssuerURL        string
	OIDCClientID         string
	OIDCClientSecret     string
	OIDCAdditionalScopes string
	OIDCAllowAutoCreate  bool
	OIDCUsernameClaim    string
	OIDCAdminGroupClaim  string
	OIDCAdminGroupValue  string

	// Sound Management
	DefaultSounds []SoundItem
	CustomSounds  []SoundItem
	AppSounds     []SoundItem
}

// CreateDeviceFormData represents the form data for creating a device.
type CreateDeviceFormData struct {
	Name           string
	DeviceID       string
	DeviceIDMode   string
	DeviceType     string
	ImgURL         string
	WsURL          string
	APIKey         string
	RequireAPIKey  bool
	Notes          string
	Brightness     int
	LocationSearch string
	LocationJSON   string
}

// renderTemplate renders the named HTML template with populated standard and page-specific data.
func (s *Server) renderTemplate(w http.ResponseWriter, r *http.Request, name string, tmplData TemplateData) {
	if tmplData.Config == nil {
		tmplData.Config = &config.TemplateConfig{
			EnableUserRegistration: s.Config.EnableUserRegistration,
			SingleUserAutoLogin:    s.Config.SingleUserAutoLogin,
			SystemAppsAutoRefresh:  s.isSystemAppsAutoRefreshEnabled(),
			Production:             s.Config.Production,
		}
	}

	// Create localizer based on user's locale preference or request header
	if tmplData.Localizer == nil {
		tmplData.Localizer = s.getLocalizer(r)
	}

	if tmplData.APIBaseURL == "" && r != nil {
		tmplData.APIBaseURL = s.GetBaseURL(r)
	}

	// Set version
	tmplData.ServerVersion = version.Version
	tmplData.CommitHash = version.Commit
	tmplData.CommitURL = version.CommitURL
	tmplData.Branch = version.Branch
	tmplData.ShowBranchTag = version.ShowBranchTag

	// Suggest a LAN URL to replace localhost on login pages
	if name == "login" && tmplData.DetectedAccessURL == "" {
		tmplData.DetectedAccessURL = s.detectedAccessURL(r)
	}

	// Set Update Info
	tmplData.UpdateAvailable = s.UpdateAvailable
	tmplData.LatestReleaseURL = s.LatestReleaseURL

	// Get User from session if not provided in tmplData
	session, _ := s.Store.Get(r, "session-name")
	if tmplData.User == nil {
		if username, ok := session.Values["username"].(string); ok {
			user, err := gorm.G[data.User](s.DB).
				Preload("Devices", nil).
				Preload("Devices.Apps", nil).
				Where("username = ?", username).
				First(r.Context())
			if err == nil {
				tmplData.User = &user
			}
		}
	}

	tmplData.NibletCloudConfigured = s.isNibletCloudConfigured()
	tmplData.NibletCloudEnabled = s.isNibletCloudEnabled()
	tmplData.UsageSharingAvailable = s.isNibletCloudEnabled()
	tmplData.ShowUsagePrompt = s.shouldPromptUsage(tmplData.User)
	tmplData.CustomAppsAllowed = s.customAppsAllowed(tmplData.User)

	// Calculate IsAutoLoginActive
	userCount, err := gorm.G[data.User](s.DB).Count(r.Context(), "*")
	if err != nil {
		slog.Error("Failed to count users for auto-login check", "error", err)
	} else {
		tmplData.IsAutoLoginActive = s.Config.SingleUserAutoLogin && userCount == 1
	}

	// Get and clear flash messages
	if flashes := session.Flashes(); len(flashes) > 0 {
		for _, f := range flashes {
			if msg, ok := f.(string); ok {
				tmplData.Flashes = append(tmplData.Flashes, msg)
			}
		}
	}

	if err := s.saveSession(w, r, session); err != nil {
		slog.Error("Failed to save session after flashing", "error", err)
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	// Verify template exists in map
	tmpl, ok := s.PageTemplates[name]
	if !ok {
		slog.Error("Template not found in map", "name", name)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Render partial if requested
	if tmplData.Partial != "" {
		err = tmpl.ExecuteTemplate(w, tmplData.Partial, tmplData)
		if err != nil {
			slog.Error("Failed to render partial", "template", name, "partial", tmplData.Partial, "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
		return
	}

	// Execute pre-parsed template
	err = tmpl.ExecuteTemplate(w, name, tmplData)
	if err != nil {
		slog.Error("Failed to render template", "template", name, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

// localizeOrID helper to safely localize or return ID.
func (s *Server) localizeOrID(localizer *i18n.Localizer, messageID string) string {
	config := &i18n.LocalizeConfig{
		MessageID: messageID,
		DefaultMessage: &i18n.Message{
			ID:    messageID,
			Other: messageID,
		},
	}
	translation, err := localizer.Localize(config)
	if err != nil {
		return messageID
	}
	return translation
}

func (s *Server) getLocalizer(r *http.Request) *i18n.Localizer {
	accept := r.Header.Get("Accept-Language")
	return i18n.NewLocalizer(s.Bundle, accept, language.English.String())
}

// deviceTypeGroupOrder is the order the panel sizes appear in the picker:
// the classic panel first, then the wide one, then the square one. Ordering by
// pixel count would put 64x64 in the middle, which reads as arbitrary.
var deviceTypeGroupOrder = [][2]int{{64, 32}, {128, 64}, {64, 64}}

// getDeviceTypeChoices returns the device types grouped by panel size, in
// deviceTypeGroupOrder. Any size not named there is appended, so a device type
// added later shows up in the picker even if this list was not updated.
func (s *Server) getDeviceTypeChoices(localizer *i18n.Localizer) []DeviceTypeGroup {
	allDeviceTypes := []data.DeviceType{
		data.DeviceTidbytGen1,
		data.DeviceTidbytGen2,
		data.DeviceTronbytS3,
		data.DeviceNiblet,
		data.DeviceTronbytS3Wide,
		data.DeviceMatrixPortal,
		data.DeviceMatrixPortalWS,
		data.DeviceMatrixPortalSquare,
		data.DeviceMatrixPortalWide,
		data.DeviceWaveshareS3,
		data.DeviceWaveshareS3Wide,
		data.DevicePixoticker,
		data.DeviceRaspberryPi,
		data.DeviceRaspberryPiWide,
		data.DeviceRaspberryPiSquare,
		data.DeviceOther,
	}

	// Group label doubles as the key. It is the panel size, so it needs no
	// translation and cannot drift from the sizes the types actually report.
	groups := make([]DeviceTypeGroup, 0, len(deviceTypeGroupOrder))
	index := make(map[string]int, len(deviceTypeGroupOrder))
	for _, size := range deviceTypeGroupOrder {
		label := fmt.Sprintf("%dx%d", size[0], size[1])
		index[label] = len(groups)
		groups = append(groups, DeviceTypeGroup{Label: label})
	}

	for _, dt := range allDeviceTypes {
		width, height := dt.DisplaySize()
		label := fmt.Sprintf("%dx%d", width, height)
		at, ok := index[label]
		if !ok {
			at = len(groups)
			index[label] = at
			groups = append(groups, DeviceTypeGroup{Label: label})
		}
		groups[at].Options = append(groups[at].Options, DeviceTypeOption{
			Value: dt,
			Label: s.localizeOrID(localizer, dt.String()),
		})
	}

	// A size with no device types would render as an empty labelled section.
	populated := groups[:0]
	for _, g := range groups {
		if len(g.Options) > 0 {
			populated = append(populated, g)
		}
	}
	return populated
}

func (s *Server) getShowFullAnimationChoices() []ShowFullAnimationOption {
	return []ShowFullAnimationOption{
		{Value: "auto", Name: "Auto (Chosen by the app)"},
		{Value: "true", Name: "True"},
		{Value: "false", Name: "False"},
	}
}

func (s *Server) getColorFilterChoices() []ColorFilterOption {
	return []ColorFilterOption{
		{Value: "none", Name: "None"},
		{Value: "dimmed", Name: "Dimmed"},
		{Value: "redshift", Name: "Redshift"},
		{Value: "warm", Name: "Warm"},
		{Value: "sunset", Name: "Sunset"},
		{Value: "sepia", Name: "Sepia"},
		{Value: "vintage", Name: "Vintage"},
		{Value: "dusk", Name: "Dusk"},
		{Value: "cool", Name: "Cool"},
		{Value: "bw", Name: "Black & White"},
		{Value: "ice", Name: "Ice"},
		{Value: "moonlight", Name: "Moonlight"},
		{Value: "neon", Name: "Neon"},
		{Value: "pastel", Name: "Pastel"},
	}
}

// isValidColorFilter reports whether v names a filter the renderer knows,
// using the same list the app config page offers.
func (s *Server) isValidColorFilter(v string) bool {
	for _, c := range s.getColorFilterChoices() {
		if c.Value == v {
			return true
		}
	}
	return false
}

// generateSecureToken generates a URL-safe, base64 encoded, securely random string.
// This is used for generating API keys and device IDs.
func generateSecureToken(length int) (string, error) {
	b := make([]byte, length)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b)[:length], nil // Take only requested length
}

// validUsernameRe allows letters, digits and the punctuation found in email
// addresses (OIDC usernames are often emails). The first character must be a
// letter or digit, which rules out "." and "..".
var validUsernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,127}$`)

// isValidUsername reports whether a username can be created. Usernames are
// used as directory names under DataDir/users.
func isValidUsername(username string) bool {
	return validUsernameRe.MatchString(username)
}

// isSinglePathComponent reports whether name is a single, non-empty path
// component other than "." or "..". It covers usernames stored before
// isValidUsername existed.
func isSinglePathComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}

// flashAndRedirect adds a flash message and redirects to the specified URL.
func (s *Server) flashAndRedirect(w http.ResponseWriter, r *http.Request, messageID string, redirectURL string, status int) {
	localizer := s.getLocalizer(r)
	session, _ := s.Store.Get(r, "session-name")
	session.AddFlash(s.localizeOrID(localizer, messageID))
	if err := s.saveSession(w, r, session); err != nil {
		slog.Error("Failed to save session", "error", err)
	}
	http.Redirect(w, r, redirectURL, status)
}

// parseTimeInput parses time input in various formats and returns as HH:MM string.
func parseTimeInput(timeStr string) (string, error) {
	timeStr = strings.TrimSpace(timeStr)
	if timeStr == "" {
		return "", fmt.Errorf("time cannot be empty")
	}

	var hour, minute int
	var err error

	if strings.Contains(timeStr, ":") {
		parts := strings.Split(timeStr, ":")
		if len(parts) < 2 || len(parts) > 3 {
			return "", fmt.Errorf("invalid time format: %s", timeStr)
		}
		hour, err = strconv.Atoi(parts[0])
		if err != nil {
			return "", fmt.Errorf("time must contain only numbers: %s", timeStr)
		}
		minute, err = strconv.Atoi(parts[1])
		if err != nil {
			return "", fmt.Errorf("time must contain only numbers: %s", timeStr)
		}
	} else {
		if len(timeStr) == 4 {
			hour, err = strconv.Atoi(timeStr[:2])
			if err != nil {
				return "", err
			}
			minute, err = strconv.Atoi(timeStr[2:])
			if err != nil {
				return "", err
			}
		} else if len(timeStr) == 3 {
			hour, err = strconv.Atoi(timeStr[:1])
			if err != nil {
				return "", err
			}
			minute, err = strconv.Atoi(timeStr[1:])
			if err != nil {
				return "", err
			}
		} else if len(timeStr) == 2 || len(timeStr) == 1 {
			hour, err = strconv.Atoi(timeStr)
			if err != nil {
				return "", err
			}
			minute = 0
		} else {
			return "", fmt.Errorf("invalid time format: %s", timeStr)
		}
	}

	if hour < 0 || hour > 23 {
		return "", fmt.Errorf("hour must be between 0 and 23: %d", hour)
	}
	if minute < 0 || minute > 59 {
		return "", fmt.Errorf("minute must be between 0 and 59: %d", minute)
	}

	return fmt.Sprintf("%02d:%02d", hour, minute), nil
}

func (s *Server) sanitizeURL(u string) string {
	return strings.TrimSpace(u)
}

func (s *Server) getRealIP(r *http.Request) string {
	remoteIP, _, _ := net.SplitHostPort(r.RemoteAddr)
	if remoteIP == "" {
		remoteIP = r.RemoteAddr
	}

	trustedProxies := s.Config.TrustedProxies
	if trustedProxies == "" {
		return remoteIP
	}

	isTrusted := false
	if trustedProxies == "*" {
		isTrusted = true
	} else {
		// Simple check for comma-separated list of IPs
		for proxy := range strings.SplitSeq(trustedProxies, ",") {
			if strings.TrimSpace(proxy) == remoteIP {
				isTrusted = true
				break
			}
		}
	}

	if isTrusted {
		xfwd := r.Header.Get("X-Forwarded-For")
		if xfwd != "" {
			parts := strings.Split(xfwd, ",")
			return strings.TrimSpace(parts[0])
		}
	}

	return remoteIP
}

func (s *Server) isTrustedNetwork(r *http.Request) bool {
	ipStr := s.getRealIP(r)

	if ipStr == "localhost" || ipStr == "::1" || ipStr == "127.0.0.1" {
		return true
	}

	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}

	return ip.IsLoopback() || ip.IsPrivate()
}

// isLoopbackHost reports whether the request host refers to the local machine.
func isLoopbackHost(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "localhost" || host == "::1" || host == "127.0.0.1"
}

// requestScheme returns the scheme used for the current request.
func requestScheme(r *http.Request) string {
	if r.TLS != nil || (r.URL != nil && r.URL.Scheme == "https") {
		return "https"
	}
	return "http"
}

// requestPort returns the port used for the current request, falling back to
// the well-known port for the request scheme.
func requestPort(r *http.Request) string {
	if _, port, err := net.SplitHostPort(r.Host); err == nil && port != "" {
		return port
	}
	if requestScheme(r) == "https" {
		return "443"
	}
	return "80"
}

// detectedIPAddress returns the IP address clients on the LAN can use to reach
// this server. It finds the IP of the interface used for outbound traffic via
// the OS routing table (no packets are actually sent).
func (s *Server) detectedIPAddress() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()
	localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || localAddr == nil {
		return ""
	}
	ip := localAddr.IP
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	return ip.String()
}

// detectedAccessURL returns a URL that LAN clients can use to reach this
// server instead of localhost, or "" if one cannot be determined.
func (s *Server) detectedAccessURL(r *http.Request) string {
	if !isLoopbackHost(r) {
		return ""
	}
	ip := s.detectedIPAddress()
	if ip == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s:%s", requestScheme(r), ip, requestPort(r))
}

// saveSession saves the session with dynamic Secure flag based on request scheme.
func (s *Server) saveSession(w http.ResponseWriter, r *http.Request, session *sessions.Session) error {
	// Create a copy of options to modify safely
	opts := *session.Options
	opts.Secure = requestScheme(r) == "https"
	session.Options = &opts

	return session.Save(r, w)
}

// ensureDeviceImageDir is a helper to get and ensure the device webp directory exists.
func (s *Server) ensureDeviceImageDir(deviceID string) (string, error) {
	// Each device gets its own subdirectory of webp.
	if !isSinglePathComponent(deviceID) {
		return "", fmt.Errorf("invalid device ID for webp directory: %q", deviceID)
	}
	webpDir := filepath.Join(s.DataDir, "webp")
	root, err := openOrCreateRoot(webpDir)
	if err != nil {
		return "", fmt.Errorf("failed to open webp directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := root.MkdirAll(deviceID, 0755); err != nil {
		return "", fmt.Errorf("failed to create device webp directory %s: %w", deviceID, err)
	}
	return filepath.Join(webpDir, deviceID), nil
}

// ListSystemApps returns a thread-safe copy of the system apps cache.
func (s *Server) ListSystemApps() []apps.AppMetadata {
	s.systemAppsCacheMutex.RLock()
	defer s.systemAppsCacheMutex.RUnlock()

	list := make([]apps.AppMetadata, len(s.systemAppsCache))
	copy(list, s.systemAppsCache)
	return list
}

func (s *Server) RefreshSystemAppsCache() {
	if err := s.replaceSystemAppsCache(); err != nil {
		slog.Error("Failed to refresh system apps cache", "error", err)
	}
}

func (s *Server) replaceSystemAppsCache() error {
	slog.Info("Refreshing system apps cache")
	refreshedApps, err := apps.ListSystemApps(s.DataDir)
	if err != nil {
		s.systemAppsCacheStale.Store(true)
		return err
	}
	s.systemAppsCacheStale.Store(false)

	// Remember which app store commit is installed, for apps that ask
	// (server.system_apps_commit()). Missing or unreadable repos leave it empty.
	commit, commitTime, err := gitutils.HeadCommit(filepath.Join(s.DataDir, "system-apps"))
	if err != nil {
		slog.Debug("Could not read system apps commit", "error", err)
		commit, commitTime = "", time.Time{}
	}

	s.systemAppsCacheMutex.Lock()
	s.systemAppsCache = refreshedApps
	s.systemAppsCommit = commit
	s.systemAppsCommitTime = commitTime
	count := len(s.systemAppsCache)
	s.systemAppsCacheMutex.Unlock()

	slog.Info("System apps cache refreshed", "count", count)
	return nil
}

// getAppMetadata retrieves metadata for an app path, checking the system cache first,
// then falling back to reading the manifest.yaml from disk.
func (s *Server) getAppMetadata(ctx context.Context, owner, appPath string) *apps.AppMetadata {
	if appPath == "" {
		return nil
	}

	if provider, appID, ok := s.parseExternalAppPath(appPath); ok {
		if ctx == nil {
			ctx = context.Background()
		}
		listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		extApps, err := provider.ListApps(listCtx)
		if err == nil {
			for _, ext := range extApps {
				if ext.ID == appID {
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
					return &apps.AppMetadata{
						Manifest: manifest,
						Path:     appPath,
					}
				}
			}
		}
	}

	var appMetadata *apps.AppMetadata
	appDir := filepath.ToSlash(filepath.Dir(appPath))

	s.systemAppsCacheMutex.RLock()
	for i := range s.systemAppsCache {
		metaPath := s.systemAppsCache[i].Path
		// Check for exact match (if appPath is the directory) or parent directory match (if appPath is a file)
		if appPath == metaPath || appDir == metaPath {
			meta := s.systemAppsCache[i]
			appMetadata = &meta
			break
		}
	}
	s.systemAppsCacheMutex.RUnlock()

	if appMetadata != nil {
		return appMetadata
	}

	// Fallback: Check for manifest.yaml in app directory
	src, err := s.openAppSource(owner, appPath)
	if err != nil {
		return nil
	}
	defer func() { _ = src.Close() }()

	data, err := src.Root.ReadFile("manifest.yaml")
	if err != nil {
		return nil
	}
	m := apps.Manifest{RecommendedInterval: 10}
	if err := yaml.Unmarshal(data, &m); err != nil {
		slog.Debug("Failed to unmarshal manifest for fallback", "path", appPath, "error", err)
		return nil
	}
	return &apps.AppMetadata{
		Manifest: m,
	}
}

func (s *Server) getSetting(key string) (string, error) {
	setting, err := gorm.G[data.Setting](s.DB).Where("key = ?", key).First(context.Background())
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", err
	}
	return setting.Value, nil
}

func (s *Server) setSetting(key, value string) error {
	setting := data.Setting{Key: key, Value: value}
	return gorm.G[data.Setting](s.DB, clause.OnConflict{UpdateAll: true}).Create(context.Background(), &setting)
}

// setSettings saves several settings in one transaction, so they change together.
func (s *Server) setSettings(values map[string]string) error {
	settings := make([]data.Setting, 0, len(values))
	for key, value := range values {
		settings = append(settings, data.Setting{Key: key, Value: value})
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		return gorm.G[data.Setting](tx, clause.OnConflict{UpdateAll: true}).CreateInBatches(context.Background(), &settings, len(settings))
	})
}

// publicBaseURL returns the admin's https:// URL when it is a public hostname,
// which hosted servers use to prove their identity.
func publicBaseURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || (parsed.Port() != "" && parsed.Port() != "443") {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	if net.ParseIP(host) != nil || !strings.Contains(host, ".") || host == "localhost" ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".localhost") {
		return ""
	}
	return "https://" + host
}

// localReturnPath accepts only same-site paths, so the form cannot redirect elsewhere.
func localReturnPath(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.HasPrefix(raw, "/\\") || strings.ContainsAny(raw, "\r\n") {
		return "/settings/admin"
	}
	return raw
}

func (s *Server) notifyDashboard(username string, event WSEvent) {
	data, err := json.Marshal(event)
	if err != nil {
		slog.Error("Failed to marshal WS event", "error", err)
		return
	}
	s.Broadcaster.Notify("user:"+username, data)

	if event.DeviceID != "" {
		// Signal device loop to reload (empty message triggers DB reload in wsWriteLoop)
		s.Broadcaster.Notify(event.DeviceID, nil)
	}
}

// GetBaseURL constructs the external base URL from the incoming request or server configuration.
func (s *Server) GetBaseURL(r *http.Request) string {
	if r == nil {
		host := s.Config.Host
		if host == "" {
			host = "localhost"
		}
		if s.Config.Port != "" && s.Config.Port != "80" && s.Config.Port != "443" {
			host = net.JoinHostPort(host, s.Config.Port)
		}
		scheme := "http"
		if s.Config.SSLKeyFile != "" && s.Config.SSLCertFile != "" {
			scheme = "https"
		}
		return fmt.Sprintf("%s://%s", scheme, host)
	}

	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}

	if port := r.Header.Get("X-Forwarded-Port"); port != "" {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = net.JoinHostPort(host, port)
	}

	return fmt.Sprintf("%s://%s", scheme, host)
}

// GetDeviceBaseURL resolves the base URL for device communication, normalizing WebSocket URLs to HTTP.
func (s *Server) GetDeviceBaseURL(device *data.Device) string {
	if device != nil {
		if base := deviceURLBase(device.ImgURL); base != "" {
			return base
		}
	}
	return s.GetBaseURL(nil)
}

// deviceURLBase returns the scheme and host of a device URL, such as
// "http://192.168.1.10:8000" for "ws://192.168.1.10:8000/abc/ws", or "" if it
// isn't a usable URL.
func deviceURLBase(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := u.Scheme
	switch scheme {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	case "http", "https":
	default:
		return ""
	}
	return fmt.Sprintf("%s://%s", scheme, u.Host)
}

func (s *Server) getImageURL(r *http.Request, deviceID string) string {
	baseURL := s.GetBaseURL(r)
	return fmt.Sprintf("%s/%s/next", baseURL, deviceID)
}

func (s *Server) getImageURLWithKey(r *http.Request, deviceID string, apiKey string) string {
	u := s.getImageURL(r, deviceID)
	if apiKey != "" {
		u += "?key=" + apiKey
	}
	return u
}

// appendKeyToURLString appends ?key=apiKey (or &key=apiKey) to a URL string.
// It first removes any existing key parameter to avoid double-append.
func appendKeyToURLString(rawURL string, apiKey string) string {
	if apiKey == "" || rawURL == "" {
		return rawURL
	}

	// Remove existing key parameter first to avoid double-append
	rawURL = removeKeyFromURLString(rawURL)

	if strings.Contains(rawURL, "?") {
		return rawURL + "&key=" + apiKey
	}
	return rawURL + "?key=" + apiKey
}

// removeKeyFromURLString removes the key query parameter from a URL string.
func removeKeyFromURLString(rawURL string) string {
	if rawURL == "" {
		return rawURL
	}

	// Simple regex-free approach
	u, err := url.Parse(rawURL)
	if err != nil {
		// If parsing fails, do simple string replacement
		re := regexp.MustCompile(`([?&])key=[^&]*(&|$)`)
		result := re.ReplaceAllString(rawURL, "$1")
		result = strings.TrimSuffix(result, "?")
		result = strings.TrimSuffix(result, "&")
		return result
	}

	query := u.Query()
	query.Del("key")
	u.RawQuery = query.Encode()
	return u.String()
}

// extractDeviceKey extracts the device API key from the request.
// It checks the "key" query parameter first, then the Authorization: Bearer header.
func extractDeviceKey(r *http.Request) string {
	if key := r.URL.Query().Get("key"); key != "" {
		return key
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}

func (s *Server) getWebsocketURL(r *http.Request, deviceID string) string {
	baseURL := s.GetBaseURL(r)
	wsScheme := "ws"
	if strings.HasPrefix(baseURL, "https") {
		wsScheme = "wss"
	}
	return fmt.Sprintf("%s://%s/%s/ws", wsScheme, r.Host, deviceID)
}

func (s *Server) getWebsocketURLWithKey(r *http.Request, deviceID string, apiKey string) string {
	u := s.getWebsocketURL(r, deviceID)
	if apiKey != "" {
		u += "?key=" + apiKey
	}
	return u
}

var rebootPayloadJSON = []byte(`{"reboot":true}`)

func (s *Server) sendRebootCommand(ctx context.Context, deviceID string) error {
	if _, err := gorm.G[data.Device](s.DB).Where("id = ?", deviceID).Update(ctx, "pending_reboot", true); err != nil {
		return err
	}
	s.Broadcaster.Notify(deviceID, DeviceCommandMessage{Payload: rebootPayloadJSON})
	return nil
}

func (s *Server) sendFirmwareSettingsCommand(ctx context.Context, deviceID string, payload map[string]any) error {
	if imageURL, ok := payload["image_url"].(string); ok && imageURL != "" {
		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", deviceID).Update(ctx, "pending_image_url", imageURL); err != nil {
			return err
		}
	}

	jsonPayload, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.Broadcaster.Notify(deviceID, DeviceCommandMessage{Payload: jsonPayload})
	return nil
}

// otaURLFromCommandPayload extracts an OTA download URL from a device WebSocket command.
func otaURLFromCommandPayload(payload []byte) (string, bool) {
	var cmd struct {
		OTAURL string `json:"ota_url"`
	}
	if err := json.Unmarshal(payload, &cmd); err != nil || cmd.OTAURL == "" {
		return "", false
	}
	return cmd.OTAURL, true
}

// clearPendingOTAIfMatching clears a staged OTA URL only when it matches what was delivered.
// When zero rows match (the row was already cleared or replaced in storage), it refreshes
// device.PendingUpdateURL from storage so in-memory state does not remain stale.
// It returns true only when storage is confirmed to no longer hold deliveredURL.
func (s *Server) clearPendingOTAIfMatching(ctx context.Context, device *data.Device, deliveredURL string) bool {
	if deliveredURL == "" {
		return true
	}
	rows, err := gorm.G[data.Device](s.DB).Where("id = ? AND pending_update_url = ?", device.ID, deliveredURL).Update(ctx, "pending_update_url", "")
	if err != nil {
		slog.Error("Failed to clear pending update", "error", err, "device", device.ID)
		return false
	}
	if rows > 0 {
		device.PendingUpdateURL = ""
		return true
	}
	fresh, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).First(ctx)
	if err != nil {
		slog.Error("Failed to refresh pending update after zero-row clear", "error", err, "device", device.ID)
		return false
	}
	device.PendingUpdateURL = fresh.PendingUpdateURL
	return device.PendingUpdateURL != deliveredURL
}

// sendPendingHTTPDeviceHeaders injects pending sound, volume, and OTA headers into HTTP device responses.
func (s *Server) sendPendingHTTPDeviceHeaders(w http.ResponseWriter, ctx context.Context, device *data.Device) {
	if updateURL := device.PendingUpdateURL; updateURL != "" {
		slog.Info("Sending OTA update header", "device", device.ID, "url", updateURL)
		w.Header().Set("Tronbyt-OTA-URL", updateURL)
		s.clearPendingOTAIfMatching(ctx, device, updateURL)
	}

	if imageURL := device.PendingImageURL; imageURL != "" {
		slog.Info("Sending image URL update header", "device", device.ID, "url", imageURL)
		w.Header().Set("Tronbyt-Image-URL", imageURL)

		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "pending_image_url", ""); err != nil {
			slog.Error("Failed to clear pending image URL", "error", err)
		} else {
			device.PendingImageURL = ""
		}
	}

	if device.PendingReboot {
		slog.Info("Sending reboot header", "device", device.ID)
		w.Header().Set("Tronbyt-Reboot", "true")

		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "pending_reboot", false); err != nil {
			slog.Error("Failed to clear pending reboot", "error", err)
		} else {
			device.PendingReboot = false
		}
	}

	if device.PendingSound != "" {
		if !device.IsMuted() {
			slog.Info("Sending sound header", "device", device.ID, "sound", device.PendingSound)
			w.Header().Set("Tronbyt-Sound", device.PendingSound)
			w.Header().Set("Tronbyt-Volume", strconv.Itoa(device.GetEffectiveVolume()))
		} else {
			slog.Debug("Dropping pending sound: device is muted", "device", device.ID)
		}

		if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "pending_sound", ""); err != nil {
			slog.Error("Failed to clear pending sound", "error", err)
		} else {
			device.PendingSound = ""
		}
	}
}

// orderedAppsPreload defines a GORM preload function to sort associated apps by their 'order' field.
var orderedAppsPreload = func(db gorm.PreloadBuilder) error {
	db.Order(clause.OrderByColumn{Column: clause.Column{Name: "order"}, Desc: false})
	return nil
}

var validAppIDRegex = regexp.MustCompile(`^[a-zA-Z0-9_\-]+$`)

// sanitizeAppID ensures an external app ID contains only safe alphanumeric, underscore, or hyphen characters.
func sanitizeAppID(appID string) (string, error) {
	if !validAppIDRegex.MatchString(appID) {
		return "", fmt.Errorf("invalid app ID %q: must contain only alphanumeric characters, underscores, and hyphens", appID)
	}
	return appID, nil
}

// isBlockedMetadataIP returns true if the IP belongs to link-local, AWS IPv6 IMDS, or cloud metadata ranges.
func isBlockedMetadataIP(ip net.IP) bool {
	return providers.IsBlockedMetadataIP(ip)
}

// validateExternalProviderURL ensures provider URLs use HTTP/HTTPS, do not include embedded credentials,
// and do not point to cloud metadata or link-local addresses.
func validateExternalProviderURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("URL scheme must be http or https")
	}
	if parsed.User != nil {
		return errors.New("URL credentials are not permitted")
	}
	host := parsed.Hostname()
	if host == "" {
		return errors.New("URL host cannot be empty")
	}

	// Block AWS / GCP / Azure / Alibaba link-local and cloud metadata IPs
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedMetadataIP(ip) {
			return errors.New("link-local and cloud metadata IP addresses are not permitted")
		}
	} else if strings.EqualFold(host, "instance-data") ||
		strings.EqualFold(host, "metadata.google.internal") ||
		strings.EqualFold(host, "metadata.azure.internal") ||
		strings.EqualFold(host, "metadata.turing.com") {
		return errors.New("cloud metadata endpoints are not permitted")
	} else if ips, err := net.LookupIP(host); err == nil {
		if slices.ContainsFunc(ips, isBlockedMetadataIP) {
			return errors.New("URL host resolves to a prohibited cloud metadata or link-local address")
		}
	}

	return nil
}
