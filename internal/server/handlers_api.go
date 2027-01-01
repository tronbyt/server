package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"tronbyt-server/internal/apps"
	"tronbyt-server/internal/chunker"
	"tronbyt-server/internal/data"

	"golang.org/x/mod/semver"
	"gorm.io/gorm"
)

// --- API Handlers ---

// DeviceUpdate represents the updatable fields for a device via API.
type DeviceUpdate struct {
	Brightness          *int    `json:"brightness"`
	Volume              *int    `json:"volume"`
	IntervalSec         *int    `json:"intervalSec"`
	Muted               *bool   `json:"muted"`
	NightModeEnabled    *bool   `json:"nightModeEnabled"`
	NightModeActive     *bool   `json:"nightModeActive"`
	NightModeApp        *string `json:"nightModeApp"`
	NightModeBrightness *int    `json:"nightModeBrightness"`
	NightModeMute       *bool   `json:"nightModeMute"`
	NightModeVolume     *int    `json:"nightModeVolume"`
	NightModeStartTime  *string `json:"nightModeStartTime"`
	NightModeEndTime    *string `json:"nightModeEndTime"`
	DimModeActive       *bool   `json:"dimModeActive"`
	DimModeStartTime    *string `json:"dimModeStartTime"`
	DimModeBrightness   *int    `json:"dimModeBrightness"`
	DimModeMute         *bool   `json:"dimModeMute"`
	DimModeVolume       *int    `json:"dimModeVolume"`
	PinnedApp           *string `json:"pinnedApp"`
	AutoDim             *bool   `json:"autoDim"` // Legacy

	// NightModeSchedule and DimModeSchedule replace a mode's sun-aware and
	// weekend boundaries; unset boundaries use the start and end times.
	NightModeSchedule *ModeSchedulePayload `json:"nightModeSchedule"`
	DimModeSchedule   *ModeSchedulePayload `json:"dimModeSchedule"`
}

// DevicePayload represents the full device data returned via API.
type DevicePayload struct {
	ID           string          `json:"id"`
	Type         data.DeviceType `json:"type"`
	DisplayName  string          `json:"displayName"`
	Notes        string          `json:"notes"`
	IntervalSec  int             `json:"intervalSec"`
	Brightness   int             `json:"brightness"`
	Volume       int             `json:"volume"`
	Muted        bool            `json:"muted"`
	IsMuted      bool            `json:"isMuted"`
	NightMode    NightMode       `json:"nightMode"`
	DimMode      DimMode         `json:"dimMode"`
	PinnedApp    *string         `json:"pinnedApp"`
	Interstitial Interstitial    `json:"interstitial"`
	LastSeen     *string         `json:"lastSeen"`
	Info         DeviceInfo      `json:"info"`
	Firmware     *FirmwareStatus `json:"firmware,omitempty"`
	AutoDim      bool            `json:"autoDim"`
}

// FirmwareStatus represents server-computed firmware update metadata for a device.
type FirmwareStatus struct {
	OTASupported        bool   `json:"otaSupported"`
	InstalledVersion    string `json:"installedVersion,omitempty"`
	LatestVersion       string `json:"latestVersion,omitempty"`
	UpdateAvailable     bool   `json:"updateAvailable"`
	LatestBetaVersion   string `json:"latestBetaVersion,omitempty"`
	BetaUpdateAvailable bool   `json:"betaUpdateAvailable"`
	BetaReleaseURL      string `json:"betaReleaseUrl,omitempty"`
	PendingUpdate       bool   `json:"pendingUpdate"`
	ReleaseURL          string `json:"releaseUrl,omitempty"`
}

// FirmwareReleaseNotesPayload represents cached firmware release notes returned by the API.
type FirmwareReleaseNotesPayload struct {
	Version string `json:"version"`
	Name    string `json:"name,omitempty"`
	Body    string `json:"body,omitempty"`
	URL     string `json:"url,omitempty"`
}

// TriggerOTARequest represents the optional JSON body for POST /v0/devices/{id}/ota.
type TriggerOTARequest struct {
	Version string `json:"version"`
	Force   bool   `json:"force"`
}

// NightMode represents night mode settings in the API payload.
type NightMode struct {
	Enabled       bool    `json:"enabled"`
	Active        bool    `json:"active"`
	App           string  `json:"app"`
	StartTime     string  `json:"startTime"`
	EndTime       string  `json:"endTime"`
	Brightness    int     `json:"brightness"`
	Mute          bool    `json:"mute"`
	Volume        *int    `json:"volume,omitempty"`
	OverrideUntil *string `json:"overrideUntil,omitempty"`

	Schedule     ModeSchedulePayload `json:"schedule"`
	NextChangeAt *string             `json:"nextChangeAt,omitempty"`
}

// DimMode represents dim mode settings in the API payload.
type DimMode struct {
	Enabled       bool    `json:"enabled"`
	Active        bool    `json:"active"`
	StartTime     *string `json:"startTime"`
	Brightness    *int    `json:"brightness"`
	Mute          bool    `json:"mute"`
	Volume        *int    `json:"volume,omitempty"`
	OverrideUntil *string `json:"overrideUntil,omitempty"`

	Schedule     ModeSchedulePayload `json:"schedule"`
	NextChangeAt *string             `json:"nextChangeAt,omitempty"`
}

// ScheduleTriggerPayload is one night or dim mode boundary: a fixed time,
// sunrise or sunset with an offset in minutes and optional clamps, or (for a
// dim end) night_end.
type ScheduleTriggerPayload struct {
	Kind      data.TriggerKind `json:"kind"`
	Time      string           `json:"time,omitempty"`
	Offset    int              `json:"offset,omitempty"`
	NotBefore string           `json:"notBefore,omitempty"`
	NotAfter  string           `json:"notAfter,omitempty"`
}

// ModeSchedulePayload holds a mode's sun-aware and weekend boundaries.
type ModeSchedulePayload struct {
	Start      *ScheduleTriggerPayload `json:"start,omitempty"`
	End        *ScheduleTriggerPayload `json:"end,omitempty"`
	WeekendEnd *ScheduleTriggerPayload `json:"weekendEnd,omitempty"`
}

func triggerPayload(t *data.ScheduleTrigger) *ScheduleTriggerPayload {
	if t == nil {
		return nil
	}
	return &ScheduleTriggerPayload{Kind: t.Kind, Time: t.Time, Offset: t.Offset, NotBefore: t.NotBefore, NotAfter: t.NotAfter}
}

func (p *ScheduleTriggerPayload) toData() *data.ScheduleTrigger {
	if p == nil {
		return nil
	}
	return &data.ScheduleTrigger{Kind: p.Kind, Time: p.Time, Offset: p.Offset, NotBefore: p.NotBefore, NotAfter: p.NotAfter}
}

func schedulePayload(s data.ModeSchedule) ModeSchedulePayload {
	return ModeSchedulePayload{Start: triggerPayload(s.Start), End: triggerPayload(s.End), WeekendEnd: triggerPayload(s.WeekendEnd)}
}

func (p ModeSchedulePayload) toData() data.ModeSchedule {
	return data.ModeSchedule{Start: p.Start.toData(), End: p.End.toData(), WeekendEnd: p.WeekendEnd.toData()}
}

func formatNextChange(next *time.Time) *string {
	if next == nil {
		return nil
	}
	formatted := next.Format(time.RFC3339)
	return &formatted
}

// Interstitial represents interstitial app settings in the API payload.
type Interstitial struct {
	Enabled bool    `json:"enabled"`
	App     *string `json:"app"`
}

// DeviceInfo represents device firmware and protocol information in the API payload.
type DeviceInfo struct {
	FirmwareVersion    string  `json:"firmwareVersion"`
	FirmwareType       string  `json:"firmwareType"`
	ProtocolVersion    *int    `json:"protocolVersion,omitempty"`
	MACAddress         string  `json:"macAddress"`
	ProtocolType       string  `json:"protocolType"`
	SSID               *string `json:"ssid,omitempty"`
	WifiPowerSave      *int    `json:"wifiPowerSave,omitempty"`
	SkipDisplayVersion *bool   `json:"skipDisplayVersion,omitempty"`
	SkipBootAnimation  *bool   `json:"skipBootAnimation,omitempty"`
	APMode             *bool   `json:"apMode,omitempty"`
	PreferIPv6         *bool   `json:"preferIPv6,omitempty"`
	SwapColors         *bool   `json:"swapColors,omitempty"`
	Clock8MHz          *bool   `json:"clock8MHz,omitempty"`
	ColorOrder         *string `json:"colorOrder,omitempty"`
	DisableTouch       *bool   `json:"disableTouch,omitempty"`
	TouchBeep          *bool   `json:"touchBeep,omitempty"`
	StartupSound       *bool   `json:"startupSound,omitempty"`
	ImageURL           *string `json:"imageUrl,omitempty"`
	Hostname           *string `json:"hostname,omitempty"`
	SNTPServer         *string `json:"sntpServer,omitempty"`
	SyslogAddr         *string `json:"syslogAddr,omitempty"`
}

