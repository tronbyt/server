package server

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tronbyt-server/internal/apps"
	"tronbyt-server/internal/auth"
	"tronbyt-server/internal/data"
	"tronbyt-server/internal/providers"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestHandleAddAppPost(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	// Mock SystemAppsCache
	s.systemAppsCache = []apps.AppMetadata{
		{
			ID:                  "Clock",
			RecommendedInterval: 5,
			Path:                "system-apps/apps/clock",
		},
	}

	appDir := filepath.Join(s.DataDir, "system-apps", "apps", "clock")
	require.NoError(t, os.MkdirAll(appDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "clock.star"), []byte("def main(): pass\n"), 0644))

	form := url.Values{}
	form.Add("name", "Clock")
	form.Add("path", "system-apps/apps/clock/clock.star")
	form.Add("uinterval", "10") // Default

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/addapp", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleAddAppPost)
	handler.ServeHTTP(rr, req)

	// Verify DB
	var app data.App
	if err := s.DB.First(&app, "name = ?", "Clock").Error; err != nil {
		t.Fatalf("App not created")
	}

	// Check that form value is used (10)
	if app.UInterval != 10 {
		t.Errorf("Expected uinterval 10 (from form), got %d", app.UInterval)
	}

	// Check Enabled default
	if !app.Enabled {
		t.Errorf("App should be enabled")
	}
}

func TestHandleCommunityAppInstallGet(t *testing.T) {
	s := newTestServer(t)
	installedPath := "system-apps/apps/solarbeams"
	user := data.User{
		Username: "testuser",
		Devices: []data.Device{
			{ID: "kitchen", Name: "Kitchen", Username: "testuser", Type: data.DeviceRaspberryPi, Apps: []*data.App{{Name: "solar-beams", Path: &installedPath}}},
			{ID: "office", Name: "Office", Username: "testuser", Type: data.DeviceRaspberryPiWide},
			{ID: "hall", Name: "Hall", Username: "testuser", Type: data.DeviceRaspberryPiSquare},
		},
	}
	s.systemAppsCache = []apps.AppMetadata{{
		ID:            "solar-beams",
		Name:          "Solar Beams",
		Author:        "brombromb",
		Summary:       "Solar visualisation",
		Desc:          "Kinetic visualisation of sunlight.",
		Supports2x:    true,
		Supports64x64: true,
		Published:     "2025-01-20",
		Updated:       "2026-05-15T00:04:16Z",
		Path:          "system-apps/apps/solarbeams",
		Preview:       "solarbeams/solarbeams.webp",
		Preview2x:     "solarbeams/solarbeams@2x.webp",
		PreviewSquare: "solarbeams/solarbeams@64x64.webp",
	}}

	req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallGet(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "Solar Beams")
	assert.Contains(t, rr.Body.String(), "brombromb")
	assert.Contains(t, rr.Body.String(), "Solar visualisation")
	assert.Contains(t, rr.Body.String(), "Kinetic visualisation of sunlight.")
	assert.Contains(t, rr.Body.String(), "Standard / 1x")
	assert.Contains(t, rr.Body.String(), "Wide / 2x")
	assert.Contains(t, rr.Body.String(), "Square")
	assert.Contains(t, rr.Body.String(), "20 January 2025")
	assert.Contains(t, rr.Body.String(), "15 May 2026")
	assert.NotContains(t, rr.Body.String(), "2026-05-15T00:04:16Z</time>")
	assert.Contains(t, rr.Body.String(), "Kitchen")
	assert.Contains(t, rr.Body.String(), "Office")
	assert.Contains(t, rr.Body.String(), "Hall")
	assert.Contains(t, rr.Body.String(), "/preview/app/solar-beams?display=standard")
	assert.Contains(t, rr.Body.String(), "/preview/app/solar-beams?display=wide")
	assert.Contains(t, rr.Body.String(), "/preview/app/solar-beams?display=square")
	assert.Regexp(t, `width: 128px;\s+aspect-ratio: 64 / 32`, rr.Body.String())
	assert.Regexp(t, `width: 256px;\s+aspect-ratio: 128 / 64`, rr.Body.String())
	assert.Regexp(t, `width: 128px;\s+aspect-ratio: 64 / 64`, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "Add to which device?")
	assert.Equal(t, 1, strings.Count(rr.Body.String(), `class="install-device-installed">Installed</span>`))
	assert.NotContains(t, rr.Body.String(), "Add Solar Beams to which device?")
	assert.NotContains(t, rr.Body.String(), "Community App")
	assert.Contains(t, rr.Body.String(), "Add to Kitchen")
	assert.Contains(t, rr.Body.String(), `alt="Solar Beams preview on Kitchen"`)

	// The page is translated, including the device names placed inside sentences
	req = httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
	req.Header.Set("Accept-Language", "de")
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr = httptest.NewRecorder()

	s.handleCommunityAppInstallGet(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "Zu welchem Gerät hinzufügen?")
	assert.Contains(t, rr.Body.String(), "Zu Kitchen hinzufügen")
	assert.Contains(t, rr.Body.String(), `alt="Vorschau von Solar Beams auf Kitchen"`)
	assert.Contains(t, rr.Body.String(), "Quadratisch")
}

// The install page links back to the app's page in the App Viewer, built from APPS_VIEWER_URL only, and shows its
// details without blank lines around the values.
func TestHandleCommunityAppInstallGetLinksBackToAppViewer(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser", Devices: []data.Device{{ID: "kitchen", Name: "Kitchen", Username: "testuser", Type: data.DeviceTidbytGen2}}}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams", Author: "brombomb", Published: "2025-01-20",
		Path: "system-apps/apps/solarbeams", Preview: "solarbeams/solarbeams.webp",
	}}
	render := func(viewerURL string) string {
		s.Config.AppsViewerURL = viewerURL
		req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
		req.SetPathValue("app", "solarbeams")
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
		rr := httptest.NewRecorder()
		s.handleCommunityAppInstallGet(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		return rr.Body.String()
	}

	body := render("https://viewer.example/apps/")
	assert.Contains(t, body, `href="https://viewer.example/apps/details/solarbeams"`)
	assert.Contains(t, body, "Back to App Viewer")
	// Values may sit on their own lines in the markup; the page doesn't show that whitespace
	assert.Regexp(t, `<dd>\s*brombomb\s*</dd>`, body)
	assert.Regexp(t, `<dd>\s*<time datetime="2025-01-20">20 January 2025</time>\s*</dd>`, body)

	for _, viewerURL := range []string{"", "not a url", "http://viewer.example/apps/", "javascript:alert(1)"} {
		assert.NotContains(t, render(viewerURL), "Back to App Viewer", viewerURL)
	}
}

func TestAppsViewerAppURL(t *testing.T) {
	s := newTestServer(t)
	s.Config.AppsViewerURL = "https://viewer.example/apps/?x=1#top"
	assert.Equal(t, "https://viewer.example/apps/details/solar%20beams", s.appsViewerAppURL("solar beams"))
	s.Config.AppsViewerURL = "https://apps.tronbyt.com"
	assert.Equal(t, "https://apps.tronbyt.com/details/clock", s.appsViewerAppURL("clock"))
}

func TestFormatManifestDate(t *testing.T) {
	tests := map[string]string{
		"RFC 3339":       "2026-05-15T00:04:16Z",
		"date only":      "2026-05-15",
		"date and time":  "2026-05-15 13:45",
		"empty":          "",
		"unknown format": "May 2026",
	}

	want := map[string]string{
		"RFC 3339":       "15 May 2026",
		"date only":      "15 May 2026",
		"date and time":  "15 May 2026",
		"empty":          "",
		"unknown format": "May 2026",
	}

	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want[name], formatManifestDate(input))
		})
	}
}

func TestHandleCommunityAppInstallGetWithoutDevicesOffersDeviceCreation(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser"}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}

	req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallGet(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "You need to set up a Tronbyt device before adding an app.")
	assert.Contains(t, rr.Body.String(), `href="/devices/create"`)
	assert.Contains(t, rr.Body.String(), "Create Device")
	assert.NotContains(t, rr.Body.String(), `method="post"`)
}

