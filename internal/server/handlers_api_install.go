package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	"tronbyt-server/internal/apps"
	"tronbyt-server/internal/data"
)

func (s *Server) handleCreateInstallation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AppID             string `json:"appID"`
		Source            string `json:"source"`
		RenderIntervalMin *int   `json:"renderIntervalMin"`
		DisplayTimeSec    int    `json:"displayTimeSec"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF || req.AppID == "" {
		http.Error(w, "Expected one JSON object with an appID", http.StatusBadRequest)
		return
	}
	const yearMinutes = 365 * 24 * 60
	if req.DisplayTimeSec < 0 || req.DisplayTimeSec > yearMinutes*60 ||
		(req.RenderIntervalMin != nil && (*req.RenderIntervalMin < 0 || *req.RenderIntervalMin > yearMinutes)) {
		http.Error(w, "Intervals must be between zero and one year", http.StatusBadRequest)
		return
	}

	user, device := GetUser(r), GetDevice(r)
	var catalog []apps.AppMetadata
	switch req.Source {
	case "", "system":
		catalog = s.ListSystemApps()
	case "custom":
		if !s.customAppsAllowed(user) {
			http.Error(w, "Custom apps are disabled on this server", http.StatusForbidden)
			return
		}
		catalog = apps.ListUserApps(s.DataDir, user.Username)
	default:
		http.Error(w, "Invalid source", http.StatusBadRequest)
		return
	}

	// Always resolve the path from the selected catalog. An uploaded app
	// and a Git app can share an ID; never silently pick one in that case.
	var match *apps.AppMetadata
	for i := range catalog {
		if catalog[i].ID == req.AppID {
			if match != nil {
				http.Error(w, "Ambiguous app ID", http.StatusConflict)
				return
			}
			match = &catalog[i]
		}
	}
	if match == nil {
		http.Error(w, "App not found", http.StatusNotFound)
		return
	}
	if match.Broken || (req.Source != "custom" && !communityAppCompatibleWithDevice(match, device)) {
		http.Error(w, "App is broken or incompatible with this device", http.StatusConflict)
		return
	}
	src, err := s.openAppSource(device.Username, match.Path)
	if err != nil {
		http.Error(w, "App source unavailable", http.StatusNotFound)
		return
	}
	_ = src.Close()

	interval := match.RecommendedInterval
	if req.RenderIntervalMin != nil {
		interval = *req.RenderIntervalMin
	} else if interval < 0 || interval > yearMinutes {
		interval = 10
	}
	app := data.App{
		DeviceID: device.ID, Name: match.ID, Path: &match.Path,
		Enabled: true, UInterval: interval, DisplayTime: req.DisplayTimeSec,
	}
	if err := s.insertInstallation(r.Context(), user, &app); err != nil {
		slog.Error("Failed to create installation", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Like the UI, allow apps that need configuration before they render.
	s.possiblyRender(r.Context(), &app, device, user)
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})
	w.Header().Set("Location", r.URL.EscapedPath()+"/"+app.Iname)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(s.toAppPayload(device, &app)); err != nil {
		slog.Error("Failed to encode installation", "error", err)
	}
}
