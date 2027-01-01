package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const installationsURL = "/v0/devices/testdevice/installations"

func TestAPICreateInstallation(t *testing.T) {
	s := newTestServerAPI(t)
	const star = `
load("render.star", "render")
def main(config):
    return render.Root(child=render.Box(width=64, height=32, color="#00ff00"))
`
	system := filepath.Join("system-apps", "apps", "clock")
	custom := filepath.Join("users", "testuser", "apps", "clock", "clock.star")
	for _, name := range []string{filepath.Join(system, "clock.star"), custom} {
		full := filepath.Join(s.DataDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
		require.NoError(t, os.WriteFile(full, []byte(star), 0644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(s.DataDir, system, "manifest.yaml"), []byte("recommendedInterval: 7\n"), 0644))
	s.RefreshSystemAppsCache()

	create := func(body string) AppPayload {
		t.Helper()
		req := newAPIRequest(http.MethodPost, installationsURL, "test_api_key", []byte(body))
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
		var app AppPayload
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &app))
		require.NotEmpty(t, app.ID)
		assert.Equal(t, installationsURL+"/"+app.ID, rr.Header().Get("Location"))
		assert.Equal(t, "clock", app.AppID)
		assert.True(t, app.Enabled)
		assert.False(t, app.Pushed)
		assert.Positive(t, app.LastRenderAt)
		assert.False(t, app.IsInactive)
		get := httptest.NewRecorder()
		s.Router.ServeHTTP(get, newAPIRequest(http.MethodGet, rr.Header().Get("Location"), "test_api_key", nil))
		require.Equal(t, http.StatusOK, get.Code)
		assert.JSONEq(t, rr.Body.String(), get.Body.String())
		return app
	}

	first := create(`{"appID":"clock"}`)
	assert.Equal(t, 7, first.RenderIntervalMin)
	assert.Zero(t, first.DisplayTimeSec)
	again := create(`{"appID":"clock","renderIntervalMin":0}`)
	assert.Zero(t, again.RenderIntervalMin)
	assert.NotEqual(t, first.ID, again.ID)

	_, err := gorm.G[data.User](s.DB).Where("username = ?", "testuser").Update(t.Context(), "add_apps_to_top", true)
	require.NoError(t, err)
	uploaded := create(`{"appID":"clock","source":"custom","renderIntervalMin":5,"displayTimeSec":15}`)
	assert.Equal(t, 5, uploaded.RenderIntervalMin)
	assert.Equal(t, 15, uploaded.DisplayTimeSec)

	rows, err := gorm.G[data.App](s.DB).Where("device_id = ?", "testdevice").Order("id").Find(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 3)
	assert.Equal(t, system, *rows[0].Path)
	assert.Equal(t, custom, *rows[2].Path)
	assert.Zero(t, rows[2].Order)
	assert.Less(t, rows[2].Order, rows[0].Order)
	assert.Less(t, rows[0].Order, rows[1].Order)
}