func TestHandleCommunityAppInstallGetShowsChooserForOneCompatibleDevice(t *testing.T) {
	s := newTestServer(t)
	user := data.User{
		Username: "testuser",
		Devices:  []data.Device{{ID: "kitchen", Name: "Kitchen", Username: "testuser"}},
	}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}

	req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallGet(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "Add to which device?")
	assert.Contains(t, rr.Body.String(), "Kitchen")
	assert.Contains(t, rr.Body.String(), `name="device_id"`)
	assert.Contains(t, rr.Body.String(), `value="kitchen"`)
	assert.NotContains(t, rr.Body.String(), `.requestSubmit()`)

	var count int64
	require.NoError(t, s.DB.Model(&data.App{}).Count(&count).Error)
	assert.Zero(t, count, "GET must not create the app before the form POST")
}

func TestHandleCommunityAppInstallShowsIncompatibleSquareDevice(t *testing.T) {
	s := newTestServer(t)
	user := data.User{
		Username: "testuser",
		Devices: []data.Device{{
			ID:       "square",
			Name:     "Square display",
			Username: "testuser",
			Type:     data.DeviceRaspberryPiSquare,
		}},
	}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path:    "system-apps/apps/solarbeams",
		Preview: "solarbeams/solarbeams.webp",
	}}

	req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallGet(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "Square display")
	assert.Contains(t, rr.Body.String(), "This app is not compatible with Square displays.")
	assert.Contains(t, rr.Body.String(), "disabled")
	assert.NotContains(t, rr.Body.String(), `id="install-community-app"`)
	assert.NotContains(t, rr.Body.String(), `.requestSubmit()`)
}

func TestCommunityAppInstallPostRejectsCrossSiteRequests(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/apps/clock/install", strings.NewReader("device_id=kitchen"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rr := httptest.NewRecorder()

	s.Router.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestHandleAppsViewerConnection(t *testing.T) {
	s := newTestServer(t)
	s.Config.AppsViewerURL = "https://viewer.example/apps/"

	t.Run("redirects a valid request to the configured viewer", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/integrations/apps-viewer/connect?state=0123456789abcdef", nil)
		rr := httptest.NewRecorder()

		s.handleAppsViewerConnection(rr, req)

		require.Equal(t, http.StatusSeeOther, rr.Code)
		assert.Equal(t, "no-store", rr.Header().Get("Cache-Control"))
		assert.Equal(t, "https://viewer.example/apps/?state=0123456789abcdef&tronbyt_connection=confirmed", rr.Header().Get("Location"))
	})

	t.Run("rejects an invalid state", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/integrations/apps-viewer/connect?state=too-short", nil)
		rr := httptest.NewRecorder()

		s.handleAppsViewerConnection(rr, req)

		assert.Equal(t, http.StatusBadRequest, rr.Code)
	})
}

func TestAppsViewerCallbackRequiresHTTPSForPublicHosts(t *testing.T) {
	s := newTestServer(t)

	for _, callback := range []string{
		"http://localhost:8888/app-viewer/",
		"http://viewer:8888/app-viewer/",
		"http://viewer.local:8888/app-viewer/",
		"http://viewer.home.arpa:8888/app-viewer/",
		"http://127.0.0.1:8888/app-viewer/",
		"http://192.168.1.20:8888/app-viewer/",
		"http://[::1]:8888/app-viewer/",
		"http://[fd00::20]:8888/app-viewer/",
		"http://[fe80::1]:8888/app-viewer/",
	} {
		t.Run("allows "+callback, func(t *testing.T) {
			s.Config.AppsViewerURL = callback
			redirect, err := s.appsViewerCallbackURL("0123456789abcdef")
			require.NoError(t, err)
			assert.Contains(t, redirect, "tronbyt_connection=confirmed")
		})
	}

	for _, callback := range []string{
		"http://viewer.example/app-viewer/",
		"http://8.8.8.8/app-viewer/",
		"http://172.32.0.1/app-viewer/",
		// A public IPv6 address has no dots, but it isn't a local name
		"http://[2001:4860:4860::8888]/app-viewer/",
	} {
		t.Run("rejects "+callback, func(t *testing.T) {
			s.Config.AppsViewerURL = callback
			_, err := s.appsViewerCallbackURL("0123456789abcdef")
			require.ErrorContains(t, err, "must use HTTPS")
		})
	}

	s.Config.AppsViewerURL = "https://viewer.example/app-viewer/"
	_, err := s.appsViewerCallbackURL("0123456789abcdef")
	require.NoError(t, err)
}

func TestAppsViewerConnectionResumesAfterPasswordLogin(t *testing.T) {
	s := newTestServer(t)
	s.Config.AppsViewerURL = "https://viewer.example/apps/"
	passwordHash, err := auth.HashPassword("correct horse battery staple")
	require.NoError(t, err)
	require.NoError(t, s.DB.Create(&data.User{Username: "testuser", Password: passwordHash}).Error)

	testServer := httptest.NewServer(s)
	t.Cleanup(testServer.Close)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	connectPath := "/integrations/apps-viewer/connect?state=0123456789abcdef"
	response, err := client.Get(testServer.URL + connectPath)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusSeeOther, response.StatusCode)
	assert.Equal(t, "/auth/login", response.Header.Get("Location"))

	form := url.Values{
		"username": {"testuser"},
		"password": {"correct horse battery staple"},
	}
	response, err = client.PostForm(testServer.URL+"/auth/login", form)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusSeeOther, response.StatusCode)
	assert.Equal(t, connectPath, response.Header.Get("Location"))

	response, err = client.Get(testServer.URL + connectPath)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusSeeOther, response.StatusCode)
	assert.Equal(t, "https://viewer.example/apps/?state=0123456789abcdef&tronbyt_connection=confirmed", response.Header.Get("Location"))
}

func TestDashboardWebSocketHandshakeDoesNotBecomePostLoginRedirect(t *testing.T) {
	s := newTestServer(t)
	passwordHash, err := auth.HashPassword("correct horse battery staple")
	require.NoError(t, err)
	require.NoError(t, s.DB.Create(&data.User{Username: "testuser", Password: passwordHash}).Error)

	testServer := httptest.NewServer(s)
	t.Cleanup(testServer.Close)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	req, err := http.NewRequest(http.MethodGet, testServer.URL+"/ws", nil)
	require.NoError(t, err)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	response, err := client.Do(req)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusSeeOther, response.StatusCode)
	assert.Equal(t, "/auth/login", response.Header.Get("Location"))

	form := url.Values{"username": {"testuser"}, "password": {"correct horse battery staple"}}
	response, err = client.PostForm(testServer.URL+"/auth/login", form)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusSeeOther, response.StatusCode)
	assert.Equal(t, "/", response.Header.Get("Location"))
}

// The settings pages check the sign-in themselves rather than through RequireLogin; they return there after sign-in too.
func TestSettingsPagesResumeAfterPasswordLogin(t *testing.T) {
	s := newTestServer(t)
	passwordHash, err := auth.HashPassword("correct horse battery staple")
	require.NoError(t, err)
	require.NoError(t, s.DB.Create(&data.User{Username: "testuser", Password: passwordHash}).Error)

	testServer := httptest.NewServer(s)
	t.Cleanup(testServer.Close)

	for _, page := range []string{"/settings/account", "/settings/content", "/settings/debug"} {
		t.Run(page, func(t *testing.T) {
			jar, err := cookiejar.New(nil)
			require.NoError(t, err)
			client := &http.Client{
				Jar: jar,
				CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}

			response, err := client.Get(testServer.URL + page)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusSeeOther, response.StatusCode)
			assert.Equal(t, "/auth/login", response.Header.Get("Location"))

			form := url.Values{"username": {"testuser"}, "password": {"correct horse battery staple"}}
			response, err = client.PostForm(testServer.URL+"/auth/login", form)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusSeeOther, response.StatusCode)
			assert.Equal(t, page, response.Header.Get("Location"))
		})
	}
}

