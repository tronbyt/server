package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tronbyt-server/internal/data"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebsockets_Client(t *testing.T) {
	s := newTestServerAPI(t)

	// Create a test device
	deviceID := "ws_test_device"
	device := data.Device{
		ID:              deviceID,
		Username:        "testuser", // Matches user created in newTestServerAPI
		Name:            "WS Test Device",
		APIKey:          "ws_api_key",
		Brightness:      50,
		DefaultInterval: 10,
	}
	assert.NoError(t, s.DB.Create(&device).Error, "Failed to create test device")

	// Create a dummy pushed app so we get a real image
	appIname := "1"
	path := "pushed:1"
	app := data.App{
		DeviceID:    deviceID,
		Iname:       appIname,
		Name:        "WS Test App",
		Pushed:      true,
		Enabled:     true,
		Order:       0,
		DisplayTime: 5,
		Path:        &path,
	}
	assert.NoError(t, s.DB.Create(&app).Error, "Failed to create test app")

	// Create dummy WebP file
	webpDir := filepath.Join(s.DataDir, "webp", deviceID, "pushed")
	assert.NoError(t, os.MkdirAll(webpDir, 0755), "Failed to create webp dir")
	// 1x1 green pixel webp
	dummyWebp := []byte{
		0x52, 0x49, 0x46, 0x46, 0x24, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50, 0x56, 0x50, 0x38, 0x20,
		0x18, 0x00, 0x00, 0x00, 0x30, 0x01, 0x00, 0x9d, 0x01, 0x2a, 0x01, 0x00, 0x01, 0x00, 0x00, 0x3e,
		0x0d, 0x03, 0x00, 0xfe, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}

	webpPath := filepath.Join(webpDir, appIname+".webp")
	assert.NoError(t, os.WriteFile(webpPath, dummyWebp, 0644), "Failed to write dummy webp")

	// Start Test Server
	ts := httptest.NewServer(s)
	defer ts.Close()

	// Construct WS URL
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/" + deviceID + "/ws"

	// Connect WS Client
	dialer := websocket.Dialer{}
	conn, resp, err := dialer.Dial(wsURL, nil)
	assert.NoError(t, err, "WS connection failed")
	defer func() {
		if err := conn.Close(); err != nil {
			t.Logf("Failed to close connection: %v", err)
		}
	}()

	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode, "Expected status 101")

	// Message Expectation Loop
	// We expect:
	// 1. JSON: {"dwell_secs": ...}
	// 2. JSON: {"brightness": ...} (Optional, but likely sent on first connect)
	// 3. Binary: Image Data

	gotDwell := false
	gotBrightness := false
	gotImage := false

	// Set read deadline
	assert.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)), "Failed to set read deadline")

	for range 3 {
		msgType, msgData, err := conn.ReadMessage()
		assert.NoError(t, err, "ReadMessage failed")

		switch msgType {
		case websocket.TextMessage:
			var msgMap map[string]any
			assert.NoError(t, json.Unmarshal(msgData, &msgMap), "Failed to parse JSON", string(msgData))

			if _, ok := msgMap["dwell_secs"]; ok {
				gotDwell = true
			}
			if _, ok := msgMap["brightness"]; ok {
				gotBrightness = true
			}
		case websocket.BinaryMessage:
			gotImage = true
			assert.Equal(t, len(dummyWebp), len(msgData), "Image size mismatch")
		}
	}

	assert.True(t, gotDwell, "Did not receive dwell_secs message")
	// Brightness is only sent if changed from -1, which it is on first connect
	assert.True(t, gotBrightness, "Did not receive brightness message")
	assert.True(t, gotImage, "Did not receive image message")

	// Send Client Info (mimic firmware)
	clientInfo := ClientInfo{
		FirmwareVersion: "1.0.0",
		MACAddress:      "00:11:22:33:44:55",
		ColorOrder:      new("GBR"), // stored normalized, see normalizeColorOrder
		TouchBeep:       new(true),
		Clock8MHz:       new(true),
		MaxChunkSize:    new(40000),
	}
	msg := WSMessage{
		ClientInfo: &clientInfo,
	}
	assert.NoError(t, conn.WriteJSON(msg), "Failed to write client info")

	// Verify device info updated in DB
	assert.Eventually(t, func() bool {
		var updatedDevice data.Device
		s.DB.First(&updatedDevice, "id = ?", deviceID)
		return updatedDevice.Info.FirmwareVersion == "1.0.0" && updatedDevice.Info.MACAddress == "00:11:22:33:44:55" &&
			updatedDevice.Info.ColorOrder != nil && *updatedDevice.Info.ColorOrder == "gbr" &&
			updatedDevice.Info.Clock8MHz != nil && *updatedDevice.Info.Clock8MHz &&
			updatedDevice.Info.TouchBeep != nil && *updatedDevice.Info.TouchBeep &&
			updatedDevice.Info.MaxChunkSize != nil && *updatedDevice.Info.MaxChunkSize == 40000 &&
			s.GetMaxChunkSizeForDevice(&updatedDevice) == 40000
	}, 2*time.Second, 100*time.Millisecond, "Device info was not updated in the database in time")

	// Send ACK to simulate display start
	displaying := 1
	ackMsg := WSMessage{
		Displaying: &displaying,
	}
	assert.NoError(t, conn.WriteJSON(ackMsg), "Failed to write ACK")
}

