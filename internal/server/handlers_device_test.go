package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestHandleCreateDevicePost(t *testing.T) {
	s := newTestServer(t)

	// Create user
	user := data.User{Username: "testuser"}
	s.DB.Create(&user)

	// Prepare form data
	form := url.Values{}
	form.Add("name", "New Device")
	form.Add("device_type", "tidbyt_gen1")
	form.Add("brightness", "2")

	req, _ := http.NewRequest(http.MethodPost, "/devices/create", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	// Inject user into context (simulating RequireLogin)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleCreateDevicePost)
	handler.ServeHTTP(rr, req)

	// Check redirect to firmware page (tidbyt_gen1 supports firmware)
	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	// Verify DB
	var device data.Device
	if err := s.DB.First(&device, "name = ?", "New Device").Error; err != nil {
		t.Fatalf("Device not created in DB")
	}
	if device.Username != "testuser" {
		t.Errorf("Device username mismatch")
	}
	if loc := rr.Header().Get("Location"); loc != "/devices/"+device.ID+"/firmware" {
		t.Errorf("unexpected redirect: got %q want %q", loc, "/devices/"+device.ID+"/firmware")
	}
}

func TestHandleUpdateDevicePost(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:         "testdevice",
		Username:   "testuser",
		Name:       "Old Name",
		Brightness: data.Brightness(20),
	}
	s.DB.Create(&device)

	form := url.Values{}
	form.Add("name", "New Name")
	form.Add("device_type", "tidbyt_gen2")
	form.Add("brightness", "5")
	form.Add("default_interval", "10")
	form.Add("color_filter", "redshift")

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUpdateDevicePost)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	var updatedDevice data.Device
	s.DB.First(&updatedDevice, "id = ?", "testdevice")
	if updatedDevice.Name != "New Name" {
		t.Errorf("Name not updated")
	}
	if *updatedDevice.ColorFilter != "redshift" {
		t.Errorf("Color filter not updated")
	}
}

// TestHandleUpdateDevicePost_VolumeModes verifies the expected behavior under test.
func TestHandleUpdateDevicePost_VolumeModes(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:         "testdevice-vol",
		Username:   "testuser",
		Name:       "Volume Device",
		Brightness: data.Brightness(20),
	}
	s.DB.Create(&device)

	form := url.Values{}
	form.Add("name", "Volume Device Updated")
	form.Add("device_type", "tidbyt_gen2")
	form.Add("brightness", "5")
	form.Add("default_interval", "10")
	form.Add("night_mode_enabled", "on")
	form.Add("night_mode_volume", "45")
	form.Add("dim_mode_enabled", "on")
	form.Add("dim_mode_mute", "on")
	form.Add("dim_mode_volume", "20")

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice-vol/update", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUpdateDevicePost)
	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusSeeOther, rr.Code)

	var updatedDevice data.Device
	err := s.DB.First(&updatedDevice, "id = ?", "testdevice-vol").Error
	require.NoError(t, err)

	require.NotNil(t, updatedDevice.NightModeVolume)
	assert.Equal(t, 45, *updatedDevice.NightModeVolume)
	assert.True(t, updatedDevice.DimModeMute)
	require.NotNil(t, updatedDevice.DimModeVolume)
	assert.Equal(t, 20, *updatedDevice.DimModeVolume)
}

func TestHandleDeleteDevice(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{ID: "testdevice", Username: "testuser"}
	s.DB.Create(&device)
	app := data.App{DeviceID: "testdevice", Name: "TestApp", Iname: "100"}
	s.DB.Create(&app)

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/delete", nil)
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleDeleteDevice)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusSeeOther {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusSeeOther)
	}

	count, _ := gorm.G[data.Device](s.DB).Where("id = ?", "testdevice").Count(context.Background(), "*")
	if count != 0 {
		t.Errorf("Device not deleted")
	}
	count, _ = gorm.G[data.App](s.DB).Where("device_id = ?", "testdevice").Count(context.Background(), "*")
	if count != 0 {
		t.Errorf("App not deleted (cascade failed)")
	}
}

func TestHandleUpdateBrightness(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:         "testdevice",
		Username:   "testuser",
		Name:       "Test Device",
		Brightness: data.Brightness(20),
	}
	s.DB.Create(&device)

	bUI := 4 // Define bUI here

	form := url.Values{}
	form.Add("brightness", strconv.Itoa(bUI))

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update_brightness", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUpdateBrightness)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}

	var updatedDevice data.Device
	s.DB.First(&updatedDevice, "id = ?", "testdevice")

	expectedBrightness := data.BrightnessFromUIScale(bUI, nil) // For UI 4, this should be 35
	if updatedDevice.Brightness != expectedBrightness {
		t.Errorf("Brightness not updated correctly: got %v want %v", updatedDevice.Brightness, expectedBrightness)
	}
}