func TestHandleCommunityAppInstallPost(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser"}
	require.NoError(t, s.DB.Create(&user).Error)
	device := data.Device{ID: "kitchen", Name: "Kitchen", Username: user.Username}
	require.NoError(t, s.DB.Create(&device).Error)
	user.Devices = []data.Device{device}
	s.systemAppsCache = []apps.AppMetadata{{
		ID:                  "solar-beams",
		Name:                "Solar Beams",
		RecommendedInterval: 5,
		Path:                "system-apps/apps/solarbeams",
	}}
	appDir := filepath.Join(s.DataDir, "system-apps", "apps", "solarbeams")
	require.NoError(t, os.MkdirAll(appDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "solar_beams.star"), []byte("def main(): pass\n"), 0644))

	form := url.Values{"device_id": {device.ID}}
	req := httptest.NewRequest(http.MethodPost, "/apps/solarbeams/install", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallPost(rr, req)

	require.Equal(t, http.StatusSeeOther, rr.Code)
	assert.Regexp(t, `^/devices/kitchen/[0-9]+/config\?delete_on_cancel=true$`, rr.Header().Get("Location"))

	var installed data.App
	require.NoError(t, s.DB.Where("device_id = ?", device.ID).First(&installed).Error)
	assert.Equal(t, "solar-beams", installed.Name)
	assert.Equal(t, 5, installed.UInterval)
	require.NotNil(t, installed.Path)
	assert.Equal(t, "system-apps/apps/solarbeams", *installed.Path)
}

func TestHandleCommunityAppInstallPostKeepsZeroRecommendedInterval(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser"}
	require.NoError(t, s.DB.Create(&user).Error)
	device := data.Device{ID: "kitchen", Name: "Kitchen", Username: user.Username}
	require.NoError(t, s.DB.Create(&device).Error)
	user.Devices = []data.Device{device}
	s.systemAppsCache = []apps.AppMetadata{{
		ID:                  "analog-clock",
		Name:                "Analog Clock",
		RecommendedInterval: 0,
		Path:                "system-apps/apps/analogclock",
	}}
	appDir := filepath.Join(s.DataDir, "system-apps", "apps", "analogclock")
	require.NoError(t, os.MkdirAll(appDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "analog_clock.star"), []byte("def main(): pass\n"), 0644))

	form := url.Values{"device_id": {device.ID}}
	req := httptest.NewRequest(http.MethodPost, "/apps/analogclock/install", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("app", "analogclock")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallPost(rr, req)

	require.Equal(t, http.StatusSeeOther, rr.Code)

	var installed data.App
	require.NoError(t, s.DB.Where("device_id = ?", device.ID).First(&installed).Error)
	assert.Equal(t, 0, installed.UInterval)
}

func TestHandleCommunityAppInstallPostRejectsIncompatibleSquareDevice(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser"}
	require.NoError(t, s.DB.Create(&user).Error)
	device := data.Device{
		ID:       "square",
		Name:     "Square display",
		Username: user.Username,
		Type:     data.DeviceRaspberryPiSquare,
	}
	require.NoError(t, s.DB.Create(&device).Error)
	user.Devices = []data.Device{device}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}

	form := url.Values{"device_id": {device.ID}}
	req := httptest.NewRequest(http.MethodPost, "/apps/solarbeams/install", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetPathValue("app", "solarbeams")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	rr := httptest.NewRecorder()

	s.handleCommunityAppInstallPost(rr, req)

	require.Equal(t, http.StatusConflict, rr.Code)
	assert.Contains(t, rr.Body.String(), "not compatible")
	var count int64
	require.NoError(t, s.DB.Model(&data.App{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestHandleCommunityAppInstallRejectsUnknownDevice(t *testing.T) {
	s := newTestServer(t)
	user := data.User{
		Username: "testuser",
		Devices:  []data.Device{{ID: "kitchen", Username: "testuser"}},
	}
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}

	t.Run("device belonging to another user", func(t *testing.T) {
		form := url.Values{"device_id": {"someone-elses-device"}}
		req := httptest.NewRequest(http.MethodPost, "/apps/solarbeams/install", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetPathValue("app", "solarbeams")
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
		rr := httptest.NewRecorder()

		s.handleCommunityAppInstallPost(rr, req)

		assert.Equal(t, http.StatusNotFound, rr.Code)
	})
}

func TestHandleAddAppGet_CustomAppFilters(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	s.systemAppsCache = []apps.AppMetadata{{ID: "Clock", Name: "Clock"}}

	appDir := filepath.Join(s.DataDir, "users", "testuser", "repo", "apps", "myclock")
	require.NoError(t, os.MkdirAll(appDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "myclock.star"), []byte("load()"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "manifest.yaml"), []byte("category: time\ntags: [retro]\n"), 0o644))

	req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/addapp", nil)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	http.HandlerFunc(s.handleAddAppGet).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()

	// The custom section gets the same filter controls as the system section...
	for _, id := range []string{`id="custom_search"`, `id="category_custom_search"`, `id="hide_installed_custom_search"`, `id="show_broken_custom_search"`, `id="sort_custom_search"`} {
		assert.Contains(t, body, id)
	}
	// ...and its manifest metadata reaches the card for filtering.
	assert.Contains(t, body, `data-category="time"`)
	assert.Contains(t, body, `data-tags="retro"`)
	// Custom apps have no install counts, so only the system sort offers Popularity.
	assert.Equal(t, 1, strings.Count(body, `value="installs"`))
}

func TestHandleConfigAppPost(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)
	app := data.App{
		DeviceID: "testdevice",
		Iname:    "100",
		Name:     "TestApp",
		Enabled:  true,
	}
	s.DB.Create(&app)

	// JSON payload
	payload := `{"enabled": false, "autopin": true, "uinterval": 30, "display_time": 10, "notes": "Updated", "config": {"key": "val"}}`

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/100/config", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleConfigAppPost)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	var updatedApp data.App
	s.DB.First(&updatedApp, "iname = ?", "100")
	if updatedApp.Enabled {
		t.Errorf("App should be disabled")
	}
	if !updatedApp.AutoPin {
		t.Errorf("App should be auto-pinned")
	}
	if val, ok := updatedApp.Config["key"].(string); !ok || val != "val" {
		t.Errorf("App config not updated")
	}
	assert.Equal(t, 30, updatedApp.UInterval)
}

func TestHandleConfigAppPost_ZeroUIntervalPreservedForClocks(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)
	app := data.App{
		DeviceID:  "testdevice",
		Iname:     "100",
		Name:      "ClockApp",
		UInterval: 10,
		Enabled:   true,
	}
	s.DB.Create(&app)

	payload := `{"enabled": true, "uinterval": 0, "display_time": 10}`

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/100/config", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleConfigAppPost)
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusSeeOther, rr.Code)

	var updatedApp data.App
	s.DB.First(&updatedApp, "iname = ?", "100")
	assert.Equal(t, 0, updatedApp.UInterval, "uinterval=0 must be preserved so clocks re-render on rotation")
}

func TestHandleConfigAppPost_TimeFormat(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)
	app := data.App{
		DeviceID: "testdevice",
		Iname:    "101",
		Name:     "TimeApp",
		Enabled:  true,
	}
	s.DB.Create(&app)

	// JSON payload with seconds in time
	payload := `{"start_time": "04:00:00", "end_time": "22:30:59"}`

	req, err := http.NewRequest(http.MethodPost, "/devices/testdevice/101/config", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleConfigAppPost)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	var updatedApp data.App
	s.DB.First(&updatedApp, "iname = ?", "101")

	if updatedApp.StartTime == nil {
		t.Error("Expected StartTime to be '04:00', but it was nil")
	} else if *updatedApp.StartTime != "04:00" {
		t.Errorf("Expected StartTime '04:00', got %q", *updatedApp.StartTime)
	}
	if updatedApp.EndTime == nil {
		t.Error("Expected EndTime to be '22:30', but it was nil")
	} else if *updatedApp.EndTime != "22:30" {
		t.Errorf("Expected EndTime '22:30', got %q", *updatedApp.EndTime)
	}
}