// TestWebsockets_NotificationSoundUpdatedWhileWaitingForACK verifies the expected behavior under test.
func TestWebsockets_NotificationSoundUpdatedWhileWaitingForACK(t *testing.T) {
	s := newTestServerAPI(t)

	deviceID := "ws_sound_device"
	device := data.Device{
		ID:              deviceID,
		Username:        "testuser",
		Name:            "WS Sound Device",
		Type:            data.DeviceRaspberryPiWide,
		Brightness:      50,
		DefaultInterval: 10,
	}
	assert.NoError(t, s.DB.Create(&device).Error)

	initialSound := "chime"
	appIname := "sound_app"
	path := "pushed:sound_app"
	app := data.App{
		DeviceID:                 deviceID,
		Iname:                    appIname,
		Name:                     "Sound App",
		Pushed:                   true,
		Enabled:                  true,
		Order:                    0,
		DisplayTime:              5,
		Path:                     &path,
		NotificationSound:        &initialSound,
		NotificationSoundTrigger: "every_display",
	}
	assert.NoError(t, s.DB.Create(&app).Error)

	webpDir := filepath.Join(s.DataDir, "webp", deviceID, "pushed")
	assert.NoError(t, os.MkdirAll(webpDir, 0755))
	dummyWebp := []byte{
		0x52, 0x49, 0x46, 0x46, 0x24, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50, 0x56, 0x50, 0x38, 0x20,
		0x18, 0x00, 0x00, 0x00, 0x30, 0x01, 0x00, 0x9d, 0x01, 0x2a, 0x01, 0x00, 0x01, 0x00, 0x00, 0x3e,
		0x0d, 0x03, 0x00, 0xfe, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}
	assert.NoError(t, os.WriteFile(filepath.Join(webpDir, appIname+".webp"), dummyWebp, 0644))

	ts := httptest.NewServer(s)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/" + deviceID + "/ws"

	dialer := websocket.Dialer{}
	conn, _, err := dialer.Dial(wsURL, nil)
	assert.NoError(t, err)
	defer func() { _ = conn.Close() }()

	assert.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	// Drain initial frame messages until binary image
	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	// While server is waiting for ACK, update the app sound to "bell"
	newSound := "bell"
	assert.NoError(t, s.DB.Model(&data.App{ID: app.ID}).Update("notification_sound", newSound).Error)
	s.notifyDashboard("testuser", WSEvent{Type: "apps_changed", DeviceID: deviceID})

	// Give a moment for the broadcast channel to be processed by wsWriteLoop
	time.Sleep(50 * time.Millisecond)

	// Send ACK from device, followed immediately by a duplicate/stale ACK to test draining
	displaying := 1
	assert.NoError(t, conn.WriteJSON(WSMessage{Displaying: &displaying}))
	assert.NoError(t, conn.WriteJSON(WSMessage{Displaying: &displaying}))

	// Expect sound message
	var soundMsg map[string]any
	assert.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	for {
		msgType, data, err := conn.ReadMessage()
		require.NoError(t, err, "did not receive sound message")
		if msgType == websocket.TextMessage {
			var parsed map[string]any
			if err := json.Unmarshal(data, &parsed); err == nil {
				if parsed["type"] == "sound" {
					soundMsg = parsed
					break
				}
			}
		}
	}

	assert.NotNil(t, soundMsg)
	soundURL, ok := soundMsg["sound"].(string)
	assert.True(t, ok)
	assert.Contains(t, soundURL, "bell.wav", "Expected updated sound 'bell.wav', got: %s", soundURL)

	// Drain messages for the next frame iteration until the binary image is sent
	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	// Because the duplicate/stale ACK was drained before entering the wait loop,
	// the server is currently waiting for the second frame's ACK.
	// Update the sound to "chime" while it is waiting. If the stale ACK had NOT been drained,
	// the server would have already consumed it and sent "bell.wav" upon image transmission.
	thirdSound := "chime"
	assert.NoError(t, s.DB.Model(&data.App{ID: app.ID}).Update("notification_sound", thirdSound).Error)
	s.notifyDashboard("testuser", WSEvent{Type: "apps_changed", DeviceID: deviceID})
	time.Sleep(50 * time.Millisecond)

	// Now send legitimate fresh ACK confirming the second frame display
	disp2 := 2
	assert.NoError(t, conn.WriteJSON(WSMessage{Displaying: &disp2}))

	// Verify that sound is sent now in response to the fresh ACK with the updated "chime.wav"
	var secondSoundMsg map[string]any
	for {
		msgType, data, err := conn.ReadMessage()
		require.NoError(t, err, "did not receive second sound message")
		if msgType == websocket.TextMessage {
			var parsed map[string]any
			if err := json.Unmarshal(data, &parsed); err == nil && parsed["type"] == "sound" {
				secondSoundMsg = parsed
				break
			}
		}
	}
	assert.NotNil(t, secondSoundMsg)
	soundURL2, ok := secondSoundMsg["sound"].(string)
	assert.True(t, ok)
	assert.Contains(t, soundURL2, "chime.wav", "Expected sound 'chime.wav', got: %s", soundURL2)
}

