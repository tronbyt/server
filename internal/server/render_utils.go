package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"tronbyt-server/internal/chunker"
	"tronbyt-server/internal/data"
	"tronbyt-server/internal/providers"
	"tronbyt-server/internal/renderer"
	"tronbyt-server/web"

	"github.com/tronbyt/pixlet/server/loader"
	"gorm.io/gorm"
)

// maxSoundRequestIDLength caps the render.Root(sound_id) value an app can store.
const maxSoundRequestIDLength = 256

// validSoundRequestID returns the trimmed sound_id an app asked for, or "" if
// it contains control characters (checked before trimming), or is empty or
// too long.
func validSoundRequestID(id string) string {
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	id = strings.TrimSpace(id)
	if id == "" || len(id) > maxSoundRequestIDLength {
		return ""
	}
	return id
}

// rememberSoundRequest records id as the last render.Root(sound_id) handled
// for app, so later renders returning the same ID don't play it.
func (s *Server) rememberSoundRequest(ctx context.Context, app *data.App, id string) {
	app.LastSoundRequestID = id
	if _, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).Update(ctx, "last_sound_request_id", id); err != nil {
		slog.Debug("Failed to update last_sound_request_id in DB", "app", app.ID, "error", err)
	}
}

// RenderApp consolidates the logic for rendering an app for a device.
// It handles config overrides, timezone/locale injection, dwell time, and filters.
func (s *Server) RenderApp(ctx context.Context, device *data.Device, app *data.App, src *appSource, configOverrides map[string]any) ([]byte, []string, error) {
	return s.renderAppWithResult(ctx, device, app, src, configOverrides, nil)
}

// renderAppWithResult is RenderApp that also reports what the app returned
// besides the image (for example a requested sound) when result is not nil.
func (s *Server) renderAppWithResult(ctx context.Context, device *data.Device, app *data.App, src *appSource, configOverrides map[string]any, result *loader.RenderResult) ([]byte, []string, error) {
	// Config
	var config map[string]any
	switch {
	case configOverrides != nil:
		config = maps.Clone(configOverrides)
	case app != nil && app.Config != nil:
		config = maps.Clone(app.Config)
	default:
		config = make(map[string]any)
	}

	// OAuth access tokens live outside App.Config and are added per render.
	if app != nil && app.ID != 0 {
		s.injectOAuthTokens(ctx, app, config)
	}

	// Timezone & Locale
	var deviceTimezone string
	var locale *string
	supports2x := false
	width, height := data.DefaultCanvasWidth, data.DefaultCanvasHeight

	if device != nil {
		deviceTimezone = device.GetTimezone()
		// The legacy "$tz" config variable should eventually be removed.
		// The system apps already use `time.tz()`, but users' custom apps might not.
		config["$tz"] = deviceTimezone
		locale = device.Locale
		supports2x = device.Type.Supports2x()
		width, height = device.Type.CanvasSize()
	}

	// Dwell Time
	var appInterval int
	if device != nil {
		appInterval = device.GetEffectiveDwellTime(app)
	} else {
		appInterval = 15 // Default fallback if no device context
	}

	// Filters
	var filters []string
	if device != nil {
		filters = s.getEffectiveFilters(device, app)
	}

	// App-level rendering overrides are optional when rendering previews.
	var showFullAnimation *bool
	if app != nil {
		showFullAnimation = app.ShowFullAnimation
	}

	// 2. Static WebP App
	if src.IsWebP() {
		content, err := src.ReadFile()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read static webp app: %w", err)
		}
		return content, nil, nil
	}

	return renderer.Render(
		ctx,
		src.Root,
		src.Name,
		config,
		width, height,
		time.Duration(appInterval)*time.Second,
		30*time.Second,
		true,
		supports2x,
		&deviceTimezone,
		locale,
		filters,
		showFullAnimation,
		s.hostInfo(device),
		result,
	)
}

// renderAppAtPath renders a preview of the app at a trusted filesystem path, such as a fresh upload.
func (s *Server) renderAppAtPath(ctx context.Context, device *data.Device, p string) ([]byte, []string, error) {
	src, err := openAppSourcePath(p)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = src.Close() }()
	return s.RenderApp(ctx, device, nil, src, nil)
}