func TestHandleUploadAppPost_Zip(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	// Create a ZIP file in memory
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	// Add .star file
	f, err := zw.Create("testapp.star")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte("print('hello world')"))
	if err != nil {
		t.Fatal(err)
	}

	// Add .webp file (dummy content)
	f, err = zw.Create("testapp.webp")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte("fake image data"))
	if err != nil {
		t.Fatal(err)
	}

	// Add manifest.yaml
	f, err = zw.Create("manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte("packageName: manifest-app"))
	if err != nil {
		t.Fatal(err)
	}

	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	// Prepare Multipart Request
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "testapp.zip")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(part, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/uploadapp", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUploadAppPost)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	// Verify Extraction - should be in manifest-app based on packageName
	appDir := filepath.Join(s.DataDir, "users", "testuser", "apps", "manifest-app")
	if _, err := os.Stat(filepath.Join(appDir, "testapp.star")); os.IsNotExist(err) {
		t.Error("testapp.star not found in extracted dir (expected manifest-app dir)")
	}
	if _, err := os.Stat(filepath.Join(appDir, "testapp.webp")); os.IsNotExist(err) {
		t.Error("testapp.webp not found in extracted dir")
	}
	if _, err := os.Stat(filepath.Join(appDir, "manifest.yaml")); os.IsNotExist(err) {
		t.Error("manifest.yaml not found in extracted dir")
	}

	// Verify Preview - should match appName (manifest-app) inside appDir
	previewPath := filepath.Join(appDir, "manifest-app.webp")
	if _, err := os.Stat(previewPath); os.IsNotExist(err) {
		t.Errorf("Preview image not found in %s", previewPath)
	}
}

func TestHandleUploadAppPost_Zip_EdgeCases(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	tests := []struct {
		name           string
		zipContent     map[string]string
		zipFilename    string
		expectDirName  string // Name of the directory in users/testuser/apps/
		expectFiles    []string
		expectedStatus int
	}{
		{
			name: "No Manifest",
			zipContent: map[string]string{
				"script.star": "print('hello')",
			},
			zipFilename:    "nomanifest.zip",
			expectDirName:  "nomanifest",
			expectFiles:    []string{"script.star"},
			expectedStatus: http.StatusSeeOther,
		},
		{
			name: "Invalid PackageName",
			zipContent: map[string]string{
				"script.star":   "print('hello')",
				"manifest.yaml": "packageName: 'invalid name!'",
			},
			zipFilename:    "invalidpkg.zip",
			expectDirName:  "invalidpkg",
			expectFiles:    []string{"script.star", "manifest.yaml"},
			expectedStatus: http.StatusSeeOther,
		},
		{
			name: "Only Star",
			zipContent: map[string]string{
				"onlystar.star": "print('hello')",
			},
			zipFilename:    "onlystar.zip",
			expectDirName:  "onlystar",
			expectFiles:    []string{"onlystar.star"},
			expectedStatus: http.StatusSeeOther,
		},
		{
			name: "Only Webp",
			zipContent: map[string]string{
				"image.webp": "fake image data",
			},
			zipFilename:    "onlywebp.zip",
			expectDirName:  "onlywebp",
			expectFiles:    []string{"image.webp"},
			expectedStatus: http.StatusSeeOther,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Create ZIP
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			for name, content := range tc.zipContent {
				f, err := zw.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.Write([]byte(content))
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}

			// Create Request
			body := &bytes.Buffer{}
			writer := multipart.NewWriter(body)
			part, err := writer.CreateFormFile("file", tc.zipFilename)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(part, &buf)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/uploadapp", body)
			req.Header.Set("Content-Type", writer.FormDataContentType())

			ctx := context.WithValue(req.Context(), userContextKey, &user)
			ctx = context.WithValue(ctx, deviceContextKey, &device)
			req = req.WithContext(ctx)

			rr := httptest.NewRecorder()
			handler := http.HandlerFunc(s.handleUploadAppPost)
			handler.ServeHTTP(rr, req)

			if rr.Code != tc.expectedStatus {
				t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, tc.expectedStatus)
			}

			if tc.expectDirName != "" {
				appDir := filepath.Join(s.DataDir, "users", "testuser", "apps", tc.expectDirName)
				if _, err := os.Stat(appDir); os.IsNotExist(err) {
					t.Errorf("App directory %s not found", appDir)
				}

				for _, f := range tc.expectFiles {
					if _, err := os.Stat(filepath.Join(appDir, f)); os.IsNotExist(err) {
						t.Errorf("File %s not found in app directory", f)
					}
				}
			}
		})
	}
}

func TestHandleUploadAppPost_CorruptedZip(t *testing.T) {
	s := newTestServer(t)
	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	// Create a corrupted zip (just random bytes)
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "corrupt.zip")
	if err != nil {
		t.Fatal(err)
	}
	_, err = part.Write([]byte("this is not a zip file"))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/uploadapp", body)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUploadAppPost)
	handler.ServeHTTP(rr, req)

	// Expecting 500 Internal Server Error because unzip fails
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("handler returned wrong status code for corrupt zip: got %v want %v", rr.Code, http.StatusInternalServerError)
	}
}

func TestHandleDeleteApp_UnpinsApp(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	iname := "app1"
	app := data.App{
		DeviceID: "testdevice",
		Iname:    iname,
		Name:     "Test App",
		Enabled:  true,
	}
	s.DB.Create(&app)

	// Pin the app
	if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(context.Background(), "pinned_app", iname); err != nil {
		t.Fatalf("failed to pin app: %v", err)
	}

	// Verify it is pinned
	var dev data.Device
	s.DB.First(&dev, "id = ?", "testdevice")
	if dev.PinnedApp == nil || *dev.PinnedApp != iname {
		t.Fatalf("Setup failed: app should be pinned")
	}

	// Create request
	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/"+iname+"/delete", nil)

	// Set context
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &dev) // Pass the device from DB
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleDeleteApp)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}

	// Verify app is deleted
	count, _ := gorm.G[data.App](s.DB).Where("device_id = ? AND iname = ?", "testdevice", iname).Count(context.Background(), "*")
	if count != 0 {
		t.Errorf("App was not deleted")
	}

	// Verify app is unpinned
	s.DB.First(&dev, "id = ?", "testdevice")
	if dev.PinnedApp != nil {
		t.Errorf("App was not unpinned, PinnedApp is: %v", *dev.PinnedApp)
	}
}

func TestHandleDeleteApp_NotPinned(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	iname := "app1"
	app := data.App{
		DeviceID: "testdevice",
		Iname:    iname,
		Name:     "Test App",
		Enabled:  true,
	}
	s.DB.Create(&app)

	// Ensure NOT pinned
	if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(context.Background(), "pinned_app", nil); err != nil {
		t.Fatalf("failed to unpin app: %v", err)
	}

	// Create request
	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/"+iname+"/delete", nil)

	// Set context
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleDeleteApp)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}

	// Verify app is deleted
	count, _ := gorm.G[data.App](s.DB).Where("device_id = ? AND iname = ?", "testdevice", iname).Count(context.Background(), "*")
	if count != 0 {
		t.Errorf("App was not deleted")
	}
}

func TestHandleDeleteApp_ClearsNightModeApp(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser", NightModeApp: "app1"}
	s.DB.Create(&device)

	iname := "app1"
	app := data.App{
		DeviceID: "testdevice",
		Iname:    iname,
		Name:     "Test App",
		Enabled:  true,
	}
	s.DB.Create(&app)

	// Verify NightModeApp is set
	var dev data.Device
	s.DB.First(&dev, "id = ?", "testdevice")
	if dev.NightModeApp != iname {
		t.Fatalf("Setup failed: NightModeApp should be set to %s, got %s", iname, dev.NightModeApp)
	}

	// Create request
	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/"+iname+"/delete", nil)

	// Set context
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &dev)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleDeleteApp)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}

	// Verify NightModeApp is cleared
	s.DB.First(&dev, "id = ?", "testdevice")
	if dev.NightModeApp != "" {
		t.Errorf("NightModeApp was not cleared, is: %v", dev.NightModeApp)
	}
}