// An OTA triggered while a device is connected is delivered immediately over
// the live socket and cleared, so the reboot does not trigger a second update.
func TestWebsockets_OTAImmediateDeliveryClearsPending(t *testing.T) {
	s := newTestServerAPI(t)
	addFirmwareRelease(t, s, "v1.7.5", "tidbyt-gen1.bin")

	var device data.Device
	require.NoError(t, s.DB.First(&device, "id = ?", "testdevice").Error)
	var user data.User
	require.NoError(t, s.DB.First(&user, "username = ?", "testuser").Error)

	ts := httptest.NewServer(s)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/testdevice/ws"
	dialer := websocket.Dialer{}
	conn, _, err := dialer.Dial(wsURL, nil)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	// Wait until the write loop has subscribed and started streaming.
	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	req := httptest.NewRequest(http.MethodPost, "http://localhost:8000/devices/testdevice/ota", strings.NewReader("version=v1.7.5"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	ctx := context.WithValue(req.Context(), userContextKey, &user)
	ctx = context.WithValue(ctx, deviceContextKey, &device)
	req = req.WithContext(ctx)
	session, _ := s.Store.Get(req, "session-name")
	req = req.WithContext(context.WithValue(req.Context(), testContextKey("session"), session))

	s.handleTriggerOTA(httptest.NewRecorder(), req)

	var otaURL string
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for otaURL == "" {
		msgType, data, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.TextMessage {
			var cmd struct {
				OTAURL string `json:"ota_url"`
			}
			if err := json.Unmarshal(data, &cmd); err == nil && cmd.OTAURL != "" {
				otaURL = cmd.OTAURL
			}
		}
	}
	assert.Contains(t, otaURL, "/static/firmware/releases/v1.7.5/tidbyt-gen1.bin")

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var updated data.Device
		if !assert.NoError(c, s.DB.First(&updated, "id = ?", "testdevice").Error) {
			return
		}
		assert.Empty(c, updated.PendingUpdateURL, "pending URL must be cleared after live delivery so a reboot does not update twice")
	}, 2*time.Second, 50*time.Millisecond)
}

