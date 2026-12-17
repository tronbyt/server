package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tronbyt-server/internal/chunker"
	"tronbyt-server/internal/data"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// connectPreviewDevice creates device and opens its WebSocket, returning it once the device
// has received its first image.
func connectPreviewDevice(t *testing.T, s *Server, device data.Device) *websocket.Conn {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, gorm.G[data.User](s.DB).Create(ctx, &data.User{Username: device.Username}))
	require.NoError(t, gorm.G[data.Device](s.DB).Create(ctx, &device))

	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/"+device.ID+"/ws", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	readNextBinary(t, conn, 5*time.Second)
	return conn
}

// readNextBinary returns the next image the device receives within timeout.
func readNextBinary(t *testing.T, conn *websocket.Conn, timeout time.Duration) []byte {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(timeout)))
	for {
		messageType, message, err := conn.ReadMessage()
		require.NoError(t, err, "the device must receive another image")
		if messageType == websocket.BinaryMessage {
			return message
		}
	}
}

// TestPreviewWait_LegacyAckKeepsTimer verifies that a counter ACK from legacy firmware doesn't
// end a preview chunk's duration timer, which alone ends its wait, so rotation goes on after it.
func TestPreviewWait_LegacyAckKeepsTimer(t *testing.T) {
	s := newTestServerAPI(t)
	device := data.Device{ID: "legacy_dev", Username: "legacy_user", APIKey: "legacykey", Brightness: 50, DefaultInterval: 1}
	conn := connectPreviewDevice(t, s, device)

	preview := []chunker.RenderChunk{{WebPBytes: dummyChunkWebP2, DurationMs: 200}}
	s.Broadcaster.Notify(device.ID, DevicePreviewMessage{Chunks: preview})
	require.Equal(t, dummyChunkWebP2, readNextBinary(t, conn, 5*time.Second))
	require.NoError(t, conn.WriteJSON(map[string]int{"counter": 1}))

	readNextBinary(t, conn, 3*time.Second)
}

// TestPreviewWait_SendsVolume verifies that a volume change during a preview reaches the device
// without waiting for the preview to end.
func TestPreviewWait_SendsVolume(t *testing.T) {
	s := newTestServerAPI(t)
	ctx := context.Background()
	device := data.Device{
		ID: "speaker_dev", Username: "speaker_user", APIKey: "speakerkey", Type: data.DeviceTidbytGen2,
		Brightness: 50, Volume: 50, DefaultInterval: 1,
	}
	conn := connectPreviewDevice(t, s, device)

	preview := []chunker.RenderChunk{{WebPBytes: dummyChunkWebP2, DurationMs: 10000}}
	s.Broadcaster.Notify(device.ID, DevicePreviewMessage{Chunks: preview})
	require.Equal(t, dummyChunkWebP2, readNextBinary(t, conn, 5*time.Second))
	_, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "volume", 30)
	require.NoError(t, err)
	s.Broadcaster.Notify(device.ID, nil)

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	for {
		messageType, message, err := conn.ReadMessage()
		require.NoError(t, err, "the device must receive the new volume during the preview")
		require.NotEqual(t, websocket.BinaryMessage, messageType, "the preview must not end before the new volume")
		var settings map[string]any
		if json.Unmarshal(message, &settings) == nil && settings["volume"] != nil {
			assert.InDelta(t, 30, settings["volume"], 0)
			return
		}
	}
}

// TestPreviewWait_SkipsOversizedChunk verifies that a preview chunk larger than the device's
// buffer, such as a single-frame image that can't be split, isn't sent to the device.
func TestPreviewWait_SkipsOversizedChunk(t *testing.T) {
	s := newTestServerAPI(t)
	device := data.Device{
		ID: "small_dev", Username: "small_user", APIKey: "smallkey", Type: data.DevicePixoticker,
		Brightness: 50, DefaultInterval: 1,
	}
	conn := connectPreviewDevice(t, s, device)

	oversized := append(append([]byte{}, dummyChunkWebP1...), make([]byte, s.GetMaxChunkSizeForDevice(&device))...)
	preview := []chunker.RenderChunk{{WebPBytes: oversized, DurationMs: 10000}}
	s.Broadcaster.Notify(device.ID, DevicePreviewMessage{Chunks: preview})

	assert.NotEqual(t, oversized, readNextBinary(t, conn, 5*time.Second), "an oversized chunk must be skipped")
}