func TestAPICreateInstallationThenConfigure(t *testing.T) {
	s := newTestServerAPI(t)
	dir := filepath.Join(s.DataDir, "users", "testuser", "apps", "color")
	require.NoError(t, os.MkdirAll(dir, 0755))
	const star = `
load("render.star", "render")
def main(config):
    color = config.get("color")
    if not color:
        fail("missing color")
    return render.Root(child=render.Box(width=64, height=32, color=color))
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "color.star"), []byte(star), 0644))

	create := newAPIRequest(http.MethodPost, installationsURL, "test_api_key",
		[]byte(`{"appID":"color","source":"custom","renderIntervalMin":60}`))
	created := httptest.NewRecorder()
	s.Router.ServeHTTP(created, create)
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	var app AppPayload
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &app))
	require.True(t, app.IsInactive)
	require.Positive(t, app.LastRenderAt)

	patch := newAPIRequest(http.MethodPatch, created.Header().Get("Location"), "test_api_key",
		[]byte(`{"config":{"color":"#00ff00"}}`))
	updated := httptest.NewRecorder()
	s.Router.ServeHTTP(updated, patch)
	require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())

	// The first rotation after PATCH must retry the render without waiting an hour.
	device, err := s.reloadDevice("testdevice")
	require.NoError(t, err)
	next, _, err := s.determineNextApp(t.Context(), device, &data.User{Username: device.Username})
	require.NoError(t, err)
	require.NotNil(t, next, "rotation skipped the configured installation")
	assert.Equal(t, app.ID, next.Iname)
	assert.Equal(t, 60, next.UInterval)
	assert.NotNil(t, next.LastSuccessfulRender)
}

func TestAPICreateInstallationRejections(t *testing.T) {
	s := newTestServerAPI(t)
	for _, dir := range []string{"users/testuser/apps", "users/testuser/repo/apps", "users/admin/apps"} {
		id := "duplicate"
		if dir == "users/admin/apps" {
			id = "private"
		}
		full := filepath.Join(s.DataDir, dir, id)
		require.NoError(t, os.MkdirAll(full, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(full, id+".star"), []byte("def main(config): return []"), 0644))
	}
	const custom = `{"appID":"duplicate","source":"custom"}`
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"missing ID", `{}`, 400},
		{"unknown source", `{"appID":"clock","source":"other"}`, 400},
		{"raw path", `{"appID":"clock","path":"users/admin/apps/private"}`, 400},
		{"trailing data", custom + `{}`, 400},
		{"excessive interval", `{"appID":"clock","renderIntervalMin":9223372036854775807}`, 400},
		{"negative dwell", `{"appID":"clock","displayTimeSec":-1}`, 400},
		{"negative interval", `{"appID":"clock","renderIntervalMin":-1}`, 400},
		{"unknown system app", `{"appID":"duplicate"}`, 404},
		{"another user's app", `{"appID":"private","source":"custom"}`, 404},
		{"ambiguous", custom, 409},
		{"device key", custom, 403},
		{"query key", custom, 401},
		{"wrong owner", custom, 404},
		{"cross-site", custom, 403},
		{"custom apps disabled", custom, 403},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := newAPIRequest(http.MethodPost, installationsURL, "test_api_key", []byte(tt.body))
			switch tt.name {
			case "device key":
				req.Header.Set("Authorization", "Bearer device_api_key")
			case "query key":
				req.Header.Del("Authorization")
				req.URL.RawQuery = "key=test_api_key"
			case "wrong owner":
				req.Header.Set("Authorization", "Bearer admin_test_api_key")
			case "cross-site":
				req.Header.Set("Sec-Fetch-Site", "cross-site")
			case "custom apps disabled":
				s.Config.BlockCustomApps = true
			}
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, tt.status, rr.Code, rr.Body.String())
		})
	}
	count, err := gorm.G[data.App](s.DB).Count(t.Context(), "*")
	require.NoError(t, err)
	assert.Zero(t, count)
}

func TestAPICreateInstallationCompatibility(t *testing.T) {
	s := newTestServerAPI(t)
	dir := filepath.Join(s.DataDir, "system-apps", "apps", "clock")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "clock.star"), []byte("def main(config): return []"), 0644))

	for _, tt := range []struct {
		name     string
		device   data.DeviceType
		manifest string
	}{
		{"broken", data.DeviceTidbytGen1, "broken: true\n"},
		{"incompatible", data.DeviceRaspberryPiSquare, "supports64x64: false\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(tt.manifest), 0644))
			s.RefreshSystemAppsCache()
			_, err := gorm.G[data.Device](s.DB).Where("id = ?", "testdevice").Update(t.Context(), "type", tt.device)
			require.NoError(t, err)
			req := newAPIRequest(http.MethodPost, installationsURL, "test_api_key", []byte(`{"appID":"clock"}`))
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
		})
	}
}