// readAppSource reads a static app file from a stored app path owned by owner.
func (s *Server) readAppSource(owner, appPath string) ([]byte, error) {
	src, err := s.openAppSource(owner, appPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = src.Close() }()
	return src.ReadFile()
}

// renderInstalledApp renders an app installed on device from its stored path.
// When result is not nil, it is filled in with what the app returned besides
// the image, such as a requested sound.
func (s *Server) renderInstalledApp(ctx context.Context, device *data.Device, app *data.App, result *loader.RenderResult) ([]byte, []string, error) {
	src, err := s.openAppSource(device.Username, *app.Path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = src.Close() }()
	return s.renderAppWithResult(ctx, device, app, src, nil, result)
}

// possiblyRender executes background rendering for an app if its interval has elapsed or content has changed.
func (s *Server) possiblyRender(ctx context.Context, app *data.App, device *data.Device, user *data.User) bool {
	// 1. Pushed App (Pre-rendered)
	if app.Pushed {
		s.rechunkOversized(device, app)
		if app.AutoPin {
			s.handleAutoPin(ctx, app, device, user, true)
		}
		return true
	}

	if app.Path == nil || *app.Path == "" {
		return false
	}

	appBasename := appImageBase(app)

	// External Provider App (e.g. Screeny, Awtrix)
	if s.isExternalAppPath(*app.Path) {
		if _, _, ok := s.parseExternalAppPath(*app.Path); ok {
			return s.renderExternalApp(ctx, app, device, user, false)
		}
		slog.Warn("External app provider unavailable for path", "path", *app.Path)
		return false
	}

	if _, _, err := splitAppPath(device.Username, *app.Path); err != nil {
		slog.Error("Invalid app path", "path", *app.Path, "device", device.ID, "error", err)
		return false
	}
	webpRoot, err := s.openDeviceImageRoot(device.ID)
	if err != nil {
		slog.Error("Failed to open device webp directory for rendering", "device_id", device.ID, "error", err)
		return false
	}
	defer func() { _ = webpRoot.Close() }()
	webpName := appWebpName(app)

	// 2. Static WebP App
	if strings.HasSuffix(strings.ToLower(*app.Path), ".webp") {
		if _, err := webpRoot.Stat(webpName); errors.Is(err, fs.ErrNotExist) {
			// Copy or chunk from source
			if b, err := s.readAppSource(device.Username, *app.Path); err == nil {
				maxChunkSize := s.GetMaxChunkSizeForDevice(device)
				if device != nil && maxChunkSize > 0 && len(b) > maxChunkSize {
					maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
					dwellSecs := device.GetEffectiveDwellTime(app)
					chunks, chunkErr := chunker.SplitWebPBytesIntoChunks(b, maxChunkSize, maxChunkDurationMs, dwellSecs*1000)
					if chunkErr == nil && len(chunks) > 1 {
						if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
							slog.Error("Failed to save static webp chunks", "app", appBasename, "error", err)
						}
						return true
					}
				}
				if err := webpRoot.WriteFile(webpName, b, 0644); err != nil {
					slog.Error("Failed to write static webp file", "src", *app.Path, "dst", webpName, "error", err)
					return false
				}
			} else {
				slog.Warn("Source WebP not found", "path", *app.Path, "error", err)
				return false
			}
		}
		s.rechunkOversized(device, app)
		return true // Exists
	}

	// 3. Starlark App - Check Interval
	now := time.Now()
	forceRender := s.filtersChangedSinceLastRender(device, app)
	uinterval := app.UInterval
	if uinterval < 0 {
		uinterval = 10
	}
	// uinterval is minutes. When uinterval == 0 (e.g. clock apps), it re-renders every rotation.
	// Allow a 5-second grace window to absorb rotation timer jitter for 1-minute apps.
	uintervalDuration := time.Duration(uinterval) * time.Minute
	if uintervalDuration >= 10*time.Second {
		uintervalDuration -= 5 * time.Second
	}
	if forceRender || uinterval == 0 || time.Since(app.LastRender) >= uintervalDuration {
		slog.Info("Rendering app", "app", appBasename)

		startTime := time.Now()
		var renderResult loader.RenderResult
		imgBytes, messages, err := s.renderInstalledApp(ctx, device, app, &renderResult)
		renderDur := time.Since(startTime)

		for _, msg := range messages {
			slog.Debug("Render message", "app", appBasename, "message", msg)
		}

		empty := len(imgBytes) == 0
		success := err == nil && !empty

		s.metrics.renderDuration.Observe(renderDur.Seconds())
		switch {
		case err != nil:
			s.metrics.renderTotal.WithLabelValues("error").Inc()
			slog.Error("Error rendering app", "app", appBasename, "error", err)
		case empty:
			s.metrics.renderTotal.WithLabelValues("empty").Inc()
			slog.Debug("No output from app", "app", appBasename)
		default:
			s.metrics.renderTotal.WithLabelValues("success").Inc()
		}

		// Update App State in DB - This is our atomic check-and-update.
		// If the app was deleted while we were rendering, RowsAffected will be 0.
		appUpdates := data.App{
			LastRender:      now,
			LastRenderDur:   renderDur,
			EmptyLastRender: !success,
			RenderMessages:  data.StringSlice(messages),
		}

		q := gorm.G[data.App](s.DB).Where("id = ?", app.ID)
		var newHash string
		if success {
			newHash = fmt.Sprintf("%x", sha256.Sum256(imgBytes))
			appUpdates.LastRenderHash = newHash
			appUpdates.LastSuccessfulRender = &now
			q = q.Select("LastRender", "LastRenderDur", "EmptyLastRender", "RenderMessages", "LastSuccessfulRender", "LastRenderHash")
		} else {
			q = q.Select("LastRender", "LastRenderDur", "EmptyLastRender", "RenderMessages")
		}

		rowsAffected, err := q.Updates(ctx, appUpdates)
		if err != nil {
			slog.Error("Failed to update app state in DB", "app", appBasename, "error", err)
			return false
		}

		if rowsAffected == 0 {
			slog.Info("App no longer exists in DB, aborting", "app", appBasename)
			return false
		}

		if success {
			// Save WebP / Chunks:
			// If device has a hardware chunk size budget and the animation exceeds it,
			// automatically partition the WebP animation into sequential chunks.
			maxChunkSize := s.GetMaxChunkSizeForDevice(device)
			if device != nil && maxChunkSize > 0 && len(imgBytes) > maxChunkSize {
				maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
				dwellSecs := device.GetEffectiveDwellTime(app)
				targetDurationMs := dwellSecs * 1000
				if app != nil && app.ShowFullAnimation != nil && *app.ShowFullAnimation {
					targetDurationMs = 0
				}

				chunks, chunkErr := chunker.SplitWebPBytesIntoChunks(imgBytes, maxChunkSize, maxChunkDurationMs, targetDurationMs)
				if chunkErr == nil && len(chunks) > 1 {
					slog.Info("Partitioned oversized Starlark animation into chunks",
						"app", appBasename,
						"device", device.ID,
						"original_bytes", len(imgBytes),
						"chunks", len(chunks),
						"max_chunk_size", maxChunkSize,
					)
					if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
						slog.Error("Failed to save Starlark app chunks", "app", appBasename, "error", err)
					}
				} else {
					if chunkErr != nil {
						slog.Warn("Failed to split oversized Starlark animation into chunks", "app", appBasename, "error", chunkErr)
					}
					s.cleanupAppChunks(device.ID, app)
					if err := webpRoot.WriteFile(webpName, imgBytes, 0644); err != nil {
						slog.Error("Failed to write webp", "name", webpName, "error", err)
					}
				}
			} else {
				if device != nil {
					s.cleanupAppChunks(device.ID, app)
				}
				if err := webpRoot.WriteFile(webpName, imgBytes, 0644); err != nil {
					slog.Error("Failed to write webp", "name", webpName, "error", err)
				}
			}

			// Trigger notification sound if configured and opted in
			if app.NotificationSound != nil && *app.NotificationSound != "" && *app.NotificationSound != "none" && device != nil && device.GetAudioCapability() != data.AudioCapNone {
				contentChanged := (app.LastRenderHash != newHash)
				shouldPlay := false
				soundRequestID := ""
				switch app.NotificationSoundTrigger {
				case "on_change":
					shouldPlay = contentChanged
				case "app_request":
					// Play once per new render.Root(sound_id) value. The app keeps
					// returning the same ID on later renders without repeat sounds.
					soundRequestID = validSoundRequestID(renderResult.SoundID)
					shouldPlay = soundRequestID != "" && soundRequestID != app.LastSoundRequestID
					if shouldPlay && device.IsMuted() {
						// Muted: drop the request rather than hold it back (even
						// during the cooldown), so it can't play after unmuting.
						s.rememberSoundRequest(ctx, app, soundRequestID)
						shouldPlay = false
					}
				}

				// Debounce: Enforce 30-second cooldown to prevent sound spam from animated apps
				if shouldPlay && app.LastSoundAt != nil && now.Sub(*app.LastSoundAt) < 30*time.Second {
					slog.Debug("Suppressing sound notification due to cooldown", "device", device.ID, "app", appBasename, "cooldown", 30*time.Second)
					shouldPlay = false
				}

				if shouldPlay {
					baseURL := s.GetDeviceBaseURL(device)
					if err := s.TriggerDeviceSound(ctx, device, *app.NotificationSound, baseURL); err != nil {
						slog.Error("Failed to trigger device sound on render", "device", device.ID, "app", appBasename, "error", err)
					} else {
						app.LastSoundAt = &now
						if _, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).Update(ctx, "last_sound_at", now); err != nil {
							slog.Debug("Failed to update last_sound_at in DB", "app", app.ID, "error", err)
						}
						if soundRequestID != "" {
							s.rememberSoundRequest(ctx, app, soundRequestID)
						}
					}
				}
			}
		}

		// Update in-memory object (passed pointer)
		app.LastRender = now
		if success {
			app.LastSuccessfulRender = &now
			app.LastRenderHash = newHash
		}
		app.LastRenderDur = renderDur
		app.EmptyLastRender = !success
		app.RenderMessages = messages

		// Handle Autopin
		if app.AutoPin {
			s.handleAutoPin(ctx, app, device, user, success)
		}
		return success
	}

	// Not time to render yet, but the device's chunk size limit may have shrunk since the last render
	s.rechunkOversized(device, app)
	return true
}

