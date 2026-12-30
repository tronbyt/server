package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedFirmwareRelease(t *testing.T, dataDir, version, binName string, release *FirmwareReleaseInfo, repoSlug string) {
	t.Helper()
	relDir := filepath.Join(dataDir, "firmware", "releases", version)
	require.NoError(t, os.MkdirAll(relDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(relDir, binName), []byte("firmware-binary-"+version), 0644))
	if release != nil {
		b, err := json.Marshal(release)
		require.NoError(t, err)
		name := "release.json"
		if repoSlug != "" {
			name = "release-" + repoSlug + ".json"
		}
		require.NoError(t, os.WriteFile(filepath.Join(relDir, name), b, 0644))
	}
}

func TestAPIDeviceFirmwareStatus(t *testing.T) {
	s := newTestServerAPI(t)

	// Fail immediately if any outbound GitHub HTTP call is made during device polling.
	ghCalls := 0
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghCalls++
		http.Error(w, "unexpected outbound GitHub request", http.StatusInternalServerError)
	}))
	t.Cleanup(ghServer.Close)
	s.githubAPIBase = ghServer.URL

	// Seed releases: v1.7.4, v1.7.5, and a draft "alpha" directory (must be ignored).
	seedFirmwareRelease(t, s.DataDir, "v1.7.4", "tidbyt-gen1.bin", nil, "")
	seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
		TagName: "v1.7.5",
		Name:    "v1.7.5",
		Body:    "Bug fixes",
		HTMLURL: "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5",
	}, "firmware-esp32")
	seedFirmwareRelease(t, s.DataDir, "alpha", "tidbyt-gen1.bin", nil, "")

	// Configure testdevice with v1.7.4 and a pending OTA URL that must NOT leak.
	require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
		"info":               data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
		"img_url":            "http://192.168.1.10:8000/testdevice/next",
		"pending_update_url": "http://192.168.1.10:8000/static/firmware/secret_internal_file.bin",
	}).Error)

	// Add a Pixoticker (supports firmware, does NOT support OTA) and a DeviceOther (no firmware).
	require.NoError(t, s.DB.Create(&data.Device{
		ID:       "pixodevice",
		Username: "testuser",
		Name:     "Pixoticker",
		Type:     data.DevicePixoticker,
		APIKey:   "pixo_api_key",
		Info:     data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
	}).Error)
	seedFirmwareRelease(t, s.DataDir, "v1.7.5", "pixoticker.bin", nil, "")

	require.NoError(t, s.DB.Create(&data.Device{
		ID:       "otherdevice",
		Username: "testuser",
		Name:     "Other",
		Type:     data.DeviceOther,
		APIKey:   "other_api_key",
	}).Error)

	t.Run("GET /v0/devices returns firmware status without leaking PendingUpdateURL or calling GitHub", func(t *testing.T) {
		req := newAPIRequest(http.MethodGet, "/v0/devices", "test_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, ghCalls, "GET /v0/devices must never call GitHub")
		assert.NotContains(t, rr.Body.String(), "secret_internal_file.bin", "raw PendingUpdateURL must not leak")

		var resp struct {
			Devices []DevicePayload `json:"devices"`
		}
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))

		byID := make(map[string]DevicePayload, len(resp.Devices))
		for _, d := range resp.Devices {
			byID[d.ID] = d
		}

		td := byID["testdevice"]
		require.NotNil(t, td.Firmware)
		assert.True(t, td.Firmware.OTASupported)
		assert.Equal(t, "v1.7.4", td.Firmware.InstalledVersion)
		assert.Equal(t, "v1.7.5", td.Firmware.LatestVersion)
		assert.True(t, td.Firmware.UpdateAvailable)
		assert.True(t, td.Firmware.PendingUpdate)
		assert.Equal(t, "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5", td.Firmware.ReleaseURL)

		pixo := byID["pixodevice"]
		require.NotNil(t, pixo.Firmware)
		assert.False(t, pixo.Firmware.OTASupported)
		assert.Equal(t, "v1.7.4", pixo.Firmware.InstalledVersion)
		assert.Equal(t, "v1.7.5", pixo.Firmware.LatestVersion)
		assert.True(t, pixo.Firmware.UpdateAvailable)
		assert.False(t, pixo.Firmware.PendingUpdate)

		other := byID["otherdevice"]
		assert.Nil(t, other.Firmware)
	})

	t.Run("unsafe non-HTTPS releaseUrl in cache is suppressed", func(t *testing.T) {
		seedFirmwareRelease(t, s.DataDir, "v1.7.6", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
			TagName: "v1.7.6",
			Name:    "v1.7.6",
			Body:    "XSS test",
			HTMLURL: "javascript:alert(1)",
		}, "firmware-esp32")

		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice", "device_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		var payload DevicePayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &payload))
		require.NotNil(t, payload.Firmware)
		assert.Equal(t, "v1.7.6", payload.Firmware.LatestVersion)
		assert.NotContains(t, payload.Firmware.ReleaseURL, "javascript:")
		if payload.Firmware.ReleaseURL != "" {
			assert.True(t, strings.HasPrefix(payload.Firmware.ReleaseURL, "https://"))
		}
	})
}