func TestHandleUpdateBrightness_Invalid(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:         "testdevice",
		Username:   "testuser",
		Name:       "Test Device",
		Brightness: data.Brightness(20),
	}
	s.DB.Create(&device)

	testCases := []string{"-1", "6", "abc"}

	for _, tc := range testCases {
		form := url.Values{}
		form.Add("brightness", tc)

		req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update_brightness", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ctx := context.WithValue(req.Context(), userContextKey, &user)
		ctx = context.WithValue(ctx, deviceContextKey, &device)
		req = req.WithContext(ctx)

		rr := httptest.NewRecorder()
		handler := http.HandlerFunc(s.handleUpdateBrightness)
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Errorf("handler returned wrong status code for input %s: got %v want %v", tc, rr.Code, http.StatusBadRequest)
		}
	}
}

func TestHandleUpdateInterval(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:              "testdevice",
		Username:        "testuser",
		DefaultInterval: 15,
	}
	s.DB.Create(&device)

	form := url.Values{}
	form.Add("interval", "30")

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update_interval", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleUpdateInterval)
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}

	var updatedDevice data.Device
	s.DB.First(&updatedDevice, "id = ?", "testdevice")
	if updatedDevice.DefaultInterval != 30 {
		t.Errorf("Interval not updated, got %d", updatedDevice.DefaultInterval)
	}
}

func TestHandleUpdateInterval_Invalid(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:              "testdevice",
		Username:        "testuser",
		DefaultInterval: 15,
	}
	s.DB.Create(&device)

	testCases := []string{"-1", "0", "abc"}

	for _, tc := range testCases {
		form := url.Values{}
		form.Add("interval", tc)

		req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update_interval", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		ctx := context.WithValue(req.Context(), userContextKey, &user)
		ctx = context.WithValue(ctx, deviceContextKey, &device)
		req = req.WithContext(ctx)

		rr := httptest.NewRecorder()
		handler := http.HandlerFunc(s.handleUpdateInterval)
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Errorf("handler returned wrong status code for input %s: got %v want %v", tc, rr.Code, http.StatusBadRequest)
		}
		if !strings.Contains(rr.Body.String(), "Interval must be 1 or greater") {
			t.Errorf("handler returned wrong error message for input %s: got %s want %s", tc, rr.Body.String(), "Interval must be 1 or greater")
		}
	}
}

func TestHandleSetNightModeOverride(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	device := data.Device{
		ID:               "testdevice",
		Username:         "testuser",
		Name:             "Test Device",
		NightModeEnabled: true,
		NightStart:       "22:00",
		NightEnd:         "06:00",
	}
	s.DB.Create(&device)

	form := url.Values{}
	form.Add("active", "true")

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/set_night_mode_override", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleSetNightModeOverride)
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var updatedDevice data.Device
	require.NoError(t, s.DB.First(&updatedDevice, "id = ?", "testdevice").Error)
	require.NotNil(t, updatedDevice.NightModeOverride)
	require.NotNil(t, updatedDevice.NightModeOverrideUntil)
	assert.True(t, *updatedDevice.NightModeOverride)
	assert.True(t, updatedDevice.NightModeOverrideUntil.After(time.Now().Add(-time.Minute)))
}

func TestHandleSetDimModeOverride(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser"}
	s.DB.Create(&user)
	dimTime := "18:00"
	device := data.Device{
		ID:             "testdevice",
		Username:       "testuser",
		Name:           "Test Device",
		DimModeEnabled: true,
		DimTime:        &dimTime,
	}
	s.DB.Create(&device)

	form := url.Values{}
	form.Add("active", "true")

	req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/set_dim_mode_override", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(s.handleSetDimModeOverride)
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var updatedDevice data.Device
	require.NoError(t, s.DB.First(&updatedDevice, "id = ?", "testdevice").Error)
	require.NotNil(t, updatedDevice.DimModeOverride)
	require.NotNil(t, updatedDevice.DimModeOverrideUntil)
	assert.True(t, *updatedDevice.DimModeOverride)
	assert.True(t, updatedDevice.DimModeOverrideUntil.After(time.Now().Add(-time.Minute)))
}