// rechunkOversized splits an app's stored image again when it was stored for a larger chunk
// size limit than the device has now. An image that can't be split is left as it is, and
// rotation shows the default image instead.
func (s *Server) rechunkOversized(device *data.Device, app *data.App) {
	if device == nil {
		return
	}
	maxChunkSize := s.GetMaxChunkSizeForDevice(device)
	stored := s.getAppChunks(device.ID, app)
	if maxChunkSize <= 0 || !slices.ContainsFunc(stored, func(c chunker.RenderChunk) bool { return len(c.WebPBytes) > maxChunkSize }) {
		return
	}

	// A single image is the original. For a chunked one, the original is in the full preview file.
	original := stored[0].WebPBytes
	if len(stored) > 1 {
		var err error
		if original, err = s.readDeviceImage(device.ID, appFullWebpName(app)); err != nil {
			slog.Warn("Cannot split app image for a smaller chunk size", "device", device.ID, "app", app.Iname, "error", err)
			return
		}
	}

	targetDurationMs := device.GetEffectiveDwellTime(app) * 1000
	if app.ShowFullAnimation != nil && *app.ShowFullAnimation {
		targetDurationMs = 0
	}
	chunks, err := chunker.SplitWebPBytesIntoChunks(original, maxChunkSize, s.GetMaxChunkDurationForDevice(device), targetDurationMs)
	if err != nil {
		slog.Warn("Failed to split app image for a smaller chunk size", "device", device.ID, "app", app.Iname, "error", err)
		return
	}
	if len(chunks) <= 1 {
		return
	}
	if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
		slog.Error("Failed to save app chunks", "device", device.ID, "app", app.Iname, "error", err)
		return
	}
	slog.Info("Split app image for a smaller chunk size", "device", device.ID, "app", app.Iname, "chunks", len(chunks), "max", maxChunkSize)
}