// Even if the broadcaster drops the live DeviceCommandMessage (e.g. subscriber
// buffer full), the active WebSocket loop must reconcile PendingUpdateURL from
// the database on its next reload and deliver it without requiring a reconnect.
func TestWebsockets_PendingOTADeliveredAfterDroppedNotification(t *testing.T) {
	s := newTestServerAPI(t)

	ts := httptest.NewServer(s)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/testdevice/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	// Wait until the write loop is active and streaming (past initial connect).
	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	// Stage pending_update_url directly in DB without delivering a DeviceCommandMessage,
	// simulating Broadcaster.Notify dropping the command due to a full subscriber buffer,
	// then send a generic notification as if an earlier buffered message drained.
	expectedURL := "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin"
	require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("pending_update_url", expectedURL).Error)
	s.Broadcaster.Notify("testdevice", nil)

	var otaURL string
	for otaURL == "" {
		msgType, payload, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.TextMessage {
			var cmd struct {
				OTAURL string `json:"ota_url"`
			}
			if err := json.Unmarshal(payload, &cmd); err == nil && cmd.OTAURL != "" {
				otaURL = cmd.OTAURL
			}
		}
	}
	assert.Equal(t, expectedURL, otaURL)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var updated data.Device
		if !assert.NoError(c, s.DB.First(&updated, "id = ?", "testdevice").Error) {
			return
		}
		assert.Empty(c, updated.PendingUpdateURL)
	}, 2*time.Second, 50*time.Millisecond)
}

// Queuing a generic notification ahead of a staged OTA command must still
// deliver exactly one ota_url message over the live WebSocket (no duplicate).
func TestWebsockets_QueuedNotificationBeforeOTADeliversOnce(t *testing.T) {
	s := newTestServerAPI(t)

	ts := httptest.NewServer(s)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/testdevice/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	expectedURL := "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin"

	// Persist pending_update_url BEFORE queuing any notifications so the first generic
	// notification is guaranteed to see the staged URL on reload and deliver it via
	// reconciliation, followed by the queued OTA DeviceCommandMessage.
	require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("pending_update_url", expectedURL).Error)
	otaPayload, err := json.Marshal(map[string]string{"ota_url": expectedURL})
	require.NoError(t, err)
	sentinelPayload, err := json.Marshal(map[string]bool{"reboot": true})
	require.NoError(t, err)

	s.Broadcaster.Notify("testdevice", nil)
	s.Broadcaster.Notify("testdevice", DeviceCommandMessage{Payload: otaPayload})
	s.Broadcaster.Notify("testdevice", DeviceCommandMessage{Payload: sentinelPayload})

	var otaURLs []string
	sawSentinel := false
	for !sawSentinel {
		msgType, payload, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType != websocket.TextMessage {
			continue
		}
		var cmd struct {
			OTAURL string `json:"ota_url"`
			Reboot bool   `json:"reboot"`
		}
		if err := json.Unmarshal(payload, &cmd); err == nil {
			if cmd.OTAURL != "" {
				otaURLs = append(otaURLs, cmd.OTAURL)
			}
			if cmd.Reboot {
				sawSentinel = true
			}
		}
	}

	assert.Equal(t, []string{expectedURL}, otaURLs, "staged OTA must be delivered exactly once")
}

// If clearing pending_update_url in the DB fails after writing ota_url over a
// live WebSocket, that connection must not resend the same URL on subsequent
// reloads, must retry only the DB clear without closing the socket, and once
// cleared must allow a later re-staging of the same URL to be delivered.
func TestWebsockets_FailedOTAClearDoesNotResendAndRecovers(t *testing.T) {
	s := newTestServerAPI(t)

	ts := httptest.NewServer(s)
	defer ts.Close()

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/testdevice/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	for {
		msgType, _, err := conn.ReadMessage()
		require.NoError(t, err)
		if msgType == websocket.BinaryMessage {
			break
		}
	}

	// Simulate transient DB failure specifically when clearing pending_update_url.
	require.NoError(t, s.DB.Exec(`
		CREATE TRIGGER fail_ota_clear
		BEFORE UPDATE OF pending_update_url ON devices
		WHEN NEW.pending_update_url = ''
		BEGIN
			SELECT RAISE(ABORT, 'simulated db clear failure');
		END;
	`).Error)

	expectedURL := "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin"
	var device data.Device
	require.NoError(t, s.DB.First(&device, "id = ?", "testdevice").Error)

	alreadyPending, err := s.stagePendingOTA(context.Background(), &device, expectedURL)
	require.NoError(t, err)
	require.False(t, alreadyPending)

	// Trigger an extra reload while clear is still failing, then a sentinel command.
	s.Broadcaster.Notify("testdevice", nil)
	sentinel1, err := json.Marshal(map[string]bool{"reboot": true})
	require.NoError(t, err)
	s.Broadcaster.Notify("testdevice", DeviceCommandMessage{Payload: sentinel1})

	readUntilReboot := func() []string {
		var urls []string
		for {
			msgType, payload, err := conn.ReadMessage()
			require.NoError(t, err)
			if msgType != websocket.TextMessage {
				continue
			}
			var cmd struct {
				OTAURL string `json:"ota_url"`
				Reboot bool   `json:"reboot"`
			}
			if err := json.Unmarshal(payload, &cmd); err == nil {
				if cmd.OTAURL != "" {
					urls = append(urls, cmd.OTAURL)
				}
				if cmd.Reboot {
					return urls
				}
			}
		}
	}

	// Even though DB clear failed, ota_url must be written only once and the socket stays open.
	assert.Equal(t, []string{expectedURL}, readUntilReboot())

	var stored data.Device
	require.NoError(t, s.DB.First(&stored, "id = ?", "testdevice").Error)
	assert.Equal(t, expectedURL, stored.PendingUpdateURL)

	// Restore DB clears; next reload must clear DB without resending ota_url.
	require.NoError(t, s.DB.Exec(`DROP TRIGGER fail_ota_clear`).Error)
	s.Broadcaster.Notify("testdevice", nil)
	s.Broadcaster.Notify("testdevice", DeviceCommandMessage{Payload: sentinel1})
	assert.Empty(t, readUntilReboot(), "recovery clear must not resend ota_url")

	require.NoError(t, s.DB.First(&stored, "id = ?", "testdevice").Error)
	assert.Empty(t, stored.PendingUpdateURL)

	// Re-staging the same URL after successful clear must be delivered once.
	alreadyPending, err = s.stagePendingOTA(context.Background(), &stored, expectedURL)
	require.NoError(t, err)
	require.False(t, alreadyPending)
	s.Broadcaster.Notify("testdevice", DeviceCommandMessage{Payload: sentinel1})
	assert.Equal(t, []string{expectedURL}, readUntilReboot())
}