func TestMarkInstalledApps(t *testing.T) {
	s := &Server{
		DataDir: "/app/data",
	}

	systemApps := []apps.AppMetadata{
		{
			ID:       "weather",
			Name:     "Weather",
			FileName: "weather.star",
			Path:     "system-apps/apps/weather",
		},
		{
			ID:       "clock",
			Name:     "Clock",
			FileName: "clock.star",
			Path:     "system-apps/apps/clock",
		},
		{
			ID:       "oldapp",
			Name:     "Old App",
			FileName: "oldapp.star",
			Path:     "system-apps/apps/oldapp",
		},
		{
			ID:       "newapp",
			Name:     "New App",
			FileName: "newapp.star",
			Path:     "system-apps/apps/newapp",
		},
	}

	customApps := []apps.AppMetadata{
		{
			ID:       "mycustom",
			Name:     "My Custom App",
			FileName: "mycustom.star",
			Path:     "users/admin/apps/mycustom/mycustom.star",
		},
	}

	weatherPath := "system-apps/apps/weather"
	oldAppPath := "system-apps/apps/oldapp/oldapp.star"
	customAppPath := "users/admin/apps/mycustom"

	device := &data.Device{
		Apps: []*data.App{
			{
				Name: "Weather",
				Path: &weatherPath, // Directory format
			},
			{
				Name: "Old App",
				Path: &oldAppPath, // Legacy file format
			},
			{
				Name: "My Custom App",
				Path: &customAppPath, // Directory format for custom app
			},
			{
				Name: "New App",
				Path: nil, // Name match fallback
			},
		},
	}

	s.markInstalledApps(device, systemApps, customApps)

	// System Apps
	assert.True(t, systemApps[0].IsInstalled, "Weather should be installed (directory match)")
	assert.False(t, systemApps[1].IsInstalled, "Clock should not be installed")
	assert.True(t, systemApps[2].IsInstalled, "Old App should be installed (full path match)")
	assert.True(t, systemApps[3].IsInstalled, "New App should be installed (name match fallback)")

	// Custom Apps
	assert.True(t, customApps[0].IsInstalled, "My Custom App should be installed (directory match)")
}

func TestMarkInstalledApps_AbsolutePaths(t *testing.T) {
	s := &Server{
		DataDir: "/app/data",
	}

	systemApps := []apps.AppMetadata{
		{
			ID:       "weather",
			Name:     "Weather",
			FileName: "weather.star",
			Path:     "system-apps/apps/weather",
		},
	}

	absPath := "/app/data/system-apps/apps/weather/weather.star"

	device := &data.Device{
		Apps: []*data.App{
			{
				Name: "Weather",
				Path: &absPath, // Absolute path in DB
			},
		},
	}

	s.markInstalledApps(device, systemApps, nil)

	assert.True(t, systemApps[0].IsInstalled, "Weather should be installed (absolute to relative conversion match)")
}

func TestMarkInstalledApps_ExternalAppIsolation(t *testing.T) {
	s := &Server{
		DataDir: "/app/data",
	}

	nativeWeatherPath := "system-apps/apps/weather/weather.star"
	awtrixWeatherPath := "awtrix:Weather"

	systemApps := []apps.AppMetadata{
		{
			ID:       "weather",
			Name:     "Weather",
			FileName: "weather.star",
			Path:     "system-apps/apps/weather",
		},
		{
			ID:       "Weather",
			Name:     "Weather",
			Provider: "awtrix",
			Path:     "awtrix:Weather",
		},
	}

	// Case 1: Only native Tidbyt Weather installed
	device1 := &data.Device{
		Apps: []*data.App{
			{
				Name: "Weather",
				Path: &nativeWeatherPath,
			},
		},
	}

	apps1 := make([]apps.AppMetadata, len(systemApps))
	copy(apps1, systemApps)
	s.markInstalledApps(device1, apps1, nil)
	assert.True(t, apps1[0].IsInstalled, "Native Weather should be installed")
	assert.False(t, apps1[1].IsInstalled, "Awtrix Weather should NOT be installed when only native Weather is installed")

	// Case 2: Only Awtrix Weather installed
	device2 := &data.Device{
		Apps: []*data.App{
			{
				Name: "Weather",
				Path: &awtrixWeatherPath,
			},
		},
	}

	apps2 := make([]apps.AppMetadata, len(systemApps))
	copy(apps2, systemApps)
	s.markInstalledApps(device2, apps2, nil)
	assert.False(t, apps2[0].IsInstalled, "Native Weather should NOT be installed when only Awtrix Weather is installed")
	assert.True(t, apps2[1].IsInstalled, "Awtrix Weather should be installed")
}

func TestExternalAppThumbnail_OnDemandAndCached(t *testing.T) {
	s := newTestServer(t)

	chunks := []providers.RenderChunk{
		{WebPBytes: dummyChunkWebP1, DurationMs: 1000},
	}
	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: chunks,
		apps: []providers.ExternalAppMeta{
			{ID: "clock_test", Name: "Clock Test"},
		},
	}
	s.RegisterExternalProvider(mock)

	// 1. Initial request - renders preview on demand and writes cache
	req, _ := http.NewRequest(http.MethodGet, "/preview/app/screeny:clock_test", nil)
	req.SetPathValue("id", "screeny:clock_test")
	rr := httptest.NewRecorder()

	s.handleAppThumbnail(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "image/webp", rr.Header().Get("Content-Type"))
	assert.Equal(t, dummyChunkWebP1, rr.Body.Bytes())

	// Verify disk cache exists
	cachePath := filepath.Join(s.DataDir, "cache", "previews", "screeny", "clock_test.webp")
	cachedBytes, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	assert.Equal(t, dummyChunkWebP1, cachedBytes)

	// 2. Second request - serves directly from disk cache
	rr2 := httptest.NewRecorder()
	s.handleAppThumbnail(rr2, req)
	assert.Equal(t, http.StatusOK, rr2.Code)
	assert.Equal(t, dummyChunkWebP1, rr2.Body.Bytes())

	// 3. Third request with ?refresh=true - re-renders and updates cache
	mock.chunks = []providers.RenderChunk{
		{WebPBytes: dummyChunkWebP2, DurationMs: 1000},
	}
	reqRefresh, _ := http.NewRequest(http.MethodGet, "/preview/app/screeny:clock_test?refresh=true", nil)
	reqRefresh.SetPathValue("id", "screeny:clock_test")
	rr3 := httptest.NewRecorder()
	s.handleAppThumbnail(rr3, reqRefresh)
	assert.Equal(t, http.StatusOK, rr3.Code)
	assert.Equal(t, dummyChunkWebP2, rr3.Body.Bytes())

	cachedBytesRefreshed, err := os.ReadFile(cachePath)
	require.NoError(t, err)
	assert.Equal(t, dummyChunkWebP2, cachedBytesRefreshed)
}

func TestExternalAppConfigPreview_WithAndWithoutConfig(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	extPath := "screeny:clock_test"
	app := data.App{
		DeviceID: device.ID,
		Iname:    "testapp",
		Name:     "Clock Test",
		Path:     &extPath,
	}
	s.DB.Create(&app)

	chunks := []providers.RenderChunk{
		{WebPBytes: dummyChunkWebP1, DurationMs: 1500},
	}
	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: chunks,
		apps: []providers.ExternalAppMeta{
			{ID: "clock_test", Name: "Clock Test"},
		},
	}
	s.RegisterExternalProvider(mock)

	// 1. Config preview without config query param
	req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/installations/testapp/preview", nil)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handleRenderConfigPreview(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "image/webp", rr.Header().Get("Content-Type"))
	assert.Equal(t, dummyChunkWebP1, rr.Body.Bytes())

	// 2. Config preview with config query param
	req2, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/installations/testapp/preview?config=%7B%22speed%22%3A5%7D", nil)
	req2 = req2.WithContext(ctx)

	rr2 := httptest.NewRecorder()
	s.handleRenderConfigPreview(rr2, req2)

	assert.Equal(t, http.StatusOK, rr2.Code)
	assert.Equal(t, "image/webp", rr2.Header().Get("Content-Type"))
	assert.Equal(t, dummyChunkWebP1, rr2.Body.Bytes())
}