// renderExternalApp delegates rendering of third-party external apps to their registered provider adapter.
func (s *Server) renderExternalApp(ctx context.Context, app *data.App, device *data.Device, user *data.User, forceRender bool) bool {
	provider, appID, ok := s.parseExternalAppPath(*app.Path)
	if !ok {
		return false
	}

	appBasename := appImageBase(app)
	var deviceID string
	if device != nil {
		deviceID = device.ID
	}
	appKey := fmt.Sprintf("%s:%s", deviceID, app.Iname)

	hasCachedChunks := len(s.getAppChunks(deviceID, app)) > 0

	s.inFlightRendersMu.Lock()
	if s.inFlightRenders == nil {
		s.inFlightRenders = make(map[string]chan struct{})
	}
	if s.renderPending == nil {
		s.renderPending = make(map[string]bool)
	}

	if waitCh, inFlight := s.inFlightRenders[appKey]; inFlight {
		s.inFlightRendersMu.Unlock()
		if hasCachedChunks {
			slog.Debug("Render already in flight for external app; serving cached chunks without blocking", "app", appBasename)
			return true
		}
		slog.Debug("Render already in flight for external app, waiting for completion", "app", appBasename)
		select {
		case <-waitCh:
		case <-ctx.Done():
		}
		return len(s.getAppChunks(deviceID, app)) > 0
	}

	effectiveForce := forceRender || s.filtersChangedSinceLastRender(device, app) || app.LastRender.IsZero()
	dwellSecs := 15
	if device != nil {
		dwellSecs = device.GetEffectiveDwellTime(app)
	}
	if dwellSecs <= 0 {
		dwellSecs = 15
	}

	// Refresh cadence:
	// External apps (e.g. Screeny, Awtrix) respect the configured render interval (app.UInterval in minutes).
	// A value of 0 means render on every rotation cycle (e.g. clocks or live simulations).
	// Negative values default to 10 minutes.
	uinterval := app.UInterval
	if uinterval < 0 {
		uinterval = 10
	}
	uintervalDuration := time.Duration(uinterval) * time.Minute
	if uintervalDuration >= 10*time.Second {
		uintervalDuration -= 5 * time.Second
	}
	renderExpired := !hasCachedChunks || uinterval == 0 || time.Since(app.LastRender) >= uintervalDuration

	maxChunkSize := s.GetMaxChunkSizeForDevice(device)
	needsRechunk := false
	if maxChunkSize > 0 && device != nil {
		if webpRoot, err := s.openDeviceImageRoot(device.ID); err == nil {
			fi, err := webpRoot.Stat(appWebpName(app))
			_ = webpRoot.Close()
			if err == nil && fi.Size() > int64(maxChunkSize) {
				needsRechunk = true
				slog.Info("Cached external app primary image exceeds device max chunk size; forcing re-render",
					"app", appBasename, "size", fi.Size(), "max", maxChunkSize)
			}
		}
		if !needsRechunk {
			for _, ch := range s.getAppChunks(device.ID, app) {
				if len(ch.WebPBytes) > maxChunkSize {
					needsRechunk = true
					slog.Info("Cached external app chunk exceeds device max chunk size; forcing re-render",
						"app", appBasename, "chunk_size", len(ch.WebPBytes), "max", maxChunkSize)
					break
				}
			}
		}
	}

	if !effectiveForce && !needsRechunk && !renderExpired {
		s.inFlightRendersMu.Unlock()
		return true // Cached chunks are still valid and within interval
	}

	// If cached chunks already exist and we aren't explicitly forcing a fresh render
	// (or rechunking for size limit), perform the interval refresh asynchronously in the background.
	// This avoids stalling the device's WebSocket rotation loop for 30-60+ seconds while capturing frames.
	if hasCachedChunks && !effectiveForce && !needsRechunk {
		s.inFlightRendersMu.Unlock()
		appCopy := *app
		var devCopy *data.Device
		if device != nil {
			d := *device
			devCopy = &d
		}
		var userCopy *data.User
		if user != nil {
			u := *user
			userCopy = &u
		}
		s.backgroundRenders.Go(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s.renderExternalApp(bgCtx, &appCopy, devCopy, userCopy, true)
		})
		return true
	}

	doneCh := make(chan struct{})
	s.inFlightRenders[appKey] = doneCh
	s.inFlightRendersMu.Unlock()
	defer func() {
		s.inFlightRendersMu.Lock()
		delete(s.inFlightRenders, appKey)
		close(doneCh)
		isPending := s.renderPending[appKey]
		delete(s.renderPending, appKey)
		s.inFlightRendersMu.Unlock()

		if isPending {
			s.backgroundRenders.Go(func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				if latestApp, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).First(bgCtx); err == nil {
					s.possiblyRender(bgCtx, &latestApp, device, user)
				}
			})
		}
	}()

	slog.Info("Rendering external app", "provider", provider.Name(), "app", appBasename)
	startTime := time.Now()

	width, height := data.DefaultCanvasWidth, data.DefaultCanvasHeight
	if device != nil {
		width, height = device.Type.CanvasSize()
		if device.Type.Supports2x() {
			width *= 2
			height *= 2
		}
	}

	maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
	renderDurationMs := min(max(dwellSecs*1000, 5000), 60000)

	req := providers.RenderRequest{
		AppID:              appID,
		Width:              width,
		Height:             height,
		FPS:                s.getExternalProviderFPS(provider),
		DurationMs:         renderDurationMs,
		MaxChunkSize:       maxChunkSize,
		MaxChunkDurationMs: maxChunkDurationMs,
		Timezone:           device.GetTimezone(),
		Config:             app.Config,
	}

	chunks, err := provider.RenderAppChunks(ctx, req)
	renderDur := time.Since(startTime)
	completedAt := time.Now()
	s.metrics.renderDuration.Observe(renderDur.Seconds())

	if err != nil || len(chunks) == 0 {
		s.metrics.renderTotal.WithLabelValues("error").Inc()
		slog.Error("Error rendering external app", "provider", provider.Name(), "app", appBasename, "error", err)

		// Update in-memory timestamps so erroring apps don't hammer the provider in a tight loop
		app.LastRender = completedAt
		app.LastRenderDur = renderDur
		app.EmptyLastRender = true

		// Graceful fallback: check if we have previously cached chunks that fit within maxChunkSize
		if existing := s.getAppChunks(deviceID, app); len(existing) > 0 && (maxChunkSize <= 0 || len(existing[0].WebPBytes) <= maxChunkSize) {
			slog.Warn("Reusing previously cached chunk(s) for unreachable external app", "app", appBasename)
			return true
		}

		// Record failed render in DB
		appUpdates := data.App{
			LastRender:      completedAt,
			LastRenderDur:   renderDur,
			EmptyLastRender: true,
		}
		_, _ = gorm.G[data.App](s.DB).Where("id = ?", app.ID).
			Select("LastRender", "LastRenderDur", "EmptyLastRender").
			Updates(ctx, appUpdates)
		return false
	}

	s.metrics.renderTotal.WithLabelValues("success").Inc()

	// Save chunks to disk and cache
	if err := s.saveAppChunks(deviceID, app, chunks); err != nil {
		slog.Error("Failed to save external app chunks", "app", appBasename, "error", err)
	}

	// Atomic DB update
	appUpdates := data.App{
		LastRender:           completedAt,
		LastSuccessfulRender: &completedAt,
		LastRenderDur:        renderDur,
		EmptyLastRender:      false,
	}
	rowsAffected, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).
		Select("LastRender", "LastSuccessfulRender", "LastRenderDur", "EmptyLastRender").
		Updates(ctx, appUpdates)
	if err != nil {
		slog.Error("Failed to update app state in DB", "app", appBasename, "error", err)
	} else if rowsAffected == 0 {
		slog.Info("App no longer exists in DB, aborting", "app", appBasename)
		return false
	}

	app.LastRender = completedAt
	app.LastSuccessfulRender = &completedAt
	app.LastRenderDur = renderDur
	app.EmptyLastRender = false

	if app.AutoPin {
		s.handleAutoPin(ctx, app, device, user, true)
	}
	return true
}

