package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