func TestAPIFirmwareReleaseNotes(t *testing.T) {
	s := newTestServerAPI(t)

	ghCalls := 0
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghCalls++
		http.Error(w, "unexpected outbound GitHub request", http.StatusInternalServerError)
	}))
	t.Cleanup(ghServer.Close)
	s.githubAPIBase = ghServer.URL

	longBody := strings.Repeat("a", 20000)
	seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
		TagName: "v1.7.5",
		Name:    "Release 1.7.5",
		Body:    longBody,
		HTMLURL: "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5",
	}, "firmware-esp32")
	// Binary cached without release.json -> must return 404 without hitting GitHub.
	seedFirmwareRelease(t, s.DataDir, "v1.7.4", "tidbyt-gen1.bin", nil, "")

	t.Run("returns cached release notes capped to 16 KiB", func(t *testing.T) {
		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes?version=v1.7.5", "test_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 0, ghCalls)

		var resp FirmwareReleaseNotesPayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, "v1.7.5", resp.Version)
		assert.Equal(t, "Release 1.7.5", resp.Name)
		assert.LessOrEqual(t, len(resp.Body), 16384)
		assert.Equal(t, "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5", resp.URL)
	})

	t.Run("defaults to latest cached version when version param omitted", func(t *testing.T) {
		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes", "device_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusOK, rr.Code)
		var resp FirmwareReleaseNotesPayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, "v1.7.5", resp.Version)
	})

	t.Run("returns 404 without outbound GitHub request when release metadata is not cached", func(t *testing.T) {
		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes?version=v1.7.4", "test_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusNotFound, rr.Code)
		assert.Equal(t, 0, ghCalls)
	})

	t.Run("rejects invalid and traversal version tags", func(t *testing.T) {
		for _, bad := range []string{"alpha", "../v1.7.5", "v1.7.5+meta", "1.7.5", "v1.7.5/foo"} {
			req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes?version="+bad, "test_api_key", nil)
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusBadRequest, rr.Code, "version=%q", bad)
		}
	})
}

func TestAPITriggerOTA(t *testing.T) {
	setup := func(t *testing.T) *Server {
		t.Helper()
		s := newTestServerAPI(t)
		seedFirmwareRelease(t, s.DataDir, "v1.7.3", "tidbyt-gen1.bin", nil, "")
		seedFirmwareRelease(t, s.DataDir, "v1.7.4", "tidbyt-gen1.bin", nil, "")
		seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", nil, "")
		seedFirmwareRelease(t, s.DataDir, "alpha", "tidbyt-gen1.bin", nil, "")

		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":    data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
			"img_url": "http://192.168.1.10:8000/testdevice/next",
		}).Error)
		return s
	}

	t.Run("empty body defaults to latest stable version and notifies broadcaster", func(t *testing.T) {
		s := setup(t)
		ch := s.Broadcaster.Subscribe("testdevice")
		defer s.Broadcaster.Unsubscribe("testdevice", ch)

		req := httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota", nil)
		req.Header.Set("Authorization", "Bearer test_api_key")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

		var resp map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
		assert.Equal(t, "queued", resp["status"])
		assert.Equal(t, "testdevice", resp["device"])
		assert.Equal(t, "v1.7.5", resp["version"])

		var updated data.Device
		require.NoError(t, s.DB.First(&updated, "id = ?", "testdevice").Error)
		assert.Equal(t, "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin", updated.PendingUpdateURL)

		select {
		case msg := <-ch:
			cmd, ok := msg.(DeviceCommandMessage)
			require.True(t, ok)
			otaURL, ok := otaURLFromCommandPayload(cmd.Payload)
			require.True(t, ok)
			assert.Equal(t, updated.PendingUpdateURL, otaURL)
		case <-time.After(time.Second):
			t.Fatal("expected broadcaster notification for OTA update")
		}
	})

	t.Run("downgrade and reinstall rejected by default, allowed with force=true", func(t *testing.T) {
		s := setup(t)

		// Downgrade without force -> 409 Conflict
		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.3"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusConflict, rr.Code)

		// Same version without force -> 409 Conflict
		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.4"}`))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusConflict, rr.Code)

		// Failed 409 attempts must not have triggered cooldown; force=true now succeeds.
		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.3","force":true}`))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())

		var updated data.Device
		require.NoError(t, s.DB.First(&updated, "id = ?", "testdevice").Error)
		assert.Equal(t, "http://192.168.1.10:8000/static/firmware/releases/v1.7.3/tidbyt-gen1.bin", updated.PendingUpdateURL)
	})
}