// toDevicePayload converts a data.Device model to a DevicePayload for API responses.
func (s *Server) toDevicePayload(d *data.Device) DevicePayload {
	now := deviceTimeNow(d)
	info := DeviceInfo{
		FirmwareVersion:    d.Info.FirmwareVersion,
		FirmwareType:       d.Info.FirmwareType,
		ProtocolVersion:    d.Info.ProtocolVersion,
		MACAddress:         d.Info.MACAddress,
		ProtocolType:       string(d.Info.ProtocolType),
		SSID:               d.Info.SSID,
		WifiPowerSave:      d.Info.WifiPowerSave,
		SkipDisplayVersion: d.Info.SkipDisplayVersion,
		SkipBootAnimation:  d.Info.SkipBootAnimation,
		APMode:             d.Info.APMode,
		PreferIPv6:         d.Info.PreferIPv6,
		SwapColors:         d.Info.SwapColors,
		Clock8MHz:          d.Info.Clock8MHz,
		ColorOrder:         d.Info.ColorOrder,
		DisableTouch:       d.Info.DisableTouch,
		TouchBeep:          d.Info.TouchBeep,
		StartupSound:       d.Info.StartupSound,
		ImageURL:           d.Info.ImageURL,
		Hostname:           d.Info.Hostname,
		SNTPServer:         d.Info.SNTPServer,
		SyslogAddr:         d.Info.SyslogAddr,
	}

	var lastSeen *string
	if d.LastSeen != nil {
		iso := d.LastSeen.Format(time.RFC3339)
		lastSeen = &iso
	}

	var dimBrightnessPtr *int
	if d.DimBrightness != nil {
		val := int(*d.DimBrightness)
		dimBrightnessPtr = &val
	}

	var nightModeOverrideUntil *string
	if d.GetNightModeOverrideActiveAt(now) && d.NightModeOverrideUntil != nil {
		formatted := d.NightModeOverrideUntil.In(now.Location()).Format(time.RFC3339)
		nightModeOverrideUntil = &formatted
	}
	var dimModeOverrideUntil *string
	if d.GetDimModeOverrideActiveAt(now) && d.DimModeOverrideUntil != nil {
		formatted := d.DimModeOverrideUntil.In(now.Location()).Format(time.RFC3339)
		dimModeOverrideUntil = &formatted
	}

	var firmwareStatus *FirmwareStatus
	if d.Type.SupportsFirmware() || d.Type.IsRaspberryPi() {
		installed := installedFirmwareVersion(d)
		latest := s.latestStableAPIFirmwareVersionForDevice(d)
		updateAvailable := installed != "" && latest != "" && semver.Compare(latest, installed) > 0
		latestBeta := s.latestBetaAPIFirmwareVersionForDevice(d, latest)
		betaUpdateAvailable := installed != "" && latestBeta != "" && semver.Compare(latestBeta, installed) > 0
		firmwareStatus = &FirmwareStatus{
			OTASupported:        d.OTACapable(),
			InstalledVersion:    installed,
			LatestVersion:       latest,
			UpdateAvailable:     updateAvailable,
			LatestBetaVersion:   latestBeta,
			BetaUpdateAvailable: betaUpdateAvailable,
			BetaReleaseURL:      s.firmwareReleaseURLForDevice(d, latestBeta),
			PendingUpdate:       d.PendingUpdateURL != "",
			ReleaseURL:          s.firmwareReleaseURLForDevice(d, latest),
		}
	}

	return DevicePayload{
		ID:          d.ID,
		Type:        d.Type,
		DisplayName: d.Name,
		Notes:       d.Notes,
		IntervalSec: d.DefaultInterval,
		Brightness:  int(d.Brightness),
		Volume:      d.GetVolume(),
		Muted:       d.Muted,
		IsMuted:     d.IsMuted(),
		NightMode: NightMode{
			Enabled:       d.NightModeEnabled,
			Active:        d.GetNightModeIsActive(),
			App:           d.NightModeApp,
			StartTime:     d.NightStart,
			EndTime:       d.NightEnd,
			Brightness:    int(d.NightBrightness),
			Mute:          d.NightModeMute,
			Volume:        d.NightModeVolume,
			OverrideUntil: nightModeOverrideUntil,
			Schedule:      schedulePayload(d.NightSchedule),
			NextChangeAt:  formatNextChange(d.GetNightModeNextChangeAt(now)),
		},
		DimMode: DimMode{
			Enabled:       d.DimModeEnabled,
			Active:        d.GetDimModeIsActive(),
			StartTime:     d.DimTime,
			Brightness:    dimBrightnessPtr,
			Mute:          d.DimModeMute,
			Volume:        d.DimModeVolume,
			OverrideUntil: dimModeOverrideUntil,
			Schedule:      schedulePayload(d.DimSchedule),
			NextChangeAt:  formatNextChange(d.GetDimModeNextChangeAt(now)),
		},
		PinnedApp: d.PinnedApp,
		Interstitial: Interstitial{
			Enabled: d.InterstitialEnabled,
			App:     d.InterstitialApp,
		},
		LastSeen: lastSeen,
		Info:     info,
		Firmware: firmwareStatus,
		AutoDim:  d.NightModeEnabled,
	}
}

// AppPayload represents the API response for an app installation.
type AppPayload struct {
	ID                string `json:"id"`
	AppID             string `json:"appID"`
	Enabled           bool   `json:"enabled"`
	Pinned            bool   `json:"pinned"`
	Pushed            bool   `json:"pushed"`
	RenderIntervalMin int    `json:"renderIntervalMin"`
	DisplayTimeSec    int    `json:"displayTimeSec"`
	LastRenderAt      int64  `json:"lastRenderAt"`
	IsInactive        bool   `json:"isInactive"`

	// Schedule fields
	StartTime *string  `json:"startTime"`
	EndTime   *string  `json:"endTime"`
	Days      []string `json:"days"`

	// Recurrence fields
	UseCustomRecurrence bool                `json:"useCustomRecurrence"`
	RecurrenceType      data.RecurrenceType `json:"recurrenceType"`
	RecurrenceInterval  int                 `json:"recurrenceInterval"`
	RecurrencePattern   map[string]any      `json:"recurrencePattern"`
	RecurrenceStartDate *string             `json:"recurrenceStartDate"`
	RecurrenceEndDate   *string             `json:"recurrenceEndDate"`

	// Render behavior. Config is deliberately absent: it holds whatever the
	// app's schema defines, which for many apps includes API keys and OAuth
	// tokens, and a device API key is a lower bar than a session. It can be
	// written via PATCH but is never read back.
	AutoPin                  bool              `json:"autoPin"`
	ColorFilter              *data.ColorFilter `json:"colorFilter"`
	ShowFullAnimation        *bool             `json:"showFullAnimation"`
	NotificationSound        *string           `json:"notificationSound,omitempty"`
	NotificationSoundTrigger string            `json:"notificationSoundTrigger,omitempty"`
}

// toAppPayload transforms a device's App model into the public API AppPayload representation.
func (s *Server) toAppPayload(device *data.Device, app *data.App) AppPayload {
	pinned := device.PinnedApp != nil && *device.PinnedApp == app.Iname
	return AppPayload{
		ID:                app.Iname,
		AppID:             app.Name,
		Enabled:           app.Enabled,
		Pinned:            pinned,
		Pushed:            app.Pushed,
		RenderIntervalMin: app.UInterval,
		DisplayTimeSec:    app.DisplayTime,
		LastRenderAt:      app.LastRender.Unix(),
		IsInactive:        app.EmptyLastRender,

		StartTime: app.StartTime,
		EndTime:   app.EndTime,
		Days:      app.Days,

		UseCustomRecurrence: app.UseCustomRecurrence,
		RecurrenceType:      app.RecurrenceType,
		RecurrenceInterval:  app.RecurrenceInterval,
		RecurrencePattern:   app.RecurrencePattern,
		RecurrenceStartDate: app.RecurrenceStartDate,
		RecurrenceEndDate:   app.RecurrenceEndDate,

		AutoPin:                  app.AutoPin,
		ColorFilter:              app.ColorFilter,
		ShowFullAnimation:        app.ShowFullAnimation,
		NotificationSound:        app.NotificationSound,
		NotificationSoundTrigger: app.NotificationSoundTrigger,
	}
}

// ListDevicesPayload represents the response for listing devices.
type ListDevicesPayload struct {
	Devices []DevicePayload `json:"devices"`
}