func TestExternalAppConfigPreview_FullAnimationServing(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	extPath := "screeny:clock_full"
	app := data.App{
		DeviceID: device.ID,
		Iname:    "testapp_full",
		Name:     "Clock Full",
		Path:     &extPath,
	}
	s.DB.Create(&app)

	fullAnimationBytes := []byte("full-length-complete-animation")
	chunks := []providers.RenderChunk{
		{
			WebPBytes:     dummyChunkWebP1,
			DurationMs:    1500,
			FullWebPBytes: fullAnimationBytes,
		},
		{
			WebPBytes:  dummyChunkWebP2,
			DurationMs: 1500,
		},
	}
	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: chunks,
		apps: []providers.ExternalAppMeta{
			{ID: "clock_full", Name: "Clock Full"},
		},
	}
	s.RegisterExternalProvider(mock)

	// Config preview on dynamic render should serve FullWebPBytes
	req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/installations/testapp_full/preview?config=%7B%7D", nil)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handleRenderConfigPreview(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, fullAnimationBytes, rr.Body.Bytes(), "Must serve complete unchunked animation for browser preview")

	// Save app chunks and verify primaryPath contains chunk 0 (safe for device) and _full.webp contains full animation
	require.NoError(t, s.saveAppChunks(device.ID, &app, chunks))

	deviceWebpDir, err := s.ensureDeviceImageDir(device.ID)
	require.NoError(t, err)
	primaryPath := filepath.Join(deviceWebpDir, appWebpName(&app))
	savedPrimary, err := os.ReadFile(primaryPath)
	require.NoError(t, err)
	assert.Equal(t, dummyChunkWebP1, savedPrimary, "primary webp must contain chunk 0 safe for device")

	fullPath := filepath.Join(deviceWebpDir, "Clock Full-testapp_full_full.webp")
	savedFull, err := os.ReadFile(fullPath)
	require.NoError(t, err)
	assert.Equal(t, fullAnimationBytes, savedFull, "_full.webp must contain complete animation for browser")

	// Verify getAppChunks still yields the individual hardware chunks
	loadedChunks := s.getAppChunks(device.ID, &app)
	require.Len(t, loadedChunks, 2)
	assert.Equal(t, dummyChunkWebP1, loadedChunks[0].WebPBytes)
	assert.Equal(t, dummyChunkWebP2, loadedChunks[1].WebPBytes)
}

func TestExternalAppConfigGet(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	extPath := "screeny:clock_test"
	app := data.App{
		DeviceID: device.ID,
		Iname:    "testapp",
		Name:     "Clock Test",
		Path:     &extPath,
	}
	s.DB.Create(&app)

	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: []providers.RenderChunk{{WebPBytes: dummyChunkWebP1, DurationMs: 1500}},
		apps: []providers.ExternalAppMeta{
			{ID: "clock_test", Name: "Clock Test"},
		},
	}
	s.RegisterExternalProvider(mock)

	req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/testapp/config", nil)
	req.Host = "tronbyt.example.com"
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handleConfigAppGet(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	assert.Contains(t, body, "schemaConfigContainer")
	assert.Contains(t, body, "let schema =")
	assert.Contains(t, body, "http://tronbyt.example.com/v0/devices/testdevice/installations/testapp")
}

func TestExternalAppPushPreview(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	extPath := "screeny:clock_test"
	app := data.App{
		DeviceID: device.ID,
		Iname:    "testapp",
		Name:     "Clock Test",
		Path:     &extPath,
	}
	s.DB.Create(&app)

	chunks := []providers.RenderChunk{
		{WebPBytes: dummyChunkWebP1, DurationMs: 10000},
	}
	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: chunks,
	}
	s.RegisterExternalProvider(mock)

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/testapp/preview", strings.NewReader(`{"test":1}`))
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	ctx = context.WithValue(ctx, appContextKey, &app)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handlePushPreview(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	// Verify pushed image was saved
	webpDir, err := s.ensureDeviceImageDir(device.ID)
	require.NoError(t, err)
	pushedFile := filepath.Join(webpDir, "pushed", app.Iname+".webp")
	b, err := os.ReadFile(pushedFile)
	require.NoError(t, err)
	assert.Equal(t, dummyChunkWebP1, b)
}

func TestExternalAppGetMetadata(t *testing.T) {
	s := newTestServer(t)

	mock := &mockExternalProvider{
		name: "screeny",
		apps: []providers.ExternalAppMeta{
			{
				ID:      "clocks-minimal",
				Name:    "Minimal Clock",
				Summary: "A clean minimalist clock",
				Desc:    "Detailed clock description",
				Author:  "TestAuthor",
				Tags:    []string{"clock", "minimal"},
			},
		},
	}
	s.RegisterExternalProvider(mock)

	meta := s.getAppMetadata(context.Background(), "", "screeny:clocks-minimal")
	require.NotNil(t, meta)
	assert.Equal(t, "screeny:clocks-minimal", meta.ID)
	assert.Equal(t, "Minimal Clock", meta.Name)
	assert.Equal(t, "A clean minimalist clock", meta.Summary)
	assert.Equal(t, "Detailed clock description", meta.Desc)
	assert.Equal(t, "TestAuthor", meta.Author)
	assert.Equal(t, "Clocks", meta.Category)
	assert.Equal(t, "screeny", meta.Provider)
	assert.Equal(t, 10, meta.RecommendedInterval)
}

func TestExternalAppUIntervalFallbackAndNonBlockingAdd(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: []providers.RenderChunk{{WebPBytes: dummyChunkWebP1, DurationMs: 1000}},
		apps: []providers.ExternalAppMeta{
			{ID: "flock", Name: "Flock"},
		},
	}
	s.RegisterExternalProvider(mock)

	// Test 1: handleAddAppPost with negative uinterval="-1" - should default to 10 and redirect immediately
	form := url.Values{}
	form.Add("name", "Flock")
	form.Add("path", "screeny:flock")
	form.Add("uinterval", "-1") // Negative should be corrected to 10

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/addapp", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handleAddAppPost(rr, req)

	assert.Equal(t, http.StatusSeeOther, rr.Code)
	redirectLocation := rr.Header().Get("Location")
	assert.Contains(t, redirectLocation, "/config?delete_on_cancel=true")

	var savedApp data.App
	err := s.DB.Where("device_id = ? AND name = ?", device.ID, "Flock").First(&savedApp).Error
	require.NoError(t, err)
	assert.Equal(t, 10, savedApp.UInterval) // verified negative uinterval corrected to default 10

	// Test 1b: uinterval=0 (e.g. for clocks) must be preserved
	form0 := url.Values{}
	form0.Add("name", "Clock")
	form0.Add("path", "screeny:clock")
	form0.Add("uinterval", "0") // 0 is valid for clocks (render on every rotation)

	req0, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/addapp", strings.NewReader(form0.Encode()))
	req0.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req0 = req0.WithContext(ctx)
	rr0 := httptest.NewRecorder()
	s.handleAddAppPost(rr0, req0)
	assert.Equal(t, http.StatusSeeOther, rr0.Code)

	var savedClock data.App
	err = s.DB.Where("device_id = ? AND name = ?", device.ID, "Clock").First(&savedClock).Error
	require.NoError(t, err)
	assert.Equal(t, 0, savedClock.UInterval) // verified uinterval=0 preserved for clocks

	// Test 2: In-flight deduplication in possiblyRender
	appKey := fmt.Sprintf("%s:%s", device.ID, savedApp.Iname)
	doneCh := make(chan struct{})
	s.inFlightRendersMu.Lock()
	s.inFlightRenders[appKey] = doneCh
	s.inFlightRendersMu.Unlock()

	var saveWg sync.WaitGroup
	// Simulate in-flight render completing and saving chunks
	saveWg.Go(func() {
		_ = s.saveAppChunks(device.ID, &savedApp, []providers.RenderChunk{
			{WebPBytes: []byte("fake_webp"), DurationMs: 15000},
		})
		s.inFlightRendersMu.Lock()
		delete(s.inFlightRenders, appKey)
		close(doneCh)
		s.inFlightRendersMu.Unlock()
	})

	// While in flight, possiblyRender should wait for completion and return true without triggering a second render
	rendered := s.possiblyRender(context.Background(), &savedApp, &device, &user)
	assert.True(t, rendered)

	saveWg.Wait()

	// Wait for any background renders to complete before test cleanup
	s.backgroundRenders.Wait()
}