func TestAPITriggerOTASecurity(t *testing.T) {
	setup := func(t *testing.T) *Server {
		t.Helper()
		s := newTestServerAPI(t)
		seedFirmwareRelease(t, s.DataDir, "v1.7.4", "tidbyt-gen1.bin", nil, "")
		seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", nil, "")
		seedFirmwareRelease(t, s.DataDir, "alpha", "tidbyt-gen1.bin", nil, "")

		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":    data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
			"img_url": "http://192.168.1.10:8000/testdevice/next",
		}).Error)
		return s
	}

	t.Run("rejects device API key with 403", func(t *testing.T) {
		s := setup(t)
		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "device_api_key", []byte(`{"version":"v1.7.5"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusForbidden, rr.Code)
	})

	t.Run("rejects query parameter key with 401", func(t *testing.T) {
		s := setup(t)

		// Query param alone
		req := httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota?key=test_api_key", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnauthorized, rr.Code)

		// Query param combined with Bearer header must still be rejected
		req = httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota?key=test_api_key", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test_api_key")
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})

	t.Run("rejects non-Bearer Authorization header with 401", func(t *testing.T) {
		s := setup(t)
		req := httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota", bytes.NewBufferString(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "test_api_key")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})

	t.Run("blocks cross-site browser CSRF requests", func(t *testing.T) {
		s := setup(t)
		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{}`))
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Origin", "https://evil.example")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusForbidden, rr.Code)
	})

	t.Run("rejects multipart upload and form bodies with 415", func(t *testing.T) {
		s := setup(t)
		req := httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota", bytes.NewBufferString("version=v1.7.5"))
		req.Header.Set("Authorization", "Bearer test_api_key")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnsupportedMediaType, rr.Code)
	})

	t.Run("rejects unknown JSON fields and oversized bodies", func(t *testing.T) {
		s := setup(t)
		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5","firmware_file":"evil"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)

		bigBody := `{"version":"` + strings.Repeat("a", 5000) + `"}`
		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(bigBody))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
	})

	t.Run("ignores spoofed Host and X-Forwarded-Host headers and makes no DNS or HTTP probes", func(t *testing.T) {
		s := setup(t)
		s.otaHostLookup = func(ctx context.Context, host string) ([]net.IP, error) {
			t.Errorf("unexpected DNS lookup for %q", host)
			return nil, nil
		}
		s.otaCheckClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			t.Errorf("unexpected outbound HTTP request to %s", r.URL.String())
			return nil, nil
		})}

		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		req.Host = "evil.example"
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-Proto", "https")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		var updated data.Device
		require.NoError(t, s.DB.First(&updated, "id = ?", "testdevice").Error)
		assert.Equal(t, "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin", updated.PendingUpdateURL)
		assert.NotContains(t, updated.PendingUpdateURL, "evil.example")
	})

	t.Run("fails closed with 422 when device has no trusted base URL", func(t *testing.T) {
		s := setup(t)
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("img_url", "").Error)

		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		req.Host = "evil.example"
		req.Header.Set("X-Forwarded-Host", "evil.example")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
		var updated data.Device
		require.NoError(t, s.DB.First(&updated, "id = ?", "testdevice").Error)
		assert.Empty(t, updated.PendingUpdateURL)
	})

	t.Run("rejects non-OTA-capable devices with 422", func(t *testing.T) {
		s := setup(t)
		// Pixoticker has a binary on disk but SupportsOTA() == false.
		seedFirmwareRelease(t, s.DataDir, "v1.7.5", "pixoticker.bin", nil, "")
		require.NoError(t, s.DB.Create(&data.Device{
			ID:       "pixodevice",
			Username: "testuser",
			Name:     "Pixoticker",
			Type:     data.DevicePixoticker,
			APIKey:   "pixo_api_key",
			ImgURL:   "http://192.168.1.10:8000/pixodevice/next",
			Info:     data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
		}).Error)

		req := newAPIRequest(http.MethodPost, "/v0/devices/pixodevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)

		// ESP32 device on firmware older than v1.4.6.
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("info", data.DeviceInfo{
			FirmwareVersion: "1.4.5",
			FirmwareType:    "ESP32",
		}).Error)
		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusUnprocessableEntity, rr.Code)
	})

	t.Run("rejects draft alpha and invalid versions with 400", func(t *testing.T) {
		s := setup(t)
		for _, bad := range []string{"alpha", "../v1.7.5", "v1.7.5+build", "1.7.5"} {
			body, _ := json.Marshal(map[string]any{"version": bad, "force": true})
			req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", body)
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusBadRequest, rr.Code, "version=%q", bad)
		}
	})

	t.Run("rejects when an OTA update is already pending with 409", func(t *testing.T) {
		s := setup(t)
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").
			Update("pending_update_url", "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin").Error)

		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusConflict, rr.Code)
	})

	t.Run("enforces per-device cooldown with 429 and Retry-After", func(t *testing.T) {
		s := setup(t)
		s.otaAPICooldown = time.Minute

		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code)

		// Simulate device having consumed the pending URL.
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("pending_update_url", "").Error)

		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.7.5","force":true}`))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusTooManyRequests, rr.Code)
		assert.NotEmpty(t, rr.Header().Get("Retry-After"))
	})

	t.Run("rejects another user's device with 404", func(t *testing.T) {
		s := setup(t)
		req := newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "admin_test_api_key", []byte(`{"version":"v1.7.5"}`))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusNotFound, rr.Code)
	})
}