func (s *Server) handleAutoPin(ctx context.Context, app *data.App, device *data.Device, user *data.User, success bool) {
	shouldNotify := false
	if success {
		// Pin if not already pinned
		if device.PinnedApp == nil || *device.PinnedApp != app.Iname {
			if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "pinned_app", app.Iname); err != nil {
				slog.Error("Failed to pin app", "app", app.Iname, "device_id", device.ID, "error", err)
			} else {
				device.PinnedApp = &app.Iname
				shouldNotify = true
			}
		}
	} else {
		// Unpin if currently pinned to this app
		if device.PinnedApp != nil && *device.PinnedApp == app.Iname {
			if _, err := gorm.G[data.Device](s.DB).Where("id = ?", device.ID).Update(ctx, "pinned_app", nil); err != nil {
				slog.Error("Failed to unpin app", "app", app.Iname, "device_id", device.ID, "error", err)
			} else {
				device.PinnedApp = nil
				shouldNotify = true
			}
		}
	}

	if shouldNotify && user != nil {
		s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})
	}
}

func (s *Server) getEffectiveFilters(device *data.Device, app *data.App) []string {
	return s.getEffectiveFiltersAt(device, app, time.Now())
}

func (s *Server) getEffectiveFiltersAt(device *data.Device, app *data.App, at time.Time) []string {
	var filters []string

	// Night/dim mode filters override app-level filters when set to a real filter.
	if modeFilter := deviceModeColorFilterAt(device, at); modeFilter != nil && *modeFilter != data.ColorFilterNone {
		filters = append(filters, string(*modeFilter))
		return filters
	}

	// Determine base device filter
	var deviceFilter data.ColorFilter
	if device.ColorFilter != nil {
		deviceFilter = *device.ColorFilter
	} else {
		deviceFilter = data.ColorFilterNone
	}

	appFilter := data.ColorFilterInherit
	if app != nil && app.ColorFilter != nil {
		appFilter = *app.ColorFilter
	}

	if appFilter != data.ColorFilterInherit {
		if appFilter != data.ColorFilterNone {
			filters = append(filters, string(appFilter))
		}
	} else if deviceFilter != data.ColorFilterNone {
		filters = append(filters, string(deviceFilter))
	}
	return filters
}