func TestHandleUpdateFirmwareSettings_ColorOrder(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "testdevice",
		Username: "testuser",
		Name:     "Test Device",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	post := func(value string) *httptest.ResponseRecorder {
		form := url.Values{}
		form.Add("color_order", value)

		req, _ := http.NewRequest(http.MethodPost, "/devices/testdevice/update_firmware_settings", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		reqCtx := context.WithValue(req.Context(), userContextKey, &user)
		reqCtx = context.WithValue(reqCtx, deviceContextKey, &device)
		req = req.WithContext(reqCtx)

		rr := httptest.NewRecorder()
		http.HandlerFunc(s.handleUpdateFirmwareSettings).ServeHTTP(rr, req)
		return rr
	}

	// An unknown order is rejected here rather than sent to the device.
	for _, tc := range []string{"xyz", "rgbb", "rg"} {
		assert.Equal(t, http.StatusBadRequest, post(tc).Code, "input %q", tc)
	}

	// The firmware compares case-insensitively, so any case is accepted and the
	// canonical lower-case form is what gets sent.
	ch := s.Broadcaster.Subscribe(device.ID)
	defer s.Broadcaster.Unsubscribe(device.ID, ch)

	rr := post("BGR")
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	select {
	case msg := <-ch:
		cmdMsg, ok := msg.(DeviceCommandMessage)
		require.True(t, ok, "unexpected message type from broadcaster: %T", msg)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(cmdMsg.Payload, &payload))
		assert.Equal(t, "bgr", payload["color_order"])
	case <-time.After(1 * time.Second):
		require.Fail(t, "timed out waiting for broadcaster notification")
	}
}

// assertFirmwareBoolBroadcast verifies the expected behavior under test.
func assertFirmwareBoolBroadcast(t *testing.T, s *Server, user *data.User, device *data.Device, field string, value bool) {
	t.Helper()
	ch := s.Broadcaster.Subscribe(device.ID)
	defer s.Broadcaster.Unsubscribe(device.ID, ch)

	form := url.Values{}
	form.Add(field, strconv.FormatBool(value))

	req, _ := http.NewRequest(http.MethodPost, "/devices/"+device.ID+"/update_firmware_settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	reqCtx := context.WithValue(req.Context(), userContextKey, user)
	reqCtx = context.WithValue(reqCtx, deviceContextKey, device)
	req = req.WithContext(reqCtx)

	rr := httptest.NewRecorder()
	http.HandlerFunc(s.handleUpdateFirmwareSettings).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, "body: %s", rr.Body.String())

	select {
	case msg := <-ch:
		cmdMsg, ok := msg.(DeviceCommandMessage)
		require.True(t, ok, "unexpected message type from broadcaster: %T", msg)
		var payload map[string]any
		require.NoError(t, json.Unmarshal(cmdMsg.Payload, &payload))
		assert.Len(t, payload, 1)
		assert.Equal(t, value, payload[field])
	case <-time.After(1 * time.Second):
		require.Fail(t, "timed out waiting for broadcaster notification")
	}
}

// assertFirmwareCheckboxState verifies the expected behavior under test.
func assertFirmwareCheckboxState(t *testing.T, s *Server, user *data.User, device data.Device, fieldID string, wantShown bool, wantChecked bool) {
	t.Helper()
	ctx := context.Background()
	_, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Delete(ctx)
	require.NoError(t, err)
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	req, _ := http.NewRequest(http.MethodGet, "/devices/"+device.ID+"/update", nil)
	reqCtx := context.WithValue(req.Context(), userContextKey, user)
	reqCtx = context.WithValue(reqCtx, deviceContextKey, &device)
	req = req.WithContext(reqCtx)

	rr := httptest.NewRecorder()
	http.HandlerFunc(s.handleUpdateDeviceGet).ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	body := rr.Body.String()
	_, after, shown := strings.Cut(body, `id="`+fieldID+`"`)
	assert.Equal(t, wantShown, shown)
	if shown {
		attrs, _, _ := strings.Cut(after, "onchange=")
		assert.Equal(t, wantChecked, strings.Contains(attrs, "checked"))
	}
}

// TestHandleUpdateFirmwareSettings_TouchBeep verifies the expected behavior under test.
func TestHandleUpdateFirmwareSettings_TouchBeep(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "testdevice",
		Username: "testuser",
		Name:     "Test Device",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	// The checkbox posts "true" or "false"; both must reach the device.
	for _, value := range []bool{true, false} {
		assertFirmwareBoolBroadcast(t, s, &user, &device, "touch_beep", value)
	}
}