func TestExternalAppSchema_ConditionedOnDeviceType(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)

	device64x32 := data.Device{ID: "dev64", Username: "testuser", Type: data.DeviceTidbytGen1, APIKey: "key64"}
	s.DB.Create(&device64x32)

	device128x64 := data.Device{ID: "dev128", Username: "testuser", Type: data.DeviceRaspberryPiWide, APIKey: "key128"}
	s.DB.Create(&device128x64)

	extPath := "screeny:clock"
	app64 := data.App{
		DeviceID: device64x32.ID,
		Iname:    "clock64",
		Name:     "Clock",
		Path:     &extPath,
	}
	s.DB.Create(&app64)

	app128 := data.App{
		DeviceID: device128x64.ID,
		Iname:    "clock128",
		Name:     "Clock",
		Path:     &extPath,
	}
	s.DB.Create(&app128)

	mock := &mockExternalProvider{
		name: "screeny",
		apps: []providers.ExternalAppMeta{{ID: "clock", Name: "Clock"}},
	}
	s.RegisterExternalProvider(mock)

	// 1. 64x32 Device: schema must NOT contain scale_filter
	req64, _ := http.NewRequest(http.MethodGet, "/devices/dev64/clock64/schema", nil)
	ctx64 := context.WithValue(req64.Context(), userContextKey, &user)
	ctx64 = context.WithValue(ctx64, deviceContextKey, &device64x32)
	ctx64 = context.WithValue(ctx64, appContextKey, &app64)
	req64 = req64.WithContext(ctx64)

	rr64 := httptest.NewRecorder()
	s.handleAppSchemaGet(rr64, req64)
	assert.Equal(t, http.StatusOK, rr64.Code)
	assert.Contains(t, rr64.Body.String(), "param1")
	assert.NotContains(t, rr64.Body.String(), "scale_filter")

	// 2. 128x64 Device (Supports2x): schema MUST contain scale_filter
	req128, _ := http.NewRequest(http.MethodGet, "/devices/dev128/clock128/schema", nil)
	ctx128 := context.WithValue(req128.Context(), userContextKey, &user)
	ctx128 = context.WithValue(ctx128, deviceContextKey, &device128x64)
	ctx128 = context.WithValue(ctx128, appContextKey, &app128)
	req128 = req128.WithContext(ctx128)

	rr128 := httptest.NewRecorder()
	s.handleAppSchemaGet(rr128, req128)
	assert.Equal(t, http.StatusOK, rr128.Code)
	assert.Contains(t, rr128.Body.String(), "param1")
	assert.Contains(t, rr128.Body.String(), "scale_filter")
}

func TestHandleCurrentApp_ETagAnd304(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	extPath := "screeny:testapp"
	app := data.App{
		DeviceID: device.ID,
		Iname:    "testapp",
		Name:     "Test App",
		Path:     &extPath,
	}
	s.DB.Create(&app)

	// Save a dummy chunk
	chunks := []providers.RenderChunk{{WebPBytes: dummyChunkWebP1, DurationMs: 15000}}
	require.NoError(t, s.saveAppChunks(device.ID, &app, chunks))

	// Initial GET without ETag
	req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/current", nil)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	s.handleCurrentApp(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "image/webp", rr.Header().Get("Content-Type"))
	etag := rr.Header().Get("ETag")
	assert.NotEmpty(t, etag)

	// Subsequent GET with matching If-None-Match should return 304 Not Modified
	req2, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/current", nil)
	req2.Header.Set("If-None-Match", etag)
	req2 = req2.WithContext(ctx)

	rr2 := httptest.NewRecorder()
	s.handleCurrentApp(rr2, req2)

	assert.Equal(t, http.StatusNotModified, rr2.Code)
	assert.Empty(t, rr2.Body.Bytes())
}

func TestExternalAppThumbnail_CacheInvalidationOnV7(t *testing.T) {
	s := newTestServer(t)

	// Pre-create cache dir with older markers and stale thumbnail
	cacheDir := filepath.Join(s.DataDir, "cache", "previews", "screeny")
	require.NoError(t, os.MkdirAll(cacheDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".unblended_v3"), []byte("v3"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".previews_v4"), []byte("v4"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".previews_v5"), []byte("v5"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, ".previews_v6"), []byte("v6"), 0644))
	staleThumbnail := []byte("stale-corrupted-thumbnail")
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "ghosts.webp"), staleThumbnail, 0644))

	// Pre-populate an app in DB with screeny path and non-zero LastRender
	extPath := "screeny:ghosts"
	now := time.Now()
	app := data.App{
		DeviceID:   "testdevice",
		Iname:      "ghostsiname",
		Name:       "Ghosts",
		Path:       &extPath,
		LastRender: now,
	}
	s.DB.Create(&app)

	// Register provider with fresh chunk
	freshChunk := []byte("fresh-unblended-chunk")
	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: []providers.RenderChunk{{WebPBytes: freshChunk, DurationMs: 1000}},
		apps:   []providers.ExternalAppMeta{{ID: "ghosts", Name: "Ghosts"}},
	}
	s.RegisterExternalProvider(mock)

	// Request thumbnail
	req, _ := http.NewRequest(http.MethodGet, "/preview/app/screeny:ghosts", nil)
	req.SetPathValue("id", "screeny:ghosts")
	rr := httptest.NewRecorder()
	s.handleAppThumbnail(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, freshChunk, rr.Body.Bytes())

	// Verify older markers are removed and .previews_v9 exists
	_, errV3 := os.Stat(filepath.Join(cacheDir, ".unblended_v3"))
	assert.True(t, os.IsNotExist(errV3))
	_, errV4 := os.Stat(filepath.Join(cacheDir, ".previews_v4"))
	assert.True(t, os.IsNotExist(errV4))
	_, errV5 := os.Stat(filepath.Join(cacheDir, ".previews_v5"))
	assert.True(t, os.IsNotExist(errV5))
	_, errV6 := os.Stat(filepath.Join(cacheDir, ".previews_v6"))
	assert.True(t, os.IsNotExist(errV6))
	_, errV7 := os.Stat(filepath.Join(cacheDir, ".previews_v7"))
	assert.True(t, os.IsNotExist(errV7))
	_, errV8 := os.Stat(filepath.Join(cacheDir, ".previews_v8"))
	assert.True(t, os.IsNotExist(errV8))
	_, errV9 := os.Stat(filepath.Join(cacheDir, ".previews_v9"))
	assert.NoError(t, errV9)

	// Verify app's LastRender was reset to zero time
	var updatedApp data.App
	require.NoError(t, s.DB.Where("id = ?", app.ID).First(&updatedApp).Error)
	assert.True(t, updatedApp.LastRender.IsZero())
}

func TestExternalAppThumbnail_SingleFlightDeduplication(t *testing.T) {
	s := newTestServer(t)

	mock := &mockExternalProvider{
		name:   "screeny",
		chunks: []providers.RenderChunk{{WebPBytes: dummyChunkWebP1, DurationMs: 1000}},
		apps:   []providers.ExternalAppMeta{{ID: "parallel_app", Name: "Parallel App"}},
	}
	s.RegisterExternalProvider(mock)

	var wg sync.WaitGroup
	errCh := make(chan error, 5)

	for range 5 {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodGet, "/preview/app/screeny:parallel_app", nil)
			req.SetPathValue("id", "screeny:parallel_app")
			rr := httptest.NewRecorder()
			s.handleAppThumbnail(rr, req)
			if rr.Code != http.StatusOK {
				errCh <- fmt.Errorf("unexpected status code: %d", rr.Code)
			}
			if !bytes.Equal(rr.Body.Bytes(), dummyChunkWebP1) {
				errCh <- fmt.Errorf("unexpected body content")
			}
		})
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		assert.NoError(t, err)
	}
}