func (s *Server) filtersChangedSinceLastRender(device *data.Device, app *data.App) bool {
	return s.filtersChangedSinceLastRenderAt(device, app, time.Now())
}

func (s *Server) filtersChangedSinceLastRenderAt(device *data.Device, app *data.App, now time.Time) bool {
	if app.LastRender.IsZero() {
		return false
	}
	at := app.LastRender.In(device.GetLocation())
	return !slices.Equal(s.getEffectiveFiltersAt(device, app, at), s.getEffectiveFiltersAt(device, app, now.In(device.GetLocation())))
}

func deviceModeColorFilterAt(device *data.Device, at time.Time) *data.ColorFilter {
	if device.GetNightModeIsActiveAt(at) && device.NightColorFilter != nil {
		return device.NightColorFilter
	}
	if device.GetDimModeIsActiveAt(at) && device.DimColorFilter != nil {
		return device.DimColorFilter
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() {
		if err := in.Close(); err != nil {
			slog.Error("Failed to close source file", "error", err)
		}
	}()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if err := out.Close(); err != nil {
			slog.Error("Failed to close destination file", "error", err)
		}
	}()

	_, err = io.Copy(out, in)
	return err
}

func (s *Server) sendDefaultImage(w http.ResponseWriter, r *http.Request, device *data.Device) {
	// Fallback if main image retrieval fails
	path := "static/images/default.webp"

	// Get default image from embedded assets
	f, err := web.Assets.Open(path)
	if err != nil {
		slog.Error("Failed to open default image from assets", "error", err)
		http.Error(w, "Image not found", http.StatusNotFound)
		return
	}
	defer func() {
		if err := f.Close(); err != nil {
			slog.Error("Failed to close default image file", "error", err)
		}
	}()

	stat, _ := f.Stat()

	// Headers
	w.Header().Set("Content-Type", "image/webp")
	w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")

	brightness := device.GetEffectiveBrightness()
	w.Header().Set("Tronbyt-Brightness", fmt.Sprintf("%d", brightness))

	dwell := device.DefaultInterval
	w.Header().Set("Tronbyt-Dwell-Secs", fmt.Sprintf("%d", dwell))

	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "default.webp", stat.ModTime(), rs)
	} else {
		slog.Error("Embedded file does not implement ReadSeeker")
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}