// The Beep On Touch checkbox is only offered for a Tidbyt Gen2 whose firmware
// reported touch_beep in client_info; older firmware never reports it.
func TestHandleUpdateDeviceGet_TouchBeepVisibility(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))

	for _, tc := range []struct {
		name        string
		deviceType  data.DeviceType
		touchBeep   *bool
		wantShown   bool
		wantChecked bool
	}{
		{"gen2 not reported", data.DeviceTidbytGen2, nil, false, false},
		{"gen2 reported off", data.DeviceTidbytGen2, new(false), true, false},
		{"gen2 reported on", data.DeviceTidbytGen2, new(true), true, true},
		{"gen1 reported on", data.DeviceTidbytGen1, new(true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := data.Device{
				ID:       "testdevice",
				Username: "testuser",
				Name:     "Test Device",
				Type:     tc.deviceType,
			}
			device.Info.ProtocolType = data.ProtocolWS
			device.Info.FirmwareType = "ESP32"
			device.Info.FirmwareVersion = "dev"
			device.Info.TouchBeep = tc.touchBeep

			assertFirmwareCheckboxState(t, s, &user, device, "touch_beep", tc.wantShown, tc.wantChecked)
		})
	}
}

// TestHandleUpdateFirmwareSettings_Clock8MHz verifies the expected behavior under test.
func TestHandleUpdateFirmwareSettings_Clock8MHz(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "testdevice",
		Username: "testuser",
		Name:     "Test Device",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	// The checkbox posts "true" or "false"; both must reach the device.
	for _, value := range []bool{true, false} {
		assertFirmwareBoolBroadcast(t, s, &user, &device, "clock_8mhz", value)
	}
}

// The 8MHz Pixel Clock checkbox is only offered for a Tidbyt Gen1/Gen2 whose
// firmware reported clock_8mhz in client_info; older firmware never reports it.
func TestHandleUpdateDeviceGet_Clock8MHzVisibility(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))

	for _, tc := range []struct {
		name        string
		deviceType  data.DeviceType
		clock8MHz   *bool
		wantShown   bool
		wantChecked bool
	}{
		{"gen1 reported on", data.DeviceTidbytGen1, new(true), true, true},
		{"gen2 reported on", data.DeviceTidbytGen2, new(true), true, true},
		{"gen2 reported off", data.DeviceTidbytGen2, new(false), true, false},
		{"gen2 not reported", data.DeviceTidbytGen2, nil, false, false},
		{"s3 reported on", data.DeviceTronbytS3, new(true), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := data.Device{
				ID:       "testdevice",
				Username: "testuser",
				Name:     "Test Device",
				Type:     tc.deviceType,
			}
			device.Info.ProtocolType = data.ProtocolWS
			device.Info.FirmwareType = "ESP32"
			device.Info.FirmwareVersion = "dev"
			device.Info.Clock8MHz = tc.clock8MHz

			assertFirmwareCheckboxState(t, s, &user, device, "clock_8mhz", tc.wantShown, tc.wantChecked)
		})
	}
}

// TestHandleUpdateFirmwareSettings_StartupSound verifies the expected behavior under test.
func TestHandleUpdateFirmwareSettings_StartupSound(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "testdevice",
		Username: "testuser",
		Name:     "Test Device",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	for _, value := range []bool{true, false} {
		assertFirmwareBoolBroadcast(t, s, &user, &device, "startup_sound", value)
		updated, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).First(ctx)
		require.NoError(t, err)
		require.NotNil(t, updated.Info.StartupSound)
		assert.Equal(t, value, *updated.Info.StartupSound)
	}
}