// An app that isn't in the server's app store yet gets a message, never an
// automatic refresh. Only admins are offered the Refresh button.
func TestHandleCommunityAppInstallGetMissingApp(t *testing.T) {
	s := newTestServer(t)
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}

	render := func(user *data.User) string {
		req := httptest.NewRequest(http.MethodGet, "/apps/brandnew/install", nil)
		req.SetPathValue("app", "brandnew")
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, user))
		rr := httptest.NewRecorder()
		s.handleCommunityAppInstallGet(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		return rr.Body.String()
	}

	adminUser := &data.User{Username: "admin", IsAdmin: true}
	memberUser := &data.User{Username: "member"}

	// Automatic updates on (official app store): admins can refresh now,
	// others are told the app should arrive within 12 hours.
	s.systemAppsAutoRefresh.Store(true)
	s.Config.SystemAppsRepo = "https://github.com/tronbyt/apps.git"
	admin := render(adminUser)
	assert.Contains(t, admin, "This app isn&#39;t on your server yet")
	assert.Contains(t, admin, "<code>brandnew</code>")
	assert.Contains(t, admin, `action="/refresh_system_repo"`)
	assert.Contains(t, admin, "Your server checks for new apps every 12 hours, or you can refresh the app store now.")
	assert.NotContains(t, admin, "turn on automatic updates in")
	assert.NotContains(t, admin, `name="device_id"`)

	member := render(memberUser)
	assert.Contains(t, member, "This app isn&#39;t on your server yet")
	assert.NotContains(t, member, `action="/refresh_system_repo"`)
	assert.Contains(t, member, "it should be here within 12 hours")
	assert.NotContains(t, member, "turn on automatic updates")

	// Automatic updates off: new apps arrive only when an admin refreshes.
	s.systemAppsAutoRefresh.Store(false)
	admin = render(adminUser)
	assert.Contains(t, admin, `action="/refresh_system_repo"`)
	assert.Contains(t, admin, "Automatic app store updates are off on this server")
	assert.Contains(t, admin, "turn on automatic updates in")
	assert.Contains(t, admin, `href="/settings/content"`)

	member = render(memberUser)
	assert.NotContains(t, member, `action="/refresh_system_repo"`)
	assert.NotContains(t, member, "within 12 hours")
	assert.Contains(t, member, "Ask your server&#39;s admin to refresh the app store")
	assert.Contains(t, member, "or to turn on automatic updates")

	// Automatic updates on, but not the official app store: no promise that
	// the app will arrive.
	s.systemAppsAutoRefresh.Store(true)
	s.Config.SystemAppsRepo = "https://github.com/example/my-apps.git"
	member = render(memberUser)
	assert.NotContains(t, member, "within 12 hours")
	assert.Contains(t, member, "Your server checks for new apps every 12 hours. Come back to this page later")

	// Viewing the page left the app store as it was.
	assert.Len(t, s.ListSystemApps(), 1)
}

func TestHandleCommunityAppInstallGetRejectsBadSlug(t *testing.T) {
	s := newTestServer(t)
	for _, slug := range []string{"", ".", "..", "a/b"} {
		req := httptest.NewRequest(http.MethodGet, "/apps/x/install", nil)
		req.SetPathValue("app", slug)
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, &data.User{Username: "u"}))
		rr := httptest.NewRecorder()
		s.handleCommunityAppInstallGet(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code, slug)
	}
}

// A link whose "updated" time is newer than the server's app store gets a
// note, but the devices can still be chosen.
func TestHandleCommunityAppInstallGetNewerVersionNote(t *testing.T) {
	s := newTestServer(t)
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}
	storeTime := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	s.systemAppsCommitTime = storeTime
	user := data.User{Username: "admin", IsAdmin: true, Devices: []data.Device{{ID: "kitchen", Name: "Kitchen", Username: "admin"}}}

	render := func(updated string) string {
		req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install?updated="+updated, nil)
		req.SetPathValue("app", "solarbeams")
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
		rr := httptest.NewRecorder()
		s.handleCommunityAppInstallGet(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		return rr.Body.String()
	}

	newer := render(strconv.FormatInt(storeTime.Add(time.Hour).Unix(), 10))
	assert.Contains(t, newer, "A newer version of this app was published")
	assert.Contains(t, newer, `name="device_id"`)
	assert.Contains(t, newer, `action="/refresh_system_repo"`)

	// Other users can't refresh: they're told when the app will update.
	user.IsAdmin = false
	s.systemAppsAutoRefresh.Store(true)
	newer = render(strconv.FormatInt(storeTime.Add(time.Hour).Unix(), 10))
	assert.NotContains(t, newer, `action="/refresh_system_repo"`)
	assert.Contains(t, newer, "your server checks for updates every 12 hours")
	s.systemAppsAutoRefresh.Store(false)
	newer = render(strconv.FormatInt(storeTime.Add(time.Hour).Unix(), 10))
	assert.Contains(t, newer, "when your server&#39;s admin next refreshes the app store")
	user.IsAdmin = true

	for _, updated := range []string{strconv.FormatInt(storeTime.Add(-time.Hour).Unix(), 10), "", "soon", "-5"} {
		assert.NotContains(t, render(updated), "A newer version of this app was published", updated)
	}
}

func TestHandleCommunityAppInstallGetNotesUnofficialStore(t *testing.T) {
	s := newTestServer(t)
	s.systemAppsCache = []apps.AppMetadata{{
		ID: "solar-beams", Name: "Solar Beams",
		Path: "system-apps/apps/solarbeams",
	}}
	user := data.User{Username: "u"}
	render := func() string {
		req := httptest.NewRequest(http.MethodGet, "/apps/solarbeams/install", nil)
		req.SetPathValue("app", "solarbeams")
		req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
		rr := httptest.NewRecorder()
		s.handleCommunityAppInstallGet(rr, req)
		return rr.Body.String()
	}

	s.Config.SystemAppsRepo = "https://github.com/someone/my-apps.git"
	assert.Contains(t, render(), "uses its own app store")
	s.Config.SystemAppsRepo = "https://github.com/tronbyt/apps.git"
	assert.NotContains(t, render(), "uses its own app store")
}

func TestHandleDeleteUpload(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)

	userDir := filepath.Join(s.DataDir, "users", "testuser")
	appDir := filepath.Join(userDir, "apps", "myapp")
	require.NoError(t, os.MkdirAll(appDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "myapp.star"), []byte("load()"), 0644))
	// A sibling of the apps dir must survive any delete request.
	sentinel := filepath.Join(userDir, "keepme.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("keep"), 0644))

	deleteUpload := func(t *testing.T, filename string) *httptest.ResponseRecorder {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "/devices/testdevice/uploads/"+filename+"/delete", nil)
		req.SetPathValue("filename", filename)
		ctx := context.WithValue(req.Context(), userContextKey, &user)
		ctx = context.WithValue(ctx, deviceContextKey, &device)
		req = req.WithContext(ctx)

		rr := httptest.NewRecorder()
		s.handleDeleteUpload(rr, req)
		return rr
	}

	t.Run("dotdot filename must not remove the user directory", func(t *testing.T) {
		rr := deleteUpload(t, "..")
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.FileExists(t, sentinel, "the user directory must not be removed")
	})

	t.Run("dot filename is rejected", func(t *testing.T) {
		rr := deleteUpload(t, ".")
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.FileExists(t, sentinel)
	})

	t.Run("a real upload directory is removed", func(t *testing.T) {
		rr := deleteUpload(t, "myapp.star")
		assert.Equal(t, http.StatusSeeOther, rr.Code)
		assert.NoDirExists(t, appDir)
		assert.FileExists(t, sentinel)
	})
}
