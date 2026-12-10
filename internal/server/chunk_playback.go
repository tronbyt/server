package server

// chunkPlayback is the chunk sequence a device plays over HTTP polling.
type chunkPlayback struct {
	// iname is the installation being played; empty when no sequence is playing.
	iname string
	// index is the next chunk to serve.
	index int
	// generation changes whenever the sequence is armed, advanced or ended, so a poll can
	// tell whether the sequence it read is still the current one.
	generation uint64
}

// currentChunkPlayback returns the device's chunk playback, including its generation when
// no sequence is playing.
func (s *Server) currentChunkPlayback(deviceID string) chunkPlayback {
	s.deviceChunkMu.Lock()
	defer s.deviceChunkMu.Unlock()
	return s.deviceChunkPlayback[deviceID]
}

// setChunkPlaybackLocked replaces the device's sequence with iname at index (none when
// iname is empty) under a new generation. deviceChunkMu must be held.
func (s *Server) setChunkPlaybackLocked(deviceID, iname string, index int) {
	playback := s.deviceChunkPlayback[deviceID]
	s.deviceChunkPlayback[deviceID] = chunkPlayback{iname: iname, index: index, generation: playback.generation + 1}
}

// armChunkPlayback starts playing iname's chunks from index on the device's next polls.
func (s *Server) armChunkPlayback(deviceID, iname string, index int) {
	s.deviceChunkMu.Lock()
	defer s.deviceChunkMu.Unlock()
	s.setChunkPlaybackLocked(deviceID, iname, index)
}

// endChunkPlaybackOf ends the device's sequence if it plays iname.
func (s *Server) endChunkPlaybackOf(deviceID, iname string) {
	s.deviceChunkMu.Lock()
	defer s.deviceChunkMu.Unlock()
	if s.deviceChunkPlayback[deviceID].iname == iname {
		s.setChunkPlaybackLocked(deviceID, "", 0)
	}
}

// endStartedChunkPlayback ends the device's sequence unless it was armed by a push and
// hasn't served a chunk yet (index 0), so it still plays after queued images.
func (s *Server) endStartedChunkPlayback(deviceID string) {
	s.deviceChunkMu.Lock()
	defer s.deviceChunkMu.Unlock()
	if playback := s.deviceChunkPlayback[deviceID]; playback.iname != "" && playback.index != 0 {
		s.setChunkPlaybackLocked(deviceID, "", 0)
	}
}

// replaceChunkPlayback sets the device's sequence to iname at index (none when iname is
// empty) only if it is still the one a poll read as seen, so a poll that overlapped a
// push can't advance, end or replace the sequence the push armed. It returns the new
// playback and whether it was set.
func (s *Server) replaceChunkPlayback(deviceID string, seen chunkPlayback, iname string, index int) (chunkPlayback, bool) {
	s.deviceChunkMu.Lock()
	defer s.deviceChunkMu.Unlock()
	if s.deviceChunkPlayback[deviceID].generation != seen.generation {
		return seen, false
	}
	s.setChunkPlaybackLocked(deviceID, iname, index)
	return s.deviceChunkPlayback[deviceID], true
}