// If storage replaces pending_update_url U with V between the WebSocket write of U
// and the conditional DB clear, U must still be written only once on this connection
// (reconciliation must not resend stale in-memory U).
func TestWebsockets_ReplacedPendingURLBetweenWriteAndClearWritesOriginalOnce(t *testing.T) {
	s := newTestServerAPI(t)

	urlU := "http://192.168.1.10:8000/static/firmware/releases/v1.7.4/tidbyt-gen1.bin"
	urlV := "http://192.168.1.10:8000/static/firmware/releases/v1.7.5/tidbyt-gen1.bin"

	// Simulate in-memory device reloaded with U while storage was concurrently
	// overwritten with V before clearPendingOTAIfMatching runs.
	var device data.Device
	require.NoError(t, s.DB.First(&device, "id = ?", "testdevice").Error)
	device.PendingUpdateURL = urlU
	require.NoError(t, s.DB.Model(&data.Device{}).Where("id = ?", "testdevice").Update("pending_update_url", urlV).Error)

	// Call writeWSDeviceCommand with stale in-memory device.PendingUpdateURL == urlU
	// (matching what wsWriteLoop has after reload + concurrent overwrite in DB to urlV),
	// then run sendPendingOTAIfPresent on the same connection.
	var tracker wsOTATracker
	payloadU, err := json.Marshal(map[string]string{"ota_url": urlU})
	require.NoError(t, err)

	// Use a dedicated server/client WS pair to inspect exact frames written by writeWSDeviceCommand + sendPendingOTAIfPresent.
	receivedCh := make(chan []string, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvConn, err := s.Upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = srvConn.Close() }()

		_ = s.writeWSDeviceCommand(r.Context(), srvConn, &device, payloadU, &tracker)
		_ = s.sendPendingOTAIfPresent(r.Context(), srvConn, &device, &tracker)
		_ = srvConn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}))
	defer wsSrv.Close()

	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	require.NoError(t, err)
	defer func() { _ = clientConn.Close() }()
	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(5*time.Second)))

	go func() {
		var urls []string
		for {
			msgType, payload, err := clientConn.ReadMessage()
			if err != nil {
				receivedCh <- urls
				return
			}
			if msgType == websocket.TextMessage {
				var cmd struct {
					OTAURL string `json:"ota_url"`
				}
				if err := json.Unmarshal(payload, &cmd); err == nil && cmd.OTAURL != "" {
					urls = append(urls, cmd.OTAURL)
				}
			}
		}
	}()

	got := <-receivedCh
	uCount := 0
	for _, u := range got {
		if u == urlU {
			uCount++
		}
	}
	assert.Equal(t, 1, uCount, "original URL U must be written exactly once, got: %v", got)
	assert.Equal(t, []string{urlU, urlV}, got, "should deliver U once and then V once")
}