// PushAppData represents the data for pushing an app configuration.
type PushAppData struct {
	Config            map[string]any `json:"config"`
	AppID             string         `json:"app_id"`
	InstallationID    string         `json:"installationID"`
	InstallationIDAlt string         `json:"installationId"`
	CoalesceID        string         `json:"coalesceID"`
	Background        bool           `json:"background"`
	Sound             string         `json:"sound,omitempty"`
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	var devicePayloads []DevicePayload
	if device, err := DeviceFromContext(r.Context()); err == nil {
		// A device API key is scoped to its own device, so don't expose the owner's other devices.
		devicePayloads = []DevicePayload{s.toDevicePayload(device)}
	} else {
		user := GetUser(r)
		devicePayloads = make([]DevicePayload, 0, len(user.Devices))
		for i := range user.Devices {
			devicePayloads = append(devicePayloads, s.toDevicePayload(&user.Devices[i]))
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(ListDevicesPayload{Devices: devicePayloads}); err != nil {
		slog.Error("Failed to encode devices JSON", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

// handlePushApp renders and pushes a Pixlet Starlark app to a device via the API.
func (s *Server) handlePushApp(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	var dataReq PushAppData
	if err := json.NewDecoder(r.Body).Decode(&dataReq); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	// Determine installationID
	installationID := dataReq.InstallationID
	if installationID == "" {
		installationID = dataReq.InstallationIDAlt
	}
	if installationID != "" && !validInstallationID(installationID) {
		http.Error(w, "Invalid installation ID", http.StatusBadRequest)
		return
	}

	// Look up existing pushed app first (by path), then fall back to iname lookup.
	var existingApp *data.App
	var appPath, appOwner string
	// pushedID is the installation ID the rendered image is stored under as a pushed app.
	pushedID := installationID
	if installationID != "" {
		existingApp = device.GetPushedApp(installationID)
		if existingApp == nil {
			existingApp = device.GetApp(installationID)
		}
		// Only derive appPath from non-pushed installations; "pushed:<id>" is not a real app path.
		if existingApp != nil && existingApp.Path != nil && *existingApp.Path != "" &&
			!strings.HasPrefix(*existingApp.Path, "pushed:") {
			appPath, appOwner = *existingApp.Path, device.Username
		}
		// A regular installation is already in the rotation: don't create a "pushed:<id>"
		// copy that would rotate with a frozen image and be re-sent from cache on later pushes.
		if existingApp != nil && !existingApp.Pushed {
			pushedID = ""
		}
	}

	// For pushed apps with a cached image and no new config/app being sent, skip
	// re-rendering and re-push the existing image directly.
	if existingApp != nil && existingApp.Pushed &&
		existingApp.Path != nil && strings.HasPrefix(*existingApp.Path, "pushed:") &&
		len(dataReq.Config) == 0 && dataReq.AppID == "" {
		cachedID := strings.TrimPrefix(*existingApp.Path, "pushed:")
		pushedImageName := appWebpName(existingApp)
		imgBytes, err := s.readDeviceImage(device.ID, pushedImageName)
		if err != nil {
			// No cached image — fall through to the render path so the caller can
			// recover by providing an appID and config.
			slog.Warn("Cached pushed image missing, falling through to render", "device_id", device.ID, "name", pushedImageName, "error", err)
		} else {
			if !dataReq.Background {
				s.Broadcaster.Notify(device.ID, imgBytes)
			}
			if err := s.ensurePushedApp(r.Context(), device.ID, cachedID); err != nil {
				slog.Error("Error adding pushed app", "error", err)
			}
			if dataReq.Sound != "" && !dataReq.Background {
				baseURL := s.GetDeviceBaseURL(device)
				soundID := s.qualifyAppSound(dataReq.AppID, dataReq.Sound)
				if err := s.TriggerDeviceSound(r.Context(), device, soundID, baseURL); err != nil {
					slog.Error("Failed to trigger device sound on push_app cached", "device", device.ID, "error", err)
				}
			}
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte("App pushed.")); err != nil {
				slog.Error("Failed to write response", "error", err)
			}
			return
		}
	}

	// If we couldn't get appPath from installation, look it up by app_id
	if appPath == "" {
		if dataReq.AppID == "" {
			http.Error(w, "app_id is required when no valid installationID is provided", http.StatusBadRequest)
			return
		}

		// 1. Check System Apps
		for _, app := range s.ListSystemApps() {
			if app.ID == dataReq.AppID {
				appPath = app.Path
				break
			}
		}

		// 2. Check User Apps
		if appPath == "" && user != nil {
			userApps := apps.ListUserApps(s.DataDir, user.Username)
			for _, app := range userApps {
				if app.ID == dataReq.AppID { // AppID for user apps is folder name
					appPath, appOwner = app.Path, user.Username
					break
				}
			}
		}

		if appPath == "" {
			http.Error(w, "App not found", http.StatusNotFound)
			return
		}
	}

	src, err := s.openAppSource(appOwner, appPath)
	if err != nil {
		slog.Error("Failed to open app source", "path", appPath, "error", err)
		http.Error(w, "Invalid app path", http.StatusBadRequest)
		return
	}
	defer func() { _ = src.Close() }()

	// Rendering picks its filters for this time, so it is what the render is recorded at.
	renderedAt := time.Now()
	imgBytes, _, err := s.RenderApp(r.Context(), device, existingApp, src, dataReq.Config)
	if err != nil {
		slog.Error("Failed to render app", "error", err)
		http.Error(w, "Rendering failed", http.StatusInternalServerError)
		return
	}

	if len(imgBytes) == 0 {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("Empty image, not pushing")); err != nil {
			slog.Error("Failed to write empty image response", "error", err)
		}
		return
	}

	if pushedID != "" {
		// Ensure app record exists
		if err := s.ensurePushedApp(r.Context(), device.ID, pushedID); err != nil {
			slog.Error("Failed to ensure pushed app", "error", err)
		}
	}

	// A render of a regular installation with its saved config becomes the installation's
	// own image; a one-off config must not end up in the rotation, so it is only shown once.
	if existingApp != nil && !existingApp.Pushed &&
		(dataReq.Config == nil || isConfigEqual(dataReq.Config, existingApp.Config)) {
		push := installationPush{image: imgBytes, renderedAt: renderedAt, coalesceID: dataReq.CoalesceID, background: dataReq.Background}
		err = s.processInstallationPush(r.Context(), device, user, existingApp, push)
	} else {
		err = s.processPushedImage(r.Context(), device, pushedID, dataReq.CoalesceID, dataReq.Background, imgBytes)
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to process pushed app: %v", err), http.StatusInternalServerError)
		return
	}

	if dataReq.Sound != "" && !dataReq.Background {
		baseURL := s.GetDeviceBaseURL(device)
		soundID := s.qualifyAppSound(dataReq.AppID, dataReq.Sound)
		if err := s.TriggerDeviceSound(r.Context(), device, soundID, baseURL); err != nil {
			slog.Error("Failed to trigger device sound on push_app", "device", device.ID, "error", err)
		}
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("App pushed.")); err != nil {
		slog.Error("Failed to write response", "error", err)
	}
}

func (s *Server) handleGetDevice(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(s.toDevicePayload(device)); err != nil {
		slog.Error("Failed to encode device JSON", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *Server) handleListInstallations(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	installations := make([]AppPayload, 0, len(device.Apps))
	for i := range device.Apps {
		installations = append(installations, s.toAppPayload(device, device.Apps[i]))
	}

	response := map[string]any{
		"installations": installations,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Error("Failed to encode installations JSON", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *Server) handleGetInstallation(w http.ResponseWriter, r *http.Request) {
	iname := r.PathValue("iname")

	device := GetDevice(r)

	app := device.GetApp(iname)
	if app == nil {
		// Fall back to resolving pushed apps by their user-supplied
		// installationID, matching handleDeleteInstallationAPI's behavior.
		app = device.GetPushedApp(iname)
	}
	if app == nil {
		http.Error(w, "App not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(s.toAppPayload(device, app)); err != nil {
		slog.Error("Failed to encode app JSON", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

// PushData represents the data for pushing an image to a device.
type PushData struct {
	InstallationID    string `json:"installationID"`
	InstallationIDAlt string `json:"installationId"`
	CoalesceID        string `json:"coalesceID"`
	Image             string `json:"image"`
	Background        bool   `json:"background"`
	Sound             string `json:"sound,omitempty"`
}

// handlePushImage pushes a pre-rendered image binary or animation to a device via the API.
func (s *Server) handlePushImage(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	var dataReq PushData
	if err := json.NewDecoder(r.Body).Decode(&dataReq); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	installID := dataReq.InstallationID
	if installID == "" {
		installID = dataReq.InstallationIDAlt
	}
	if installID != "" && !validInstallationID(installID) {
		http.Error(w, "Invalid installation ID", http.StatusBadRequest)
		return
	}

	imgBytes, err := base64.StdEncoding.DecodeString(dataReq.Image)
	if err != nil {
		http.Error(w, "Invalid Base64 Image", http.StatusBadRequest)
		return
	}

	if installID != "" {
		if err := s.ensurePushedApp(r.Context(), device.ID, installID); err != nil {
			slog.Error("Error adding pushed app", "error", err)
		}
	}

	if err := s.processPushedImage(r.Context(), device, installID, dataReq.CoalesceID, dataReq.Background, imgBytes); err != nil {
		http.Error(w, fmt.Sprintf("Failed to process pushed image: %v", err), http.StatusInternalServerError)
		return
	}

	if dataReq.Sound != "" && !dataReq.Background {
		baseURL := s.GetDeviceBaseURL(device)
		if err := s.TriggerDeviceSound(r.Context(), device, dataReq.Sound, baseURL); err != nil {
			slog.Error("Failed to trigger device sound on push image", "device", device.ID, "error", err)
		}
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("WebP received.")); err != nil {
		slog.Error("Failed to write WebP received message", "error", err)
		// Non-fatal, response already 200
	}
}

// processPushedImage handles chunking, storage, and device notifications for pushed images/apps.
func (s *Server) processPushedImage(ctx context.Context, device *data.Device, installID, coalesceID string, background bool, imgBytes []byte) error {
	maxChunkSize := s.GetMaxChunkSizeForDevice(device)
	var chunks []chunker.RenderChunk

	var app *data.App
	if installID != "" {
		if a, err := gorm.G[data.App](s.DB).Where("device_id = ? AND path = ?", device.ID, "pushed:"+installID).First(ctx); err == nil {
			app = &a
		}
	}

	if maxChunkSize > 0 && len(imgBytes) > maxChunkSize {
		maxChunkDurationMs := s.GetMaxChunkDurationForDevice(device)
		dwellSecs := 0
		if app != nil {
			dwellSecs = device.GetEffectiveDwellTime(app)
		}
		if dwellSecs <= 0 {
			dwellSecs = device.GetEffectiveDwellTime(nil)
		}
		if dwellSecs <= 0 {
			dwellSecs = 10
		}

		splitChunks, err := chunker.SplitWebPBytesIntoChunks(imgBytes, maxChunkSize, maxChunkDurationMs, dwellSecs*1000)
		if err == nil && len(splitChunks) > 1 {
			chunks = splitChunks
		}
	}

	if len(chunks) > 1 {
		if app != nil {
			// Persistent pushed app with multiple chunks
			if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
				return err
			}
			if !background {
				s.Broadcaster.Notify(device.ID, DevicePreviewMessage{
					App:    app,
					Chunks: chunks,
				})
			}
			return nil
		}

		// Ephemeral pushed image with multiple chunks (no persistent app)
		// Broadcast to active WebSocket streaming subscribers first; save chunk 0 as fallback
		// for HTTP polling only when no subscriber is actively connected.
		sent := false
		if !background {
			sent = s.Broadcaster.Notify(device.ID, DevicePreviewMessage{
				App:    nil,
				Chunks: chunks,
			})
		}
		if !sent {
			if err := s.savePushedImage(device.ID, "", coalesceID, chunks[0].WebPBytes); err != nil {
				return err
			}
		}
		return nil
	}

	// Single chunk / non-chunked flow
	sent := false
	if !background {
		sent = s.Broadcaster.Notify(device.ID, imgBytes)
	}

	if !sent || installID != "" {
		if err := s.savePushedImage(device.ID, installID, coalesceID, imgBytes); err != nil {
			return err
		}
	}
	return nil
}

// installationPush is a push's render of a regular installation.
type installationPush struct {
	image []byte
	// renderedAt is when rendering started, which selected the filters the render used.
	renderedAt time.Time
	coalesceID string
	background bool
}

// processInstallationPush saves a push's render as a regular installation's own image and,
// unless it is a background push, shows it now. Background pushes only refresh the image
// the installation shows on its next turn in the rotation, so they never interrupt the device.
func (s *Server) processInstallationPush(ctx context.Context, device *data.Device, user *data.User, app *data.App, push installationPush) error {
	chunks, err := s.saveInstallationRender(device, app, push.image)
	if err != nil {
		return err
	}
	s.recordInstallationRender(ctx, device, user, app, push.renderedAt)
	if push.background {
		return nil
	}
	imgBytes, coalesceID := push.image, push.coalesceID

	if len(chunks) <= 1 {
		// A one-chunk preview carries the installation's display time; a bare image would
		// show for the device's default interval instead.
		single := []chunker.RenderChunk{{WebPBytes: imgBytes, DurationMs: device.GetEffectiveDwellTime(app) * 1000}}
		if s.Broadcaster.Notify(device.ID, DevicePreviewMessage{App: app, Chunks: single}) {
			return nil
		}
		return s.savePushedImage(device.ID, "", coalesceID, imgBytes)
	}
	if s.Broadcaster.Notify(device.ID, DevicePreviewMessage{App: app, Chunks: chunks}) {
		return nil
	}
	// HTTP polling plays the installation's chunks in sequence from the next request on;
	// rotation only does so for an installation that is enabled and scheduled.
	if app.Enabled && IsAppScheduleActive(app, device) {
		s.armChunkPlayback(device.ID, app.Iname, 0)
		return nil
	}
	return s.savePushedImage(device.ID, "", coalesceID, chunks[0].WebPBytes)
}

// saveInstallationRender stores imgBytes as the installation's image, split into chunks as a
// scheduled render would be, and returns the chunks when there is more than one.
func (s *Server) saveInstallationRender(device *data.Device, app *data.App, imgBytes []byte) ([]chunker.RenderChunk, error) {
	var chunks []chunker.RenderChunk
	if maxChunkSize := s.GetMaxChunkSizeForDevice(device); maxChunkSize > 0 && len(imgBytes) > maxChunkSize {
		targetDurationMs := device.GetEffectiveDwellTime(app) * 1000
		if app.ShowFullAnimation != nil && *app.ShowFullAnimation {
			targetDurationMs = 0
		}
		splitChunks, err := chunker.SplitWebPBytesIntoChunks(imgBytes, maxChunkSize, s.GetMaxChunkDurationForDevice(device), targetDurationMs)
		if err == nil && len(splitChunks) > 1 {
			chunks = splitChunks
		}
	}

	if len(chunks) > 1 {
		if err := s.saveAppChunks(device.ID, app, chunks); err != nil {
			return nil, err
		}
	} else {
		s.cleanupAppChunks(device.ID, app)
		if err := s.writeDeviceImage(device.ID, appWebpName(app), imgBytes); err != nil {
			return nil, err
		}
	}

	// A sequence of the replaced chunks that is still playing over HTTP would continue with
	// chunks of the new render, so end it.
	s.endChunkPlaybackOf(device.ID, app.Iname)
	return chunks, nil
}

// recordInstallationRender records a push's render as a successful scheduled render would,
// so rotation shows it instead of skipping an installation whose last render was empty or
// rendering an overdue one again right away, and pins an AutoPin installation as one does.
// A zero LastRender asks for a new render (e.g. after a night or dim mode change, possibly
// during the push's render), so it is kept and the next turn renders the installation.
func (s *Server) recordInstallationRender(ctx context.Context, device *data.Device, user *data.User, app *data.App, renderedAt time.Time) {
	success := data.App{LastSuccessfulRender: &renderedAt, EmptyLastRender: false}
	rowsAffected, err := gorm.G[data.App](s.DB).Where("id = ?", app.ID).
		Select("LastSuccessfulRender", "EmptyLastRender").Updates(ctx, success)
	if err != nil {
		slog.Error("Failed to record pushed render", "app", app.Iname, "error", err)
		return
	}
	// The installation was deleted during the push's render, so there is nothing to pin.
	if rowsAffected == 0 {
		return
	}
	app.LastSuccessfulRender, app.EmptyLastRender = &renderedAt, false
	if app.AutoPin {
		s.handleAutoPin(ctx, app, device, user, true)
	}

	rowsAffected, err = gorm.G[data.App](s.DB).Where("id = ? AND last_render <> ?", app.ID, time.Time{}).
		Update(ctx, "last_render", renderedAt)
	if err != nil {
		slog.Error("Failed to record pushed render time", "app", app.Iname, "error", err)
		return
	}
	if rowsAffected > 0 {
		app.LastRender = renderedAt
	}
}

func (s *Server) savePushedImage(deviceID, installID, coalesceID string, imgData []byte) error {
	var filename string
	if installID != "" {
		// Image push with installID: stable filename, always replaces
		filename = path.Base(pushedWebpName(installID))
	} else if coalesceID != "" {
		// Validate coalesceID to prevent path traversal and suffix collisions.
		if len(coalesceID) > 64 {
			return fmt.Errorf("coalesceID exceeds maximum length of 64 characters")
		}
		for _, r := range coalesceID {
			isValid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
			if !isValid {
				return fmt.Errorf("coalesceID contains invalid characters (only alphanumeric, underscore, and dash allowed)")
			}
		}

		// Coalesced push: delete existing file with same coalesceID, then save.
		// At most 1 pending push per coalesceID.
		// Filename format: __{timestamp}_{coalesceID}.webp
		// Extract coalesceID by splitting at the first underscore after the "__" prefix.
		s.removeEphemeralPushes(deviceID, func(inner string) bool {
			_, fileCoalesceID, found := strings.Cut(inner, "_")
			return found && fileCoalesceID == coalesceID
		})
		filename = fmt.Sprintf("__%d_%s.webp", time.Now().UnixNano(), coalesceID)
	} else {
		// Anonymous push: unbounded ephemeral queue
		filename = fmt.Sprintf("__%d.webp", time.Now().UnixNano())
	}

	if err := s.writeDeviceImage(deviceID, path.Join("pushed", filename), imgData); err != nil {
		return err
	}

	// Invalidate any cached chunks for this pushed app
	if installID != "" {
		pushedPath := "pushed:" + installID
		if app, err := gorm.G[data.App](s.DB).Where("device_id = ? AND path = ?", deviceID, pushedPath).First(context.Background()); err == nil {
			s.cleanupAppChunks(deviceID, &app)
			s.invalidateAppChunks(deviceID, app.Iname)
		}
	}

	// Clean up anonymous ephemeral files older than 24 hours.
	// Only runs when saving an anonymous push (coalesced and installID-based
	// pushes are already bounded). Runs in a background goroutine to avoid
	// blocking the HTTP response.
	if installID == "" && coalesceID == "" {
		s.backgroundRenders.Go(func() {
			cutoff := time.Now().UnixNano() - 24*int64(time.Hour)
			s.removeEphemeralPushes(deviceID, func(inner string) bool {
				// Anonymous pushes are __{nanos}.webp; coalesced ones have an underscore, so they don't parse.
				ts, err := strconv.ParseInt(inner, 10, 64)
				return err == nil && ts < cutoff
			})
		})
	}

	return nil
}

// removeEphemeralPushes deletes the device's queued "__<inner>.webp" pushes for which match(inner) is true.
func (s *Server) removeEphemeralPushes(deviceID string, match func(inner string) bool) {
	root, err := s.openPushedImageRoot(deviceID)
	if err != nil {
		return // nothing pushed yet
	}
	defer func() { _ = root.Close() }()

	for _, name := range ephemeralPushNames(root) {
		if !match(strings.TrimSuffix(strings.TrimPrefix(name, "__"), ".webp")) {
			continue
		}
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("Failed to remove ephemeral image", "name", name, "error", err)
		}
	}
}

func (s *Server) ensurePushedApp(ctx context.Context, deviceID, installID string) error {
	// Check if app exists by matching on installID (for pushed apps, we need to look up by installID)
	// Since installID might be non-numeric (e.g., "pushed:hasssolarlocal1"), we check via path/file
	count, err := gorm.G[data.App](s.DB).Where("device_id = ? AND pushed = ? AND path = ?", deviceID, true, "pushed:"+installID).Count(ctx, "*")
	if err != nil {
		slog.Error("Failed to check if app exists for image push", "error", err)
		return err
	}
	if count > 0 {
		return nil
	}

	// Generate a numeric iname for the pushed app (same as regular apps)
	newIname, err := generateUniqueIname(s.DB, deviceID)
	if err != nil {
		slog.Error("Failed to generate iname for pushed app", "error", err)
		return err
	}

	// Store installID in path so we can match on it later
	installPath := "pushed:" + installID

	newApp := data.App{
		DeviceID:    deviceID,
		Iname:       newIname,
		Name:        "pushed",
		UInterval:   10,
		DisplayTime: 0,
		Enabled:     true,
		Pushed:      true,
		Path:        &installPath,
	}

	maxOrder, err := getMaxAppOrder(s.DB, deviceID)
	if err != nil {
		slog.Error("Failed to get max app order", "error", err)
		// Non-fatal, default to 0 for order (if maxOrder is 0)
	}
	newApp.Order = maxOrder + 1

	return gorm.G[data.App](s.DB).Create(ctx, &newApp)
}

// handlePatchDevice updates device settings (brightness, volume, night/dim mode, pinned app) via the API.
func (s *Server) handlePatchDevice(w http.ResponseWriter, r *http.Request) {
	// Auth handled by middleware, get device
	device := GetDevice(r)

	var update DeviceUpdate
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if update.Brightness != nil {
		device.Brightness = data.Brightness(*update.Brightness)
	}
	if update.Volume != nil {
		vol := *update.Volume
		if vol < 0 {
			vol = 0
		} else if vol > 100 {
			vol = 100
		}
		device.Volume = vol
	}
	if update.IntervalSec != nil {
		device.DefaultInterval = *update.IntervalSec
	}
	if update.Muted != nil {
		device.Muted = *update.Muted
	}
	nightModeWasEnabled := device.NightModeEnabled
	modeSnapshotBefore := snapshotDeviceMode(device)
	nightStartWas := device.NightStart
	nightEndWas := device.NightEnd
	dimModeWasEnabled := device.DimModeEnabled
	var dimTimeWas string
	if device.DimTime != nil {
		dimTimeWas = *device.DimTime
	}
	if update.NightModeEnabled != nil {
		device.NightModeEnabled = *update.NightModeEnabled
	}
	if update.NightModeMute != nil {
		device.NightModeMute = *update.NightModeMute
	}
	if update.AutoDim != nil {
		device.NightModeEnabled = *update.AutoDim
	}
	if update.NightModeApp != nil {
		if *update.NightModeApp != "" {
			if device.GetApp(*update.NightModeApp) == nil {
				http.Error(w, "Night mode app not found", http.StatusBadRequest)
				return
			}
		}
		device.NightModeApp = *update.NightModeApp
	}
	if update.NightModeBrightness != nil {
		device.NightBrightness = data.Brightness(*update.NightModeBrightness)
	}
	if update.NightModeVolume != nil {
		if *update.NightModeVolume >= 0 && *update.NightModeVolume <= 100 {
			device.NightModeVolume = update.NightModeVolume
		} else {
			http.Error(w, "Night mode volume must be between 0 and 100", http.StatusBadRequest)
			return
		}
	}
	if update.PinnedApp != nil {
		if *update.PinnedApp != "" {
			if device.GetApp(*update.PinnedApp) == nil {
				http.Error(w, "Pinned app not found", http.StatusBadRequest)
				return
			}
		}
		if *update.PinnedApp == "" {
			device.PinnedApp = nil
		} else {
			device.PinnedApp = update.PinnedApp
		}
	}

	// A start or end time replaces a sunrise or sunset boundary, so it takes
	// effect; a schedule in the same request is applied after it.
	nightScheduleWas, dimScheduleWas := device.NightSchedule, device.DimSchedule
	if update.NightModeStartTime != nil {
		device.NightStart = *update.NightModeStartTime
		device.NightSchedule.Start = nil
	}
	if update.NightModeEndTime != nil {
		device.NightEnd = *update.NightModeEndTime
		device.NightSchedule.End = nil
	}
	if update.DimModeStartTime != nil {
		device.DimTime = update.DimModeStartTime
		device.DimSchedule.Start = nil
	}
	if update.NightModeSchedule != nil {
		device.NightSchedule = update.NightModeSchedule.toData()
	}
	if update.DimModeSchedule != nil {
		device.DimSchedule = update.DimModeSchedule.toData()
	}
	if err := device.ValidateSchedules(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if (device.NightSchedule.UsesSun() || device.DimSchedule.UsesSun()) && !device.HasCoordinates() {
		http.Error(w, "Set the device location to use sunrise and sunset", http.StatusBadRequest)
		return
	}
	if update.DimModeBrightness != nil {
		val := data.Brightness(*update.DimModeBrightness)
		device.DimBrightness = &val
	}
	if update.DimModeMute != nil {
		device.DimModeMute = *update.DimModeMute
	}
	if update.DimModeVolume != nil {
		if *update.DimModeVolume >= 0 && *update.DimModeVolume <= 100 {
			device.DimModeVolume = update.DimModeVolume
		} else {
			http.Error(w, "Dim mode volume must be between 0 and 100", http.StatusBadRequest)
			return
		}
	}

	if !device.NightModeEnabled || nightModeWasEnabled != device.NightModeEnabled || nightStartWas != device.NightStart || nightEndWas != device.NightEnd ||
		!reflect.DeepEqual(nightScheduleWas, device.NightSchedule) {
		clearNightModeOverride(device)
	}
	if update.NightModeActive != nil {
		if _, err := setNightModeOverride(device, *update.NightModeActive); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	currentDimTime := ""
	if device.DimTime != nil {
		currentDimTime = *device.DimTime
	}
	if !device.DimModeEnabled || dimModeWasEnabled != device.DimModeEnabled || dimTimeWas != currentDimTime ||
		!reflect.DeepEqual(dimScheduleWas, device.DimSchedule) {
		clearDimModeOverride(device)
	}
	if update.DimModeActive != nil {
		if _, err := setDimModeOverride(device, *update.DimModeActive); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	if err := s.DB.Omit("Apps").Save(device).Error; err != nil {
		http.Error(w, "Failed to update device", http.StatusInternalServerError)
		return
	}

	// Notify Device (Websocket)
	s.Broadcaster.Notify(device.ID, nil)

	// Notify Dashboard
	user := GetUser(r)
	s.invalidateDeviceAppRendersIfModeChanged(r.Context(), device, modeSnapshotBefore)
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(s.toDevicePayload(device)); err != nil {
		slog.Error("Failed to encode device", "error", err)
	}
}

// InstallationUpdate represents the updatable fields for an app installation via API.
type InstallationUpdate struct {
	Enabled           *bool `json:"enabled"`
	Pinned            *bool `json:"pinned"`
	RenderIntervalMin *int  `json:"renderIntervalMin"`
	DisplayTimeSec    *int  `json:"displayTimeSec"`

	// Schedule fields
	StartTime *string   `json:"startTime"`
	EndTime   *string   `json:"endTime"`
	Days      *[]string `json:"days"`

	// Recurrence fields
	UseCustomRecurrence *bool                `json:"useCustomRecurrence"`
	RecurrenceType      *data.RecurrenceType `json:"recurrenceType"`
	RecurrenceInterval  *int                 `json:"recurrenceInterval"`
	RecurrencePattern   *map[string]any      `json:"recurrencePattern"`
	RecurrenceStartDate *string              `json:"recurrenceStartDate"`
	RecurrenceEndDate   *string              `json:"recurrenceEndDate"`

	// Render behavior
	AutoPin                  *bool   `json:"autoPin"`
	ColorFilter              *string `json:"colorFilter"`       // "" or "inherit" clears
	ShowFullAnimation        *string `json:"showFullAnimation"` // "auto" clears; else a bool
	NotificationSound        *string `json:"notificationSound"`
	NotificationSoundTrigger *string `json:"notificationSoundTrigger"`

	// App config, matching what the config page already stores. Write-only:
	// GET never returns it, because it commonly holds API keys and OAuth
	// tokens. Replaces the whole map, as the config page does -- there is no
	// per-key merge.
	Config *map[string]any `json:"config"`
}

// handlePatchInstallation updates app installation settings (enabled, sound, timing) via the API.
func (s *Server) handlePatchInstallation(w http.ResponseWriter, r *http.Request) {
	iname := r.PathValue("iname")

	device := GetDevice(r)

	app := device.GetApp(iname)
	if app == nil {
		// Fall back to resolving pushed apps by their user-supplied
		// installationID, matching handleDeleteInstallationAPI's behavior.
		app = device.GetPushedApp(iname)
	}
	if app == nil {
		http.Error(w, "App not found", http.StatusNotFound)
		return
	}

	var update InstallationUpdate
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if update.RenderIntervalMin != nil {
		app.UInterval = *update.RenderIntervalMin
	}
	if update.DisplayTimeSec != nil {
		app.DisplayTime = *update.DisplayTimeSec
	}

	// Schedule fields
	if update.StartTime != nil {
		if *update.StartTime == "" {
			app.StartTime = nil
		} else {
			parsed, err := parseTimeInput(*update.StartTime)
			if err != nil {
				http.Error(w, fmt.Sprintf("Invalid startTime: %v", err), http.StatusBadRequest)
				return
			}
			app.StartTime = &parsed
		}
	}
	if update.EndTime != nil {
		if *update.EndTime == "" {
			app.EndTime = nil
		} else {
			parsed, err := parseTimeInput(*update.EndTime)
			if err != nil {
				http.Error(w, fmt.Sprintf("Invalid endTime: %v", err), http.StatusBadRequest)
				return
			}
			app.EndTime = &parsed
		}
	}
	if update.Days != nil {
		for _, day := range *update.Days {
			switch day {
			case "monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday":
				// valid
			default:
				http.Error(w, fmt.Sprintf("Invalid day: %s", day), http.StatusBadRequest)
				return
			}
		}
		app.Days = *update.Days
	}

	// Recurrence fields
	if update.UseCustomRecurrence != nil {
		app.UseCustomRecurrence = *update.UseCustomRecurrence
	}
	if update.RecurrenceType != nil {
		switch *update.RecurrenceType {
		case data.RecurrenceDaily, data.RecurrenceWeekly, data.RecurrenceMonthly, data.RecurrenceYearly:
			app.RecurrenceType = *update.RecurrenceType
		default:
			http.Error(w, "Invalid recurrenceType", http.StatusBadRequest)
			return
		}
	}
	if update.RecurrenceInterval != nil {
		app.RecurrenceInterval = *update.RecurrenceInterval
	}
	if update.RecurrencePattern != nil {
		app.RecurrencePattern = *update.RecurrencePattern
	}
	if update.RecurrenceStartDate != nil {
		if *update.RecurrenceStartDate == "" {
			app.RecurrenceStartDate = nil
		} else {
			if _, err := time.Parse("2006-01-02", *update.RecurrenceStartDate); err != nil {
				http.Error(w, "Invalid recurrenceStartDate: must be YYYY-MM-DD", http.StatusBadRequest)
				return
			}
			app.RecurrenceStartDate = update.RecurrenceStartDate
		}
	}
	if update.RecurrenceEndDate != nil {
		if *update.RecurrenceEndDate == "" {
			app.RecurrenceEndDate = nil
		} else {
			if _, err := time.Parse("2006-01-02", *update.RecurrenceEndDate); err != nil {
				http.Error(w, "Invalid recurrenceEndDate: must be YYYY-MM-DD", http.StatusBadRequest)
				return
			}
			app.RecurrenceEndDate = update.RecurrenceEndDate
		}
	}

	// Render behavior
	if update.AutoPin != nil {
		app.AutoPin = *update.AutoPin
	}
	if update.ColorFilter != nil {
		switch *update.ColorFilter {
		case "", string(data.ColorFilterInherit):
			app.ColorFilter = nil
		default:
			if !s.isValidColorFilter(*update.ColorFilter) {
				http.Error(w, "Invalid colorFilter", http.StatusBadRequest)
				return
			}
			val := data.ColorFilter(*update.ColorFilter)
			app.ColorFilter = &val
		}
	}
	if update.ShowFullAnimation != nil {
		switch *update.ShowFullAnimation {
		case "", "auto":
			app.ShowFullAnimation = nil
		default:
			val, err := strconv.ParseBool(*update.ShowFullAnimation)
			if err != nil {
				http.Error(w, `Invalid showFullAnimation: want "auto", "true" or "false"`, http.StatusBadRequest)
				return
			}
			app.ShowFullAnimation = &val
		}
	}
	if update.NotificationSound != nil {
		clean := strings.TrimSpace(*update.NotificationSound)
		if clean == "" || clean == "none" {
			app.NotificationSound = nil
			app.NotificationSoundTrigger = ""
		} else {
			app.NotificationSound = &clean
			if app.NotificationSoundTrigger == "" {
				app.NotificationSoundTrigger = "every_display"
			}
		}
	}
	if update.NotificationSoundTrigger != nil {
		if app.NotificationSound == nil {
			app.NotificationSoundTrigger = ""
		} else if *update.NotificationSoundTrigger == "every_display" || *update.NotificationSoundTrigger == "every_render" {
			app.NotificationSoundTrigger = "every_display"
		} else if *update.NotificationSoundTrigger == "on_change" || *update.NotificationSoundTrigger == "app_request" {
			app.NotificationSoundTrigger = *update.NotificationSoundTrigger
		} else {
			app.NotificationSoundTrigger = ""
		}
	}

	if update.Config != nil {
		// The first render may have failed while waiting for configuration.
		// Let rotation retry with the new settings on the app's next turn.
		if !app.Pushed && !isConfigEqual(*update.Config, app.Config) {
			app.LastRender = time.Time{}
		}
		app.Config = *update.Config
	}

	// Side effects last. Everything above either validates or stages an
	// in-memory change, so a request carrying one good field and one bad one
	// returns 400 without having deleted a render or repinned the device.
	if update.Enabled != nil {
		app.Enabled = *update.Enabled
		if app.Enabled {
			// Reset LastRender when app is enabled
			app.LastRender = time.Time{}
		}
	}
	if update.Pinned != nil {
		if *update.Pinned {
			device.PinnedApp = &app.Iname
		} else if device.PinnedApp != nil && *device.PinnedApp == app.Iname {
			device.PinnedApp = nil
		}
	}

	// The pin lives on the device row and everything else on the app row, so
	// write both in one transaction rather than letting a failed app save
	// leave the pin moved.
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if update.Pinned != nil {
			var pinned any
			if device.PinnedApp != nil {
				pinned = *device.PinnedApp
			}
			if _, err := gorm.G[data.Device](tx).Where("id = ?", device.ID).Update(r.Context(), "pinned_app", pinned); err != nil {
				return fmt.Errorf("update device pin status: %w", err)
			}
		}
		return tx.Save(app).Error
	}); err != nil {
		slog.Error("Failed to update installation", "device_id", device.ID, "iname", app.Iname, "error", err)
		http.Error(w, "Failed to update app", http.StatusInternalServerError)
		return
	}

	// Render cleanup is post-commit reconciliation: deleting an app's webp
	// files cannot be rolled back, so it waits until the disable is durable.
	// A failure here leaves stale files, not a wrong app state, so it logs
	// rather than failing a request that already succeeded.
	if update.Enabled != nil && !app.Enabled {
		s.removeAppRenders(device.ID, app.Iname)
	}

	// Notify Dashboard
	user := GetUser(r)
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.Header().Set("Content-Type", "application/json")
	// Respond with the same shape GET returns. This used to encode data.App
	// directly, which carried the app's whole config -- API keys and OAuth
	// tokens included -- back out over the wire, contradicting the omission
	// of config from the GET payload.
	if err := json.NewEncoder(w).Encode(s.toAppPayload(device, app)); err != nil {
		slog.Error("Failed to encode app", "error", err)
	}
}

// removeAppRenders deletes the rendered webp files belonging to an
// installation, both the timestamped renders and any pushed image.
func (s *Server) removeAppRenders(deviceID, iname string) {
	// iname becomes part of a filename here. Every app the UI and the API
	// create gets a server-generated numeric iname, but handleImportDeviceConfig
	// stores whatever an uploaded config carries, so all access goes through
	// the device image root.
	root, err := s.openDeviceImageRoot(deviceID)
	if err != nil {
		slog.Error("Failed to open device webp directory for app disable cleanup", "device_id", deviceID, "error", err)
		return
	}
	defer func() { _ = root.Close() }()

	removeAppWebps(root, iname)

	// Also check for pushed webp files
	if err := root.Remove(pushedWebpName(iname)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Error("Failed to remove pushed webp file on app disable", "device_id", deviceID, "iname", iname, "error", err)
	}
}

func (s *Server) handleDeleteInstallationAPI(w http.ResponseWriter, r *http.Request) {
	installID := filepath.Base(r.PathValue("iname"))

	device := GetDevice(r)

	// First try to find the app by iname (server-generated ID)
	app, err := gorm.G[data.App](s.DB).Where("device_id = ? AND iname = ?", device.ID, installID).First(r.Context())
	if err != nil {
		// If not found by iname, try to find by installationID (stored in path as "pushed:{installationID}")
		app, err = gorm.G[data.App](s.DB).Where("device_id = ? AND path = ?", device.ID, "pushed:"+installID).First(r.Context())
		if err != nil {
			http.Error(w, "App not found", http.StatusNotFound)
			return
		}
	}

	// Open the image root first so a failure leaves the app in place to retry.
	webpRoot, err := s.openDeviceImageRoot(device.ID)
	if err != nil {
		slog.Error("Failed to open device webp directory for app delete cleanup", "device_id", device.ID, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer func() { _ = webpRoot.Close() }()

	// Delete the app
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := deleteOAuthTokensForApp(r.Context(), tx, &app); err != nil {
			return err
		}
		_, err := gorm.G[data.App](tx).Where("id = ?", app.ID).Delete(r.Context())
		return err
	}); err != nil {
		http.Error(w, "Failed to delete app", http.StatusInternalServerError)
		return
	}

	// Clean up files using the actual iname
	// Clean up pushed app image if applicable
	if app.Pushed && app.Path != nil && strings.HasPrefix(*app.Path, "pushed:") {
		pushedName := appWebpName(&app)
		if err := webpRoot.Remove(pushedName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("Failed to remove pushed webp file", "device_id", device.ID, "name", pushedName, "error", err)
		}
	}

	removeAppWebps(webpRoot, app.Iname)
	s.cleanupAppChunks(device.ID, &app)
	s.invalidateAppChunks(device.ID, app.Iname)

	// Notify Dashboard
	user := GetUser(r)
	s.notifyDashboard(user.Username, WSEvent{Type: "apps_changed", DeviceID: device.ID})

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("App deleted.")); err != nil {
		slog.Error("Failed to write response", "error", err)
	}
}

func (s *Server) handleRebootDeviceAPI(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	if err := s.sendRebootCommand(r.Context(), device.ID); err != nil {
		slog.Error("Failed to send reboot command", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("Reboot command sent.")); err != nil {
		slog.Error("Failed to write response", "error", err)
	}
}

// FirmwareSettingsUpdate represents the updatable firmware settings via API.
type FirmwareSettingsUpdate struct {
	SkipDisplayVersion *bool   `json:"skipDisplayVersion"`
	SkipBootAnimation  *bool   `json:"skipBootAnimation"`
	PreferIPv6         *bool   `json:"preferIPv6"`
	APMode             *bool   `json:"apMode"`
	SwapColors         *bool   `json:"swapColors"`
	Clock8MHz          *bool   `json:"clock8MHz"`
	ColorOrder         *string `json:"colorOrder"`
	DisableTouch       *bool   `json:"disableTouch"`
	TouchBeep          *bool   `json:"touchBeep"`
	StartupSound       *bool   `json:"startupSound"`
	WifiPowerSave      *int    `json:"wifiPowerSave"`
	ImageURL           *string `json:"imageUrl"`
	Hostname           *string `json:"hostname"`
	SNTPServer         *string `json:"sntpServer"`
	SyslogAddr         *string `json:"syslogAddr"`
}

// handleUpdateFirmwareSettingsAPI updates network and logging firmware settings via the API.
func (s *Server) handleUpdateFirmwareSettingsAPI(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	var update FirmwareSettingsUpdate
	if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	payload := make(map[string]any)

	if update.SkipDisplayVersion != nil {
		payload["skip_display_version"] = *update.SkipDisplayVersion
	}
	if update.SkipBootAnimation != nil {
		payload["skip_boot_animation"] = *update.SkipBootAnimation
	}
	if update.PreferIPv6 != nil {
		payload["prefer_ipv6"] = *update.PreferIPv6
	}
	if update.APMode != nil {
		payload["ap_mode"] = *update.APMode
	}
	if update.SwapColors != nil {
		payload["swap_colors"] = *update.SwapColors
	}
	if update.Clock8MHz != nil {
		payload["clock_8mhz"] = *update.Clock8MHz
	}
	if update.ColorOrder != nil {
		order, ok := normalizeColorOrder(*update.ColorOrder)
		if !ok {
			http.Error(w, "Invalid colorOrder", http.StatusBadRequest)
			return
		}
		payload["color_order"] = order
	}
	if update.DisableTouch != nil {
		payload["disable_touch"] = *update.DisableTouch
	}
	if update.TouchBeep != nil {
		payload["touch_beep"] = *update.TouchBeep
	}
	if update.StartupSound != nil {
		payload["startup_sound"] = *update.StartupSound
		device.Info.StartupSound = update.StartupSound
		if err := s.DB.Model(&data.Device{ID: device.ID}).Update("info", device.Info).Error; err != nil {
			slog.Error("Failed to update device info in DB", "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
	}
	if update.WifiPowerSave != nil {
		payload["wifi_power_save"] = *update.WifiPowerSave
	}
	if update.ImageURL != nil {
		payload["image_url"] = *update.ImageURL
	}
	if update.Hostname != nil {
		payload["hostname"] = *update.Hostname
	}
	if update.SNTPServer != nil {
		payload["sntp_server"] = *update.SNTPServer
	}
	if update.SyslogAddr != nil {
		payload["syslog_addr"] = *update.SyslogAddr
	}

	if len(payload) == 0 {
		http.Error(w, "No settings provided", http.StatusBadRequest)
		return
	}

	if err := s.sendFirmwareSettingsCommand(r.Context(), device.ID, payload); err != nil {
		slog.Error("Failed to send firmware settings command", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("Firmware settings updated.")); err != nil {
		slog.Error("Failed to write response", "error", err)
	}
}

// qualifyAppSound resolves sound identifiers, adding app prefixes only for non-default, non-custom, non-URL sounds.
func (s *Server) qualifyAppSound(appID, soundID string) string {
	if appID == "" || soundID == "" || strings.Contains(soundID, ":") ||
		strings.HasPrefix(soundID, "http://") || strings.HasPrefix(soundID, "https://") {
		return soundID
	}
	for _, def := range DefaultNotificationSounds {
		if strings.EqualFold(soundID, def.Name) || soundID == strings.TrimPrefix(def.ID, "default:") {
			return soundID
		}
	}
	if s != nil && s.customSoundExists(soundID) {
		return soundID
	}
	return fmt.Sprintf("app:%s:%s", appID, soundID)
}

// handleTriggerSoundAPI handles programmatic sound playback requests via the /v0/devices/{id}/sound API.
func (s *Server) handleTriggerSoundAPI(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	// Limit JSON request body size to 1MB
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	var payload struct {
		Sound string `json:"sound"`
		URL   string `json:"url"`
		AppID string `json:"app_id"`
		App   string `json:"app"`
	}

	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	target := payload.Sound
	if payload.URL != "" {
		target = payload.URL
	}
	appID := payload.AppID
	if appID == "" {
		appID = payload.App
	}
	target = s.qualifyAppSound(appID, target)

	if target == "" {
		http.Error(w, "sound or url is required", http.StatusBadRequest)
		return
	}

	baseURL := s.GetDeviceBaseURL(device)
	if device.IsMuted() {
		http.Error(w, "Device is muted", http.StatusConflict)
		return
	}
	resolvedPayload := s.ResolveSoundPayload(device, baseURL, target)
	if resolvedPayload == "" {
		if device.GetAudioCapability() == data.AudioCapNone {
			http.Error(w, "Device audio capability is disabled or none", http.StatusBadRequest)
		} else {
			http.Error(w, "Sound not found or not playable on this device", http.StatusBadRequest)
		}
		return
	}

	if err := s.TriggerDeviceSound(r.Context(), device, target, baseURL); err != nil {
		slog.Error("Failed to trigger device sound via API", "device", device.ID, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"device":  device.ID,
		"sound":   target,
		"payload": resolvedPayload,
	}); err != nil {
		slog.Error("Failed to encode trigger sound response", "error", err)
	}
}

// handleFirmwareReleaseNotesAPI returns locally cached firmware release notes for a device.
func (s *Server) handleFirmwareReleaseNotesAPI(w http.ResponseWriter, r *http.Request) {
	device := GetDevice(r)

	version := r.URL.Query().Get("version")
	if version == "" {
		version = s.latestStableAPIFirmwareVersionForDevice(device)
		if version == "" {
			http.Error(w, "No firmware release available for this device", http.StatusNotFound)
			return
		}
	} else if !validAPIFirmwareVersion(version) {
		http.Error(w, "Invalid firmware version", http.StatusBadRequest)
		return
	}

	if _, ok := s.deviceHasFirmwareBinary(device, version); !ok {
		http.Error(w, "Firmware version not found for this device", http.StatusNotFound)
		return
	}

	info := s.readCachedFirmwareReleaseInfoForDevice(device, version)
	if info == nil {
		http.Error(w, "Release notes not cached for this version", http.StatusNotFound)
		return
	}

	resp := FirmwareReleaseNotesPayload{
		Version: version,
		Name:    info.Name,
		Body:    truncateUTF8(info.Body, maxAPIReleaseNotesBodyBytes),
		URL:     safeHTTPSURL(info.HTMLURL),
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Error("Failed to encode firmware release notes JSON", "error", err)
	}
}

// handleTriggerOTAAPI queues a server-cached official firmware OTA update for a device.
func (s *Server) handleTriggerOTAAPI(w http.ResponseWriter, r *http.Request) {
	user := GetUser(r)
	device := GetDevice(r)

	var req TriggerOTARequest
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || mediaType != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
	}

	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Failed to read request body", http.StatusBadRequest)
			return
		}

		if len(bytes.TrimSpace(rawBody)) > 0 {
			if r.Header.Get("Content-Type") == "" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
			dec := json.NewDecoder(bytes.NewReader(rawBody))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				http.Error(w, "Invalid JSON", http.StatusBadRequest)
				return
			}
			if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				http.Error(w, "Invalid JSON", http.StatusBadRequest)
				return
			}
		}
	}

	if !device.OTACapable() {
		slog.Warn("Rejected API OTA request: device not OTA-capable",
			"username", user.Username, "device", device.ID, "remote_addr", r.RemoteAddr)
		http.Error(w, "Device does not support OTA updates", http.StatusUnprocessableEntity)
		return
	}

	version := strings.TrimSpace(req.Version)
	if version == "" {
		version = s.latestStableAPIFirmwareVersionForDevice(device)
		if version == "" {
			http.Error(w, "No firmware available for this device", http.StatusNotFound)
			return
		}
	} else if !validAPIFirmwareVersion(version) {
		slog.Warn("Rejected API OTA request: invalid version",
			"username", user.Username, "device", device.ID, "target_version", version, "remote_addr", r.RemoteAddr)
		http.Error(w, "Invalid firmware version", http.StatusBadRequest)
		return
	}

	binName, ok := s.deviceHasFirmwareBinary(device, version)
	if !ok {
		slog.Warn("Rejected API OTA request: binary not available",
			"username", user.Username, "device", device.ID, "target_version", version, "remote_addr", r.RemoteAddr)
		http.Error(w, "Firmware binary not available for this device", http.StatusNotFound)
		return
	}

	installed := installedFirmwareVersion(device)
	if !req.Force && installed != "" && semver.Compare(version, installed) <= 0 {
		slog.Info("Rejected API OTA request: version not newer than installed",
			"username", user.Username, "device", device.ID,
			"installed_version", installed, "target_version", version, "remote_addr", r.RemoteAddr)
		http.Error(w, "Target firmware version is not newer than installed version; pass force=true to override", http.StatusConflict)
		return
	}

	baseURL, ok := deviceTrustedOTABaseURL(device)
	if !ok {
		slog.Warn("Rejected API OTA request: device has no trusted base URL",
			"username", user.Username, "device", device.ID, "remote_addr", r.RemoteAddr)
		http.Error(w, "Device has no reachable server URL configured for OTA", http.StatusUnprocessableEntity)
		return
	}

	urlPath := fmt.Sprintf("/static/firmware/releases/%s/%s", url.PathEscape(version), url.PathEscape(binName))
	updateURL := baseURL + urlPath

	if device.PendingUpdateURL != "" {
		slog.Info("Rejected API OTA request: update already pending",
			"username", user.Username, "device", device.ID, "remote_addr", r.RemoteAddr)
		http.Error(w, "An OTA update is already pending for this device", http.StatusConflict)
		return
	}

	reservedAt := time.Now()
	prev, hadPrev, retryAfter := s.reserveOTAAPICooldown(device.ID, reservedAt)
	if retryAfter > 0 {
		secs := max(1, int(retryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		slog.Warn("Rejected API OTA request: cooldown active",
			"username", user.Username, "device", device.ID, "retry_after_sec", secs, "remote_addr", r.RemoteAddr)
		http.Error(w, "OTA update recently triggered for this device; please wait before retrying", http.StatusTooManyRequests)
		return
	}

	alreadyPending, err := s.stagePendingOTA(r.Context(), device, updateURL)
	if err != nil {
		s.rollbackOTAAPICooldown(device.ID, reservedAt, prev, hadPrev)
		slog.Error("Failed to stage API OTA update", "device", device.ID, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if alreadyPending {
		s.rollbackOTAAPICooldown(device.ID, reservedAt, prev, hadPrev)
		slog.Info("Rejected API OTA request: update already pending",
			"username", user.Username, "device", device.ID, "remote_addr", r.RemoteAddr)
		http.Error(w, "An OTA update is already pending for this device", http.StatusConflict)
		return
	}

	slog.Info("OTA update triggered via API",
		"username", user.Username,
		"device", device.ID,
		"installed_version", installed,
		"target_version", version,
		"force", req.Force,
		"remote_addr", r.RemoteAddr,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	if err := json.NewEncoder(w).Encode(map[string]string{
		"status":  "queued",
		"device":  device.ID,
		"version": version,
	}); err != nil {
		slog.Error("Failed to encode OTA trigger response", "error", err)
	}
}

// SetupAPIRoutes registers all v0 REST API endpoints on the server router.
func (s *Server) SetupAPIRoutes() {
	// API v0 Group - authenticated with Middleware
	otaCSRF := http.NewCrossOriginProtection()
	s.Router.Handle("GET /v0/devices", s.APIAuthMiddleware(http.HandlerFunc(s.handleListDevices)))
	s.Router.Handle("GET /v0/devices/{id}", s.APIAuthMiddleware(s.RequireDevice(s.handleGetDevice)))
	s.Router.Handle("GET /v0/devices/{id}/firmware/release_notes", s.APIAuthMiddleware(s.RequireDevice(s.handleFirmwareReleaseNotesAPI)))
	s.Router.Handle("POST /v0/devices/{id}/ota", otaCSRF.Handler(s.APIAuthMiddleware(s.RequireUserAPIKeyHeader(s.RequireDevice(s.handleTriggerOTAAPI)))))
	s.Router.Handle("POST /v0/devices/{id}/sound", s.APIAuthMiddleware(s.RequireDevice(s.handleTriggerSoundAPI)))
	s.Router.Handle("POST /v0/devices/{id}/push", s.APIAuthMiddleware(s.RequireDevice(s.handlePushImage)))
	s.Router.Handle("POST /v0/devices/{id}/push_app", s.APIAuthMiddleware(s.RequireDevice(s.handlePushApp)))
	s.Router.Handle("POST /v0/devices/{id}/update_firmware_settings", s.APIAuthMiddleware(s.RequireDevice(s.handleUpdateFirmwareSettingsAPI)))
	s.Router.Handle("POST /v0/devices/{id}/reboot", s.APIAuthMiddleware(s.RequireDevice(s.handleRebootDeviceAPI)))
	s.Router.Handle("POST /v0/devices/{id}/installations", http.NewCrossOriginProtection().Handler(s.APIAuthMiddleware(s.RequireUserAPIKeyHeader(s.RequireDevice(s.handleCreateInstallation)))))
	s.Router.Handle("GET /v0/devices/{id}/installations", s.APIAuthMiddleware(s.RequireDevice(s.handleListInstallations)))
	s.Router.Handle("GET /v0/devices/{id}/installations/{iname}", s.APIAuthMiddleware(s.RequireDevice(s.handleGetInstallation)))
	s.Router.Handle("PATCH /v0/devices/{id}", s.APIAuthMiddleware(s.RequireDevice(s.handlePatchDevice)))
	s.Router.Handle("PATCH /v0/devices/{id}/installations/{iname}", s.APIAuthMiddleware(s.RequireDevice(s.handlePatchInstallation)))
	s.Router.Handle("DELETE /v0/devices/{id}/installations/{iname}", s.APIAuthMiddleware(s.RequireDevice(s.handleDeleteInstallationAPI)))
}
