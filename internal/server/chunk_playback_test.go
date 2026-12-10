package server

import (
	"context"
	"testing"

	"tronbyt-server/internal/chunker"
	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReplaceChunkPlayback_PollOverlappingPush verifies that a poll that read the sequence
// before a push armed a new one can't advance, end or replace the push's sequence.
func TestReplaceChunkPlayback_PollOverlappingPush(t *testing.T) {
	cases := map[string]struct {
		iname string
		index int
	}{
		"advance": {iname: "old", index: 2},
		"end":     {iname: "", index: 0},
		"replace": {iname: "rotated", index: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestServerAPI(t)
			s.armChunkPlayback("device", "old", 1)
			seen := s.currentChunkPlayback("device")

			s.armChunkPlayback("device", "pushed", 0)
			_, ok := s.replaceChunkPlayback("device", seen, tc.iname, tc.index)

			assert.False(t, ok)
			playback := s.currentChunkPlayback("device")
			assert.Equal(t, "pushed", playback.iname)
			assert.Equal(t, 0, playback.index, "the pushed sequence must still start at chunk 0")
		})
	}
}

// TestReplaceChunkPlayback_CurrentPoll verifies that a poll whose read is still current
// advances the sequence, and that each change gets a new generation.
func TestReplaceChunkPlayback_CurrentPoll(t *testing.T) {
	s := newTestServerAPI(t)
	s.armChunkPlayback("device", "app", 1)
	seen := s.currentChunkPlayback("device")

	next, ok := s.replaceChunkPlayback("device", seen, "app", 2)

	assert.True(t, ok)
	assert.Equal(t, chunkPlayback{iname: "app", index: 2, generation: seen.generation + 1}, next)
	_, ok = s.replaceChunkPlayback("device", seen, "app", 3)
	assert.False(t, ok, "a second poll with the same read must not advance again")
}

// TestGetNextAppImageHTTP_OversizedChunkStartsNextSequence verifies that when a playing
// chunk exceeds the device's buffer, the poll ends that sequence and still starts the
// sequence of the app rotation serves next.
func TestGetNextAppImageHTTP_OversizedChunkStartsNextSequence(t *testing.T) {
	s := newTestServerAPI(t)
	ctx := context.Background()
	s.Config.MaxChunkSizeESP = 100

	appPath := "pushed:anim"
	app := &data.App{DeviceID: "chunkdevice", Iname: "anim", Name: "anim", Enabled: true, Pushed: true, Path: &appPath}
	device := &data.Device{ID: "chunkdevice", Username: "testuser", Brightness: 50, DefaultInterval: 15, Apps: []*data.App{app}}
	oversized := make([]byte, 200)
	chunks := []chunker.RenderChunk{{WebPBytes: dummyChunkWebP1, DurationMs: 1000}, {WebPBytes: oversized, DurationMs: 1000}, {WebPBytes: dummyChunkWebP2, DurationMs: 1000}}
	require.NoError(t, s.saveAppChunks(device.ID, app, chunks))
	s.armChunkPlayback(device.ID, app.Iname, 1)

	served, servedApp, _, err := s.GetNextAppImageHTTP(ctx, device, nil, "")
	require.NoError(t, err)
	require.NotNil(t, servedApp)
	assert.Equal(t, dummyChunkWebP1, served, "rotation must serve the app's first chunk again")
	playback := s.currentChunkPlayback(device.ID)
	assert.Equal(t, app.Iname, playback.iname, "the served app's sequence must be started")
	assert.Equal(t, 1, playback.index)
}