// TestHandleUpdateFirmwareSettings_StartupSound_DBError verifies the expected behavior under test.
func TestHandleUpdateFirmwareSettings_StartupSound_DBError(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "testdevice-dberr",
		Username: "testuser",
		Name:     "Test Device",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	sqlDB, err := s.DB.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	form := strings.NewReader("startup_sound=true")
	req := httptest.NewRequest(http.MethodPost, "/devices/testdevice-dberr/update_firmware_settings", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()

	s.handleUpdateFirmwareSettings(rr, req)
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
}

// TestHandleUpdateDeviceGet_StartupSoundVisibility verifies the expected behavior under test.
func TestHandleUpdateDeviceGet_StartupSoundVisibility(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))

	noneCap := data.AudioCapNone
	for _, tc := range []struct {
		name            string
		deviceType      data.DeviceType
		audioCapability *data.AudioCapability
		startupSound    *bool
		wantShown       bool
		wantChecked     bool
	}{
		{"gen2 not reported", data.DeviceTidbytGen2, nil, nil, true, true},
		{"gen2 reported off", data.DeviceTidbytGen2, nil, new(false), true, false},
		{"gen2 reported on", data.DeviceTidbytGen2, nil, new(true), true, true},
		{"gen1 not reported", data.DeviceTidbytGen1, nil, nil, false, false},
		{"gen1 reported on", data.DeviceTidbytGen1, nil, new(true), true, true},
		{"gen2 audio disabled", data.DeviceTidbytGen2, &noneCap, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := data.Device{
				ID:              "testdevice",
				Username:        "testuser",
				Name:            "Test Device",
				Type:            tc.deviceType,
				AudioCapability: tc.audioCapability,
			}
			device.Info.ProtocolType = data.ProtocolWS
			device.Info.FirmwareType = "ESP32"
			device.Info.FirmwareVersion = "dev"
			device.Info.StartupSound = tc.startupSound

			assertFirmwareCheckboxState(t, s, &user, device, "startup_sound", tc.wantShown, tc.wantChecked)
		})
	}
}

// TestHandleUpdateDevice_AudioCapabilityVisibility verifies the expected behavior under test.
func TestHandleUpdateDevice_AudioCapabilityVisibility(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))

	for _, tc := range []struct {
		name       string
		deviceType data.DeviceType
		wantShown  bool
	}{
		{"gen1 hidden", data.DeviceTidbytGen1, false},
		{"pixoticker hidden", data.DevicePixoticker, false},
		{"gen2 shown", data.DeviceTidbytGen2, true},
		{"s3 shown", data.DeviceTronbytS3, true},
		{"niblet shown", data.DeviceNiblet, true},
		{"tronberry shown", data.DeviceRaspberryPi, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := data.Device{
				ID:       "test-dev-" + strings.ReplaceAll(tc.name, " ", "-"),
				Username: "testuser",
				Name:     "Test Device",
				Type:     tc.deviceType,
				APIKey:   "key-" + strings.ReplaceAll(tc.name, " ", "-"),
			}
			require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

			req, _ := http.NewRequest(http.MethodGet, "/devices/"+device.ID+"/update", nil)
			reqCtx := context.WithValue(req.Context(), userContextKey, &user)
			reqCtx = context.WithValue(reqCtx, deviceContextKey, &device)
			req = req.WithContext(reqCtx)

			rr := httptest.NewRecorder()
			http.HandlerFunc(s.handleUpdateDeviceGet).ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)

			body := rr.Body.String()
			shown := strings.Contains(body, `id="audio_capability"`)
			assert.Equal(t, tc.wantShown, shown)
		})
	}
}

// TestHandleSetMute verifies the expected behavior under test.
func TestHandleSetMute(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))

	device := data.Device{
		ID:       "dev-mute-test",
		Username: "testuser",
		Name:     "Mute Test Device",
		Muted:    false,
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	// Test mute = true
	ch := s.Broadcaster.Subscribe(device.ID)
	defer s.Broadcaster.Unsubscribe(device.ID, ch)

	form := strings.NewReader("muted=true")
	req := httptest.NewRequest(http.MethodPost, "/devices/dev-mute-test/set_mute", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()

	s.handleSetMute(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	select {
	case msg := <-ch:
		assert.Nil(t, msg)
	case <-time.After(time.Second):
		t.Fatal("expected broadcaster notify on mute update")
	}

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, true, resp["muted"])
	assert.Equal(t, true, resp["isMuted"])

	updated, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).First(ctx)
	require.NoError(t, err)
	assert.True(t, updated.Muted)

	// Test mute = false
	form = strings.NewReader("muted=false")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-mute-test/set_mute", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleSetMute(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	resp = nil
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, false, resp["muted"])
	assert.Equal(t, false, resp["isMuted"])

	updated, err = gorm.G[data.Device](s.DB).Where("id = ?", device.ID).First(ctx)
	require.NoError(t, err)
	assert.False(t, updated.Muted)

	// Test invalid muted param
	form = strings.NewReader("muted=invalid")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-mute-test/set_mute", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleSetMute(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