func TestAPIFirmwareDefaultExcludesPrereleaseAndBuildMetadata(t *testing.T) {
	t.Run("prerelease does not become API default but can be explicitly requested", func(t *testing.T) {
		s := newTestServerAPI(t)
		seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
			TagName: "v1.7.5",
			Name:    "Stable 1.7.5",
			Body:    "Stable notes",
			HTMLURL: "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5",
		}, "firmware-esp32")
		seedFirmwareRelease(t, s.DataDir, "v1.8.0-beta.1", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
			TagName: "v1.8.0-beta.1",
			Name:    "Beta 1.8.0",
			Body:    "Beta notes",
			HTMLURL: "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.8.0-beta.1",
		}, "firmware-esp32")

		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":    data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
			"img_url": "http://192.168.1.10:8000/testdevice/next",
		}).Error)

		// GET /v0/devices/{id} should advertise latest stable v1.7.5 AND newer beta v1.8.0-beta.1.
		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice", "test_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var dev DevicePayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &dev))
		require.NotNil(t, dev.Firmware)
		assert.Equal(t, "v1.7.5", dev.Firmware.LatestVersion)
		assert.True(t, dev.Firmware.UpdateAvailable)
		assert.Equal(t, "v1.8.0-beta.1", dev.Firmware.LatestBetaVersion)
		assert.True(t, dev.Firmware.BetaUpdateAvailable)
		assert.Equal(t, "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.8.0-beta.1", dev.Firmware.BetaReleaseURL)

		// Default release notes should return v1.7.5, not the beta.
		req = newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes", "test_api_key", nil)
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var notes FirmwareReleaseNotesPayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &notes))
		assert.Equal(t, "v1.7.5", notes.Version)

		// Default OTA (empty body) should queue v1.7.5, not the beta.
		req = httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota", nil)
		req.Header.Set("Authorization", "Bearer test_api_key")
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		var otaResp map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &otaResp))
		assert.Equal(t, "v1.7.5", otaResp["version"])

		// Clear pending + cooldown and mark installed as 1.7.5: stable updateAvailable is false, betaUpdateAvailable is true.
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":               data.DeviceInfo{FirmwareVersion: "1.7.5", FirmwareType: "ESP32"},
			"pending_update_url": "",
		}).Error)
		s.otaAPICooldownMu.Lock()
		delete(s.otaAPILastTriggered, "testdevice")
		s.otaAPICooldownMu.Unlock()

		req = newAPIRequest(http.MethodGet, "/v0/devices/testdevice", "test_api_key", nil)
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &dev))
		require.NotNil(t, dev.Firmware)
		assert.Equal(t, "v1.7.5", dev.Firmware.LatestVersion)
		assert.False(t, dev.Firmware.UpdateAvailable)
		assert.Equal(t, "v1.8.0-beta.1", dev.Firmware.LatestBetaVersion)
		assert.True(t, dev.Firmware.BetaUpdateAvailable)

		// Explicit prerelease request should still succeed.
		req = newAPIRequest(http.MethodPost, "/v0/devices/testdevice/ota", "test_api_key", []byte(`{"version":"v1.8.0-beta.1"}`))
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &otaResp))
		assert.Equal(t, "v1.8.0-beta.1", otaResp["version"])

		// Once stable v1.8.0 is cached, older v1.8.0-beta.1 is superseded and no longer advertised as beta.
		seedFirmwareRelease(t, s.DataDir, "v1.8.0", "tidbyt-gen1.bin", nil, "")
		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":               data.DeviceInfo{FirmwareVersion: "1.8.0-beta.1", FirmwareType: "ESP32"},
			"pending_update_url": "",
		}).Error)

		req = newAPIRequest(http.MethodGet, "/v0/devices/testdevice", "test_api_key", nil)
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var devAfterStable DevicePayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &devAfterStable))
		require.NotNil(t, devAfterStable.Firmware)
		assert.Equal(t, "v1.8.0", devAfterStable.Firmware.LatestVersion)
		assert.True(t, devAfterStable.Firmware.UpdateAvailable)
		assert.Empty(t, devAfterStable.Firmware.LatestBetaVersion)
		assert.False(t, devAfterStable.Firmware.BetaUpdateAvailable)
		assert.Empty(t, devAfterStable.Firmware.BetaReleaseURL)
	})

	t.Run("build metadata tag does not displace eligible stable version for API defaults", func(t *testing.T) {
		s := newTestServerAPI(t)
		seedFirmwareRelease(t, s.DataDir, "v1.7.5", "tidbyt-gen1.bin", &FirmwareReleaseInfo{
			TagName: "v1.7.5",
			Name:    "Stable 1.7.5",
			Body:    "Stable notes",
			HTMLURL: "https://github.com/tronbyt/firmware-esp32/releases/tag/v1.7.5",
		}, "firmware-esp32")
		seedFirmwareRelease(t, s.DataDir, "v1.8.0+build", "tidbyt-gen1.bin", nil, "")

		require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Updates(map[string]any{
			"info":    data.DeviceInfo{FirmwareVersion: "1.7.4", FirmwareType: "ESP32"},
			"img_url": "http://192.168.1.10:8000/testdevice/next",
		}).Error)

		req := newAPIRequest(http.MethodGet, "/v0/devices/testdevice", "test_api_key", nil)
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code)
		var dev DevicePayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &dev))
		require.NotNil(t, dev.Firmware)
		assert.Equal(t, "v1.7.5", dev.Firmware.LatestVersion)

		req = newAPIRequest(http.MethodGet, "/v0/devices/testdevice/firmware/release_notes", "test_api_key", nil)
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		var notes FirmwareReleaseNotesPayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &notes))
		assert.Equal(t, "v1.7.5", notes.Version)

		req = httptest.NewRequest(http.MethodPost, "/v0/devices/testdevice/ota", nil)
		req.Header.Set("Authorization", "Bearer test_api_key")
		rr = httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code, rr.Body.String())
		var otaResp map[string]string
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &otaResp))
		assert.Equal(t, "v1.7.5", otaResp["version"])
	})
}

func TestOTAAPICooldownRollbackIgnoresNewerReservation(t *testing.T) {
	s := newTestServerAPI(t)
	s.otaAPICooldown = 5 * time.Minute

	t1 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	prev1, hadPrev1, retry1 := s.reserveOTAAPICooldown("testdevice", t1)
	require.Zero(t, retry1)

	// Simulate a later request reserving after the cooldown elapsed while t1 was stalled.
	t2 := t1.Add(6 * time.Minute)
	_, _, retry2 := s.reserveOTAAPICooldown("testdevice", t2)
	require.Zero(t, retry2)

	// Rolling back the stale t1 reservation must NOT erase t2's newer reservation.
	s.rollbackOTAAPICooldown("testdevice", t1, prev1, hadPrev1)

	_, _, retry3 := s.reserveOTAAPICooldown("testdevice", t2.Add(time.Minute))
	assert.Positive(t, retry3, "stale rollback must not erase a newer cooldown reservation")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