// TestHandleTestSoundDevice verifies the expected behavior under test.
func TestHandleTestSoundDevice(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser-sound"}
	require.NoError(t, s.DB.Create(&user).Error)

	piezoCap := data.AudioCapPiezo
	device := data.Device{
		ID:              "dev-test-sound",
		Username:        user.Username,
		Name:            "Test Sound Device",
		AudioCapability: &piezoCap,
		Volume:          80,
	}
	require.NoError(t, s.DB.Create(&device).Error)

	// 1. Device is unmuted: test sound succeeds
	form := strings.NewReader("sound=default:chime")
	req := httptest.NewRequest(http.MethodPost, "/devices/dev-test-sound/test_sound", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()

	s.handleTestSoundDevice(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "ok", resp["status"])
	assert.Equal(t, "default:chime", resp["sound"])

	// 2. Device is muted: test sound is rejected with friendly 400
	device.Muted = true
	form = strings.NewReader("sound=default:chime")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-test-sound/test_sound", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleTestSoundDevice(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "Device is currently muted")

	// 3. Test sound with custom volume override
	device.Muted = false
	form = strings.NewReader("sound=default:ding&volume=45")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-test-sound/test_sound", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleTestSoundDevice(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 45, device.Volume)

	// 4. Test sound with unknown/unplayable sound ID returns 400
	form = strings.NewReader("sound=nonexistent-sound.wav")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-test-sound/test_sound", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleTestSoundDevice(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "Sound not found or not playable on this device")
}

// TestUpdateVolume verifies the expected behavior under test.
func TestUpdateVolume(t *testing.T) {
	s := newTestServer(t)

	user := data.User{Username: "testuser-vol"}
	require.NoError(t, s.DB.Create(&user).Error)

	device := data.Device{
		ID:       "dev-vol-test",
		Username: user.Username,
		Name:     "Volume Device",
		Volume:   100,
	}
	require.NoError(t, s.DB.Create(&device).Error)

	// 1. Valid volume update
	form := strings.NewReader("volume=65")
	req := httptest.NewRequest(http.MethodPost, "/devices/dev-vol-test/update_volume", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()

	s.handleUpdateVolume(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	reloaded, err := gorm.G[data.Device](s.DB).Where("id = ?", "dev-vol-test").First(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 65, reloaded.Volume)

	// 2. Invalid volume (< 0)
	form = strings.NewReader("volume=-5")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-vol-test/update_volume", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleUpdateVolume(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// 3. Invalid volume (> 100)
	form = strings.NewReader("volume=105")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-vol-test/update_volume", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleUpdateVolume(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)

	// 4. Invalid volume (non-numeric)
	form = strings.NewReader("volume=invalid")
	req = httptest.NewRequest(http.MethodPost, "/devices/dev-vol-test/update_volume", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr = httptest.NewRecorder()

	s.handleUpdateVolume(rr, req)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

// The edit page links back to this device's card on the home page.
func TestHandleUpdateDeviceGet_BackLink(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "kitchen-display",
		Username: "testuser",
		Name:     "Kitchen",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	req := httptest.NewRequest(http.MethodGet, "/devices/"+device.ID+"/update", nil)
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()
	s.handleUpdateDeviceGet(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	body := rr.Body.String()
	assert.Contains(t, body, `class="settings-back" href="/#device-card-kitchen-display"`)
	assert.Contains(t, body, "Back to devices")
}

func TestHandleUpdateDeviceGet_URLFieldsReadonly(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	user := data.User{Username: "testuser"}
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &user))
	device := data.Device{
		ID:       "kitchen-display",
		Username: "testuser",
		Name:     "Kitchen",
		ImgURL:   "http://example.test/kitchen-display/next",
		WsURL:    "ws://example.test/kitchen-display/ws",
	}
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	req := httptest.NewRequest(http.MethodGet, "/devices/"+device.ID+"/update", nil)
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, &user))
	req = req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device))
	rr := httptest.NewRecorder()
	s.handleUpdateDeviceGet(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	body := rr.Body.String()
	ws := strings.Index(body, `id="ws_url"`)
	img := strings.Index(body, `id="img_url"`)
	require.NotEqual(t, -1, ws)
	require.NotEqual(t, -1, img)
	assert.Less(t, ws, img, "WebSocket URL should come before Image URL")
	assert.Regexp(t, `(?s)<input name="ws_url"[^>]*readonly`, body)
	assert.Regexp(t, `(?s)<input name="img_url"[^>]*readonly`, body)
}
