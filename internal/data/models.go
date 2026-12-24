package data

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

// --- Enums & Value Types ---

const minOTAFirmwareVersion = "v1.4.6"
const minFirmwareFeaturesVersion = "v1.4.8"
const minColorOrderVersion = "v1.7.0"

type ThemePreference string

const (
	ThemeLight  ThemePreference = "light"
	ThemeDark   ThemePreference = "dark"
	ThemeSystem ThemePreference = "system"
)

type DeviceType int

const (
	DeviceUnknown DeviceType = iota
	DeviceTidbytGen1
	DeviceTidbytGen2
	DeviceTronbytS3
	DeviceTronbytS3Wide
	DeviceMatrixPortal
	DeviceMatrixPortalWS
	DeviceMatrixPortalSquare
	DeviceMatrixPortalWide
	DeviceWaveshareS3
	DeviceWaveshareS3Wide
	DevicePixoticker
	DeviceRaspberryPi
	DeviceRaspberryPiWide
	DeviceRaspberryPiSquare
	DeviceNiblet
	DeviceOther
)

var DeviceTypeToString = map[DeviceType]string{
	DeviceUnknown:            "unknown",
	DeviceTidbytGen1:         "tidbyt_gen1",
	DeviceTidbytGen2:         "tidbyt_gen2",
	DeviceTronbytS3:          "tronbyt_s3",
	DeviceTronbytS3Wide:      "tronbyt_s3_wide",
	DeviceMatrixPortal:       "matrixportal_s3",
	DeviceMatrixPortalWS:     "matrixportal_s3_waveshare",
	DeviceMatrixPortalSquare: "matrixportal_s3_square",
	DeviceMatrixPortalWide:   "matrixportal_s3_wide",
	DeviceWaveshareS3:        "waveshare_s3",
	DeviceWaveshareS3Wide:    "waveshare_s3_wide",
	DevicePixoticker:         "pixoticker",
	DeviceRaspberryPi:        "raspberrypi",
	DeviceRaspberryPiWide:    "raspberrypi_wide",
	DeviceRaspberryPiSquare:  "raspberrypi_square",
	DeviceNiblet:             "niblet",
	DeviceOther:              "other",
}

var StringToDeviceType = func() map[string]DeviceType {
	m := make(map[string]DeviceType)
	for dt, s := range DeviceTypeToString {
		m[s] = dt
	}
	return m
}()

// DefaultBrightnessScale is the system-wide default brightness scale (UI level 0-5 -> brightness percent)
// used when a device type has no type-specific default configured.
const DefaultBrightnessScale = "0,3,5,12,35,100"

// TidbytGen1BrightnessScale, TidbytGen2BrightnessScale, and S3BrightnessScale are the
// default brightness scales for the respective device families.
// Set max for Gen1 to 50 to hopefully safeguard against burnouts from high current.
const (
	TidbytGen1BrightnessScale = "0,1,15,25,35,50"
	TidbytGen2BrightnessScale = "0,3,8,16,35,100"
	S3BrightnessScale         = "0,1,8,12,35,100"
	NibletBrightnessScale     = "0,1,7,25,35,50"
)

// DeviceTypeDefaultBrightnessScale maps each device type to its default brightness scale
// (UI level 0-5 -> brightness percent 0-100). Devices that do not have their own custom
// scale fall back to their type's default.
var DeviceTypeDefaultBrightnessScale = map[DeviceType]string{
	DeviceUnknown:            S3BrightnessScale,
	DeviceTidbytGen1:         TidbytGen1BrightnessScale,
	DeviceTidbytGen2:         TidbytGen2BrightnessScale,
	DeviceTronbytS3:          S3BrightnessScale,
	DeviceTronbytS3Wide:      S3BrightnessScale,
	DeviceMatrixPortal:       S3BrightnessScale,
	DeviceMatrixPortalWS:     S3BrightnessScale,
	DeviceMatrixPortalSquare: S3BrightnessScale,
	DeviceMatrixPortalWide:   S3BrightnessScale,
	DeviceWaveshareS3:        S3BrightnessScale,
	DeviceWaveshareS3Wide:    S3BrightnessScale,
	DevicePixoticker:         S3BrightnessScale,
	DeviceRaspberryPi:        S3BrightnessScale,
	DeviceRaspberryPiWide:    S3BrightnessScale,
	DeviceRaspberryPiSquare:  S3BrightnessScale,
	DeviceNiblet:             NibletBrightnessScale,
	DeviceOther:              S3BrightnessScale,
}

// DefaultBrightnessScale returns the default brightness scale string for the device type,
// falling back to the system-wide default if the type has no specific value.
func (dt DeviceType) DefaultBrightnessScale() string {
	if s, ok := DeviceTypeDefaultBrightnessScale[dt]; ok && s != "" {
		return s
	}
	return DefaultBrightnessScale
}

// String returns the human-readable display name for the DeviceType.
func (dt DeviceType) String() string {
	switch dt {
	case DeviceTidbytGen1:
		return "Tidbyt Gen1"
	case DeviceTidbytGen2:
		return "Tidbyt Gen2"
	case DevicePixoticker:
		return "Pixoticker"
	case DeviceRaspberryPi:
		return "Raspberry Pi"
	case DeviceRaspberryPiWide:
		return "Raspberry Pi Wide"
	case DeviceRaspberryPiSquare:
		return "Raspberry Pi Square"
	case DeviceTronbytS3:
		return "Tronbyt S3"
	case DeviceTronbytS3Wide:
		return "Tronbyt S3 Wide"
	case DeviceMatrixPortal:
		return "MatrixPortal S3"
	case DeviceMatrixPortalWS:
		return "MatrixPortal S3 Waveshare"
	case DeviceMatrixPortalSquare:
		return "MatrixPortal S3 Square"
	case DeviceMatrixPortalWide:
		return "MatrixPortal S3 Wide"
	case DeviceWaveshareS3:
		return "Waveshare S3"
	case DeviceWaveshareS3Wide:
		return "Waveshare S3 Wide"
	case DeviceNiblet:
		return "Niblet"
	case DeviceOther:
		return "Other"
	default:
		return "Unknown"
	}
}

type AudioCapability string

const (
	AudioCapNone  AudioCapability = "none"
	AudioCapPiezo AudioCapability = "piezo"
	AudioCapFull  AudioCapability = "full"
)

// DefaultAudioCapability returns the default audio hardware capability for the device type.
func (dt DeviceType) DefaultAudioCapability() AudioCapability {
	switch dt {
	case DeviceTidbytGen2, DeviceNiblet:
		return AudioCapPiezo
	case DeviceRaspberryPi, DeviceRaspberryPiWide, DeviceRaspberryPiSquare:
		return AudioCapFull
	default:
		return AudioCapNone
	}
}

// HasSpeaker reports whether the device type has built-in audio hardware (e.g. Tidbyt Gen2 buzzer or Raspberry Pi audio).
func (dt DeviceType) HasSpeaker() bool {
	return dt.DefaultAudioCapability() != AudioCapNone
}

// SupportsAudio reports whether the device type can support audio capabilities
// (either built-in hardware or user-configured hardware on DIY boards).
// Closed commercial hardware lacking audio components (such as Tidbyt Gen 1 and Pixoticker) returns false.
func (dt DeviceType) SupportsAudio() bool {
	switch dt {
	case DeviceTidbytGen1, DevicePixoticker:
		return false
	default:
		return true
	}
}

// IsRaspberryPi reports whether the device type is a Raspberry Pi variant running Tronberry.
func (dt DeviceType) IsRaspberryPi() bool {
	switch dt {
	case DeviceRaspberryPi, DeviceRaspberryPiWide, DeviceRaspberryPiSquare:
		return true
	default:
		return false
	}
}

// Slug returns the URL-friendly slug for the DeviceType.
func (dt DeviceType) Slug() string {
	if s, ok := DeviceTypeToString[dt]; ok {
		return s
	}
	return "other"
}

func (dt DeviceType) Value() (driver.Value, error) {
	return dt.Slug(), nil
}

func (dt *DeviceType) Scan(value any) error {
	if value == nil {
		*dt = DeviceOther
		return nil
	}

	var s string
	switch v := value.(type) {
	case []byte:
		s = string(v)
	case string:
		s = v
	default:
		return errors.New("failed to scan DeviceType")
	}

	if val, ok := StringToDeviceType[s]; ok {
		*dt = val
	} else {
		*dt = DeviceOther
	}
	return nil
}

func (dt DeviceType) MarshalJSON() ([]byte, error) {
	return json.Marshal(dt.Slug())
}

func (dt *DeviceType) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if val, ok := StringToDeviceType[s]; ok {
		*dt = val
	} else {
		*dt = DeviceOther // Fallback for unknown strings
	}
	return nil
}

type ProtocolType string

const (
	ProtocolHTTP ProtocolType = "HTTP"
	ProtocolWS   ProtocolType = "WS"
)

func (p ProtocolType) String() string {
	return string(p)
}

func (p ProtocolType) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(p))
}

func (p *ProtocolType) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	*p = ProtocolType(strings.ToUpper(s))

	return nil
}

type RecurrenceType string

const (
	RecurrenceDaily   RecurrenceType = "daily"
	RecurrenceWeekly  RecurrenceType = "weekly"
	RecurrenceMonthly RecurrenceType = "monthly"
	RecurrenceYearly  RecurrenceType = "yearly"
)

type Brightness int

// Value implements the driver.Valuer interface for database storage.
func (b Brightness) Value() (driver.Value, error) {
	return int64(b), nil
}

func (b *Brightness) Scan(value any) error {
	if value == nil {
		*b = 0
		return nil
	}
	switch v := value.(type) {
	case int64:
		*b = Brightness(v)
	case int:
		*b = Brightness(v)
	case int32:
		*b = Brightness(v)
	case float64:
		*b = Brightness(v)
	case []byte:
		i, err := strconv.Atoi(string(v))
		if err != nil {
			return err
		}
		*b = Brightness(i)
	case string:
		i, err := strconv.Atoi(v)
		if err != nil {
			return err
		}
		*b = Brightness(i)
	default:
		return errors.New("failed to scan Brightness")
	}
	return nil
}

// Percent returns brightness as 0.0-1.0.
func (b Brightness) Percent() float64 {
	if b < 0 {
		return 0.0
	}
	if b > 100 {
		return 1.0
	}
	return float64(b) / 100.0
}

// Uint8 returns brightness as 0-255.
func (b Brightness) Uint8() uint8 {
	return uint8(b.Percent() * 255.0)
}

// UIScale returns 0-5.
func (b Brightness) UIScale(customScale map[int]int) int {
	v := int(b)
	if customScale != nil {
		// Use custom scale
		// Sort keys to find brackets
		keys := make([]int, 0, len(customScale))
		for k := range customScale {
			keys = append(keys, k)
		}
		sort.Ints(keys)

		// Create pairs for sorting by percent value
		type scalePair struct {
			Level   int
			Percent int
		}
		pairs := make([]scalePair, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, scalePair{k, customScale[k]})
		}
		// Sort by percent
		sort.Slice(pairs, func(i, j int) bool {
			return pairs[i].Percent < pairs[j].Percent
		})

		for i := range pairs {
			level := pairs[i].Level
			percent := pairs[i].Percent

			if i == len(pairs)-1 {
				return level
			}
			nextPercent := pairs[i+1].Percent
			midpoint := (percent + nextPercent) / 2
			if v <= midpoint {
				return level
			}
		}
		if len(pairs) > 0 {
			return pairs[len(pairs)-1].Level
		}
		return 5 // Fallback
	}

	// Default scale
	if v <= 0 {
		return 0
	}
	if v <= 3 {
		return 1
	}
	if v <= 5 {
		return 2
	}
	if v <= 12 {
		return 3
	}
	if v <= 35 {
		return 4
	}
	return 5
}

// BrightnessFromUIScale converts a UI scale value (0-5) to Brightness percentage.
func BrightnessFromUIScale(uiValue int, customScale map[int]int) Brightness {
	if customScale != nil {
		if val, ok := customScale[uiValue]; ok {
			return Brightness(val)
		}
		return Brightness(20) // Default if not found in custom scale
	}

	lookup := map[int]int{
		0: 0,
		1: 3,
		2: 5,
		3: 12,
		4: 35,
		5: 100,
	}
	if val, ok := lookup[uiValue]; ok {
		return Brightness(val)
	}
	return Brightness(20) // Default
}

// ParseCustomBrightnessScale parses a comma-separated string into a map.
func ParseCustomBrightnessScale(scaleStr string) map[int]int {
	if scaleStr == "" {
		return nil
	}
	parts := strings.Split(scaleStr, ",")
	if len(parts) != 6 {
		return nil
	}

	result := make(map[int]int)
	for i, p := range parts {
		val, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || val < 0 || val > 100 {
			return nil
		}
		result[i] = val
	}
	return result
}

type ColorFilter string

const (
	ColorFilterInherit    ColorFilter = "inherit"
	ColorFilterNone       ColorFilter = "none"
	ColorFilterDimmed     ColorFilter = "dimmed"
	ColorFilterRedshift   ColorFilter = "redshift"
	ColorFilterWarm       ColorFilter = "warm"
	ColorFilterSunset     ColorFilter = "sunset"
	ColorFilterSepia      ColorFilter = "sepia"
	ColorFilterVintage    ColorFilter = "vintage"
	ColorFilterDusk       ColorFilter = "dusk"
	ColorFilterCool       ColorFilter = "cool"
	ColorFilterBlackWhite ColorFilter = "bw"
	ColorFilterIce        ColorFilter = "ice"
	ColorFilterMoonlight  ColorFilter = "moonlight"
	ColorFilterNeon       ColorFilter = "neon"
	ColorFilterPastel     ColorFilter = "pastel"
)

// DeviceLocation stores lat/lng and timezone.
type DeviceLocation struct {
	Description string  `json:"description"`
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	Locality    string  `json:"locality"`
	PlaceID     string  `json:"place_id"`
	Timezone    string  `json:"timezone"`
}

func (l DeviceLocation) Value() (driver.Value, error) {
	return json.Marshal(l)
}

func (l *DeviceLocation) Scan(value any) error {
	if value == nil {
		return nil
	}
	var bytes []byte
	switch v := value.(type) {
	case []byte:
		bytes = v
	case string:
		bytes = []byte(v)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
	return json.Unmarshal(bytes, l)
}

// DeviceInfo stores firmware and protocol details.
type DeviceInfo struct {
	FirmwareVersion    string       `json:"firmware_version"`
	FirmwareType       string       `json:"firmware_type"`
	ProtocolVersion    *int         `json:"protocol_version"`
	MACAddress         string       `json:"mac_address"`
	ProtocolType       ProtocolType `json:"protocol_type"`
	SSID               *string      `json:"ssid"`
	WifiPowerSave      *int         `json:"wifi_power_save"`
	SkipDisplayVersion *bool        `json:"skip_display_version"`
	SkipBootAnimation  *bool        `json:"skip_boot_animation"`
	APMode             *bool        `json:"ap_mode"`
	PreferIPv6         *bool        `json:"prefer_ipv6"`
	SwapColors         *bool        `json:"swap_colors"`
	Clock8MHz          *bool        `json:"clock_8mhz"`
	ColorOrder         *string      `json:"color_order"`
	DisableTouch       *bool        `json:"disable_touch"`
	TouchBeep          *bool        `json:"touch_beep"`
	StartupSound       *bool        `json:"startup_sound"`
	ImageURL           *string      `json:"image_url"`
	Hostname           *string      `json:"hostname"`
	SNTPServer         *string      `json:"sntp_server"`
	SyslogAddr         *string      `json:"syslog_addr"`
	// MaxChunkSize is the largest WebP chunk, in bytes, the device reported it
	// can take. It can only lower the limit for the device type.
	MaxChunkSize *int `json:"max_chunk_size"`
}

func (i DeviceInfo) Value() (driver.Value, error) {
	return json.Marshal(i)
}

func (i *DeviceInfo) Scan(value any) error {
	if value == nil {
		return nil
	}
	var bytes []byte
	switch v := value.(type) {
	case []byte:
		bytes = v
	case string:
		bytes = []byte(v)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
	return json.Unmarshal(bytes, i)
}

// JSONMap is a helper for storing arbitrary JSON in the DB.
type JSONMap map[string]any

func (j JSONMap) Value() (driver.Value, error) {
	return json.Marshal(j)
}

func (j *JSONMap) Scan(value any) error {
	if value == nil {
		*j = nil
		return nil
	}
	var bytes []byte
	switch v := value.(type) {
	case []byte:
		bytes = v
	case string:
		bytes = []byte(v)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
	return json.Unmarshal(bytes, j)
}

// StringSlice is a helper for storing []string as JSON.
type StringSlice []string

func (s StringSlice) Value() (driver.Value, error) {
	return json.Marshal(s)
}

func (s *StringSlice) Scan(value any) error {
	if value == nil {
		*s = nil
		return nil
	}
	var bytes []byte
	switch v := value.(type) {
	case []byte:
		bytes = v
	case string:
		bytes = []byte(v)
	default:
		return errors.New("type assertion to []byte or string failed")
	}
	return json.Unmarshal(bytes, s)
}

// --- Models ---

type User struct {
	Username        string          `gorm:"primaryKey"       json:"username"`
	Password        string          `json:"-"`
	Email           *string         `gorm:"uniqueIndex"      json:"email"`
	IsAdmin         bool            `gorm:"default:false"    json:"is_admin"`
	APIKey          string          `gorm:"uniqueIndex"      json:"api_key"`
	ThemePreference ThemePreference `gorm:"default:'system'" json:"theme_preference"`
	SystemRepoURL   string          `json:"system_repo_url"`
	AppRepoURL      string          `json:"app_repo_url"`
	AddAppsToTop    bool            `gorm:"default:false"    json:"add_apps_to_top"`

	Devices        []Device             `gorm:"foreignKey:Username;references:Username" json:"devices"`
	Credentials    []WebAuthnCredential `gorm:"foreignKey:UserID;references:Username"   json:"credentials"`
	OIDCIdentities []OIDCIdentity       `gorm:"foreignKey:UserID;references:Username"   json:"oidc_identities"`
}

type WebAuthnCredential struct {
	ID              string `gorm:"primaryKey"                            json:"id"`
	UserID          string `gorm:"index"                                 json:"user_id"`
	User            User   `gorm:"foreignKey:UserID;references:Username" json:"-"`
	Name            string `json:"name"` // User-friendly name
	PublicKey       []byte `json:"public_key"`
	AttestationType string `json:"attestation_type"`
	Transport       string `json:"transport"`     // Comma-separated
	Flags           string `json:"flags"`         // Comma-separated keywords
	Authenticator   string `json:"authenticator"` // AAGUID
	SignCount       uint32 `json:"sign_count"`
	CloneWarning    bool   `json:"clone_warning"`
	BackupEligible  bool   `json:"backup_eligible"`
	BackupState     bool   `json:"backup_state"`
}

// OIDCIdentity links a local user to an OIDC identity.
type OIDCIdentity struct {
	ID        uint    `gorm:"primaryKey"`
	UserID    string  `gorm:"index"` // Foreign key to User.Username
	User      User    `gorm:"foreignKey:UserID;references:Username" json:"-"`
	Subject   string  `gorm:"uniqueIndex"` // OIDC subject claim
	Issuer    string  `gorm:"index"`       // OIDC issuer URL
	Email     *string // Cached from ID token
	CreatedAt time.Time
	UpdatedAt time.Time
}

// OAuthClient is an application registered with an OAuth2 provider by a user
// (for themselves) or an admin (shared with every user of the server). Apps
// declare the provider's endpoints in their schema; a client is offered to an
// app only when its IssuerKey matches the app's.
type OAuthClient struct {
	ID                    string    `gorm:"primaryKey"             json:"id"` // random hex, part of the redirect URI
	Name                  string    `json:"name"`
	OwnerUsername         string    `gorm:"index"                  json:"owner_username"`
	Shared                bool      `gorm:"default:false"          json:"shared"` // usable by every user; admins only
	AuthorizationEndpoint string    `json:"authorization_endpoint"`               // canonical form
	TokenEndpoint         string    `json:"token_endpoint"`                       // canonical form
	IssuerKey             string    `json:"issuer_key"`                           // not indexed: MySQL would cap an indexed string at 191 characters
	ClientID              string    `json:"client_id"`
	ClientSecret          Secret    `gorm:"type:text"              json:"-"` // write-only, empty for public clients
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

func (OAuthClient) TableName() string { return "oauth_clients" }

// OAuthTokenStatus says whether a stored OAuth token still works.
type OAuthTokenStatus string

const (
	OAuthTokenOK             OAuthTokenStatus = "ok"
	OAuthTokenReauthRequired OAuthTokenStatus = "reauth_required"
)

// OAuthToken is the token one app installation got for one of its OAuth2
// schema fields. It is kept out of App.Config: the server refreshes it and
// hands the app only the access token, at render time.
type OAuthToken struct {
	ID            uint   `gorm:"primaryKey"`
	AppID         uint   `gorm:"uniqueIndex:idx_oauth_token_app_field,priority:1"`
	FieldID       string `gorm:"uniqueIndex:idx_oauth_token_app_field,priority:2"`
	DeviceID      string `gorm:"index"` // with Iname, guards against a reused App ID
	Iname         string
	OAuthClientID string `gorm:"column:oauth_client_id;index"`
	AccessToken   Secret `gorm:"type:text"`
	RefreshToken  Secret `gorm:"type:text"`
	TokenType     string
	Expiry        *time.Time
	Scopes        string           // space-separated, as requested
	Status        OAuthTokenStatus `gorm:"default:'ok'"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (OAuthToken) TableName() string { return "oauth_tokens" }

type App struct {
	// Composite key might be better, but a surrogate ID is easier for GORM
	ID uint `gorm:"primaryKey" json:"id"`

	DeviceID string `gorm:"index:idx_device_order,priority:1;uniqueIndex:idx_device_iname,priority:1;type:string" json:"device_id"` // Foreign Key to Device
	Iname    string `gorm:"uniqueIndex:idx_device_iname,priority:2"                                               json:"iname"`     // Installation Name/ID (e.g. "123")

	Name                 string        `json:"name"`      // App Name (e.g. "Clock")
	UInterval            int           `json:"uinterval"` // Update Interval
	DisplayTime          int           `json:"display_time"`
	Notes                string        `json:"notes"`
	Enabled              bool          `json:"enabled"`
	Pushed               bool          `json:"pushed"`
	Order                int           `gorm:"index:idx_device_order,priority:2" json:"order"`
	LastRender           time.Time     `json:"last_render"`
	LastSuccessfulRender *time.Time    `json:"last_successful_render"`
	LastRenderDur        time.Duration `json:"last_render_dur"`
	Path                 *string       `json:"path"`
	StartTime            *string       `json:"start_time"`                                    // HH:MM
	EndTime              *string       `json:"end_time"`                                      // HH:MM
	Days                 StringSlice   `gorm:"type:text"                         json:"days"` // ["monday", "tuesday"]

	// Recurrence
	UseCustomRecurrence bool           `json:"use_custom_recurrence"`
	RecurrenceType      RecurrenceType `json:"recurrence_type"`
	RecurrenceInterval  int            `json:"recurrence_interval"`
	RecurrencePattern   JSONMap        `gorm:"type:text"             json:"recurrence_pattern"`
	RecurrenceStartDate *string        `json:"recurrence_start_date"` // YYYY-MM-DD
	RecurrenceEndDate   *string        `json:"recurrence_end_date"`   // YYYY-MM-DD

	Config                   JSONMap      `gorm:"type:text"                       json:"config"`
	EmptyLastRender          bool         `json:"empty_last_render"`
	RenderMessages           StringSlice  `gorm:"type:text"                       json:"render_messages"`
	AutoPin                  bool         `json:"auto_pin"`
	ColorFilter              *ColorFilter `json:"color_filter"`
	ShowFullAnimation        *bool        `json:"show_full_animation"`
	NotificationSound        *string      `json:"notification_sound"`
	NotificationSoundTrigger string       `json:"notification_sound_trigger"` // "every_display", "on_change" or "app_request"
	LastRenderHash           string       `json:"last_render_hash"`
	LastSoundAt              *time.Time   `json:"last_sound_at,omitempty"`
	LastSoundRequestID       string       `json:"last_sound_request_id,omitempty"` // last render.Root(sound_id) played for "app_request"
}

type Device struct {
	ID                     string      `gorm:"primaryKey"                          json:"id"` // 8-char hex
	Username               string      `gorm:"index"                               json:"username"`
	Name                   string      `json:"name"`
	Type                   DeviceType  `gorm:"type:text"                           json:"type"`
	APIKey                 string      `gorm:"uniqueIndex"                         json:"api_key"`
	ImgURL                 string      `json:"img_url"`
	WsURL                  string      `json:"ws_url"`
	Notes                  string      `json:"notes"`
	Brightness             Brightness  `gorm:"default:20"                          json:"brightness"` // 0-100
	CustomBrightnessScale  string      `json:"custom_brightness_scale"`
	NightModeEnabled       bool        `json:"night_mode_enabled"`
	NightModeApp           string      `json:"night_mode_app"`
	NightStart             string      `json:"night_start"` // HH:MM
	NightEnd               string      `json:"night_end"`   // HH:MM
	NightBrightness        Brightness  `gorm:"default:0"                           json:"night_brightness"`
	NightModeOverride      *bool       `json:"night_mode_override,omitempty"`
	NightModeOverrideUntil *time.Time  `json:"night_mode_override_until,omitempty"`
	DimModeEnabled         bool        `json:"dim_mode_enabled"`
	DimModeOverride        *bool       `json:"dim_mode_override,omitempty"`
	DimModeOverrideUntil   *time.Time  `json:"dim_mode_override_until,omitempty"`
	DimTime                *string     `json:"dim_time"`
	DimBrightness          *Brightness `json:"dim_brightness"`
	DefaultInterval        int         `gorm:"default:15"                          json:"default_interval"`

	// Sun-aware and independent night/dim boundaries. Unset parts fall back
	// to the HH:MM fields above as described on ModeSchedule; with both empty
	// the device behaves exactly as before.
	NightSchedule ModeSchedule `gorm:"type:text" json:"night_schedule"`
	DimSchedule   ModeSchedule `gorm:"type:text" json:"dim_schedule"`

	Timezone *string `json:"timezone"`
	Locale   *string `json:"locale"`

	// Location fields embedded directly or as JSON? Let's use embedded fields for queryability if needed,
	// but JSON is easier for migration. Let's use JSON for Location to match the complexity.
	Location DeviceLocation `gorm:"type:text" json:"location"` // Stores lat, lng, locality, etc.

	LastAppIndex        int        `json:"last_app_index"`
	DisplayingApp       *string    `json:"displaying_app"`
	PinnedApp           *string    `json:"pinned_app"`
	InterstitialEnabled bool       `json:"interstitial_enabled"`
	InterstitialApp     *string    `json:"interstitial_app"`
	LastSeen            *time.Time `json:"last_seen"`

	// DeviceInfo fields (FirmwareVersion etc)
	Info DeviceInfo `gorm:"type:text" json:"info"`

	ColorFilter      *ColorFilter `json:"color_filter"`
	NightColorFilter *ColorFilter `json:"night_color_filter"`
	DimColorFilter   *ColorFilter `json:"dim_color_filter"`

	// OTA
	SwapColors       bool   `json:"swap_colors"`
	RequireAPIKey    bool   `json:"require_api_key"`
	PendingUpdateURL string `json:"pending_update_url,omitempty"`

	// Audio
	AudioCapability *AudioCapability `gorm:"type:text"                   json:"audio_capability,omitempty"`
	Volume          int              `gorm:"default:100"                 json:"volume"`
	Muted           bool             `gorm:"default:false"               json:"muted"`
	NightModeMute   bool             `gorm:"default:false"               json:"night_mode_mute"`
	NightModeVolume *int             `json:"night_mode_volume,omitempty"`
	DimModeMute     bool             `gorm:"default:false"               json:"dim_mode_mute"`
	DimModeVolume   *int             `json:"dim_mode_volume,omitempty"`

	// HTTP device commands (delivered via /next response headers)
	PendingImageURL string `json:"pending_image_url,omitempty"`
	PendingReboot   bool   `json:"pending_reboot,omitempty"`
	PendingSound    string `json:"pending_sound,omitempty"`

	Apps []*App `gorm:"foreignKey:DeviceID;references:ID" json:"apps"`
}

func (dt DeviceType) Supports2x() bool {
	switch dt {
	case DeviceRaspberryPiWide, DeviceTronbytS3Wide, DeviceMatrixPortalWide, DeviceWaveshareS3Wide:
		return true
	default:
		return false
	}
}

// DefaultCanvasWidth and DefaultCanvasHeight are the classic Tidbyt canvas
// dimensions, used by every device type that does not define its own and when
// rendering without a device (catalog previews, for example).
const (
	DefaultCanvasWidth  = 64
	DefaultCanvasHeight = 32
)

// CanvasSize returns the logical canvas an app is rendered into for this device
// type, in app pixels. This is the size apps see through `canvas.size()`, before
// any 2x scaling — see Supports2x and DisplaySize.
func (dt DeviceType) CanvasSize() (width, height int) {
	switch dt {
	case DeviceRaspberryPiSquare, DeviceMatrixPortalSquare:
		return 64, 64
	default:
		return DefaultCanvasWidth, DefaultCanvasHeight
	}
}

// DisplaySize returns the physical panel dimensions of this device type, in
// panel pixels: the canvas size with 2x scaling applied where the type uses it.
func (dt DeviceType) DisplaySize() (width, height int) {
	width, height = dt.CanvasSize()
	if dt.Supports2x() {
		width *= 2
		height *= 2
	}
	return width, height
}

func (dt DeviceType) SupportsFirmware() bool {
	switch dt {
	case DeviceTidbytGen1, DeviceTidbytGen2, DevicePixoticker, DeviceTronbytS3, DeviceTronbytS3Wide, DeviceMatrixPortal, DeviceMatrixPortalWS, DeviceMatrixPortalSquare, DeviceMatrixPortalWide, DeviceWaveshareS3, DeviceWaveshareS3Wide, DeviceNiblet:
		return true
	default:
		return false
	}
}

// SupportsOTA reports whether the device type supports over-the-air firmware updates.
func (dt DeviceType) SupportsOTA() bool {
	switch dt {
	// DevicePixoticker is intentionally omitted (not enough flash memory)
	case DeviceTidbytGen1, DeviceTidbytGen2, DeviceTronbytS3, DeviceTronbytS3Wide, DeviceMatrixPortal, DeviceMatrixPortalWS, DeviceMatrixPortalSquare, DeviceMatrixPortalWide, DeviceWaveshareS3, DeviceWaveshareS3Wide, DeviceNiblet, DeviceRaspberryPi, DeviceRaspberryPiWide, DeviceRaspberryPiSquare:
		return true
	default:
		return false
	}
}

// FirmwareFilename returns the standard binary filename for the device type.
func (dt DeviceType) FirmwareFilename(swapColors bool) string {
	switch dt {
	case DeviceTidbytGen1:
		if swapColors {
			return "tidbyt-gen1_swap.bin"
		}
		return "tidbyt-gen1.bin"
	case DeviceTidbytGen2:
		return "tidbyt-gen2.bin"
	case DevicePixoticker:
		return "pixoticker.bin"
	case DeviceTronbytS3:
		return "tronbyt-S3.bin"
	case DeviceTronbytS3Wide:
		return "tronbyt-s3-wide.bin"
	case DeviceMatrixPortal:
		return "matrixportal-s3.bin"
	case DeviceMatrixPortalWS:
		return "matrixportal-s3-waveshare.bin"
	case DeviceMatrixPortalSquare:
		return "matrixportal-s3-square.bin"
	case DeviceMatrixPortalWide:
		return "matrixportal-s3-wide.bin"
	case DeviceWaveshareS3:
		return "waveshare-s3.bin"
	case DeviceWaveshareS3Wide:
		return "waveshare-s3-wide.bin"
	case DeviceNiblet:
		return "niblet.bin"
	case DeviceRaspberryPi, DeviceRaspberryPiWide, DeviceRaspberryPiSquare:
		return "tronberry"
	default:
		return ""
	}
}

func (dt DeviceType) MergedFilename(swapColors bool) string {
	switch dt {
	case DeviceTidbytGen1, DeviceTidbytGen2:
		return "tidbyt-gen1_merged.bin"
	case DeviceTronbytS3, DeviceTronbytS3Wide:
		return "tronbyt-S3_merged.bin"
	case DeviceNiblet:
		return "niblet_merged.bin"
	case DeviceMatrixPortal, DeviceMatrixPortalWS:
		return "matrixportal-s3_merged.bin"
	case DeviceMatrixPortalSquare:
		return "matrixportal-s3-square_merged.bin"
	case DeviceMatrixPortalWide:
		return "matrixportal-s3-wide_merged.bin"
	case DeviceWaveshareS3:
		return "waveshare-s3_merged.bin"
	case DeviceWaveshareS3Wide:
		return "waveshare-s3-wide_merged.bin"
	default:
		return ""
	}
}

// HasLocation reports whether the device has a usable saved location, as
// opposed to the zero-value DeviceLocation struct that exists before the user
// picks one. Needed because Go templates treat any struct value as truthy, so
// `{{ if .Device.Location }}` is always true even when the location is blank.
func (d *Device) HasLocation() bool {
	if d == nil {
		return false
	}
	l := d.Location
	return l.Timezone != "" || l.Description != "" || l.Locality != "" ||
		l.PlaceID != "" || l.Lat != 0 || l.Lng != 0
}

// HasTimezone reports whether the device has a usable timezone, either via the
// explicit Timezone override or the location's timezone. When false, schedule
// evaluation falls back to the server's local timezone.
func (d *Device) HasTimezone() bool {
	if d == nil {
		return false
	}
	if d.Timezone != nil && *d.Timezone != "" {
		return true
	}
	return d.Location.Timezone != ""
}

func (d *Device) GetTimezone() string {
	if d.Timezone != nil && *d.Timezone != "" {
		return *d.Timezone
	}
	if d.Location.Timezone != "" {
		return d.Location.Timezone
	}
	return "Local"
}

// GetLocation returns the *time.Location for GetTimezone, falling back to the
// server's local timezone if that name cannot be loaded.
func (d Device) GetLocation() *time.Location {
	if loc, err := time.LoadLocation(d.GetTimezone()); err == nil {
		return loc
	}
	return time.Local
}

func (d Device) getNightScheduleBounds() (string, string) {
	start := "22:00"
	if d.NightStart != "" {
		start = d.NightStart
	}
	end := "06:00"
	if d.NightEnd != "" {
		end = d.NightEnd
	}
	return start, end
}

func clockToMinutes(value string) (int, bool) {
	hourPart, minutePart, found := strings.Cut(value, ":")
	if !found || strings.Contains(minutePart, ":") {
		return 0, false
	}
	hours, err := strconv.Atoi(hourPart)
	if err != nil || hours < 0 || hours > 23 {
		return 0, false
	}
	minutes, err := strconv.Atoi(minutePart)
	if err != nil || minutes < 0 || minutes > 59 {
		return 0, false
	}
	return hours*60 + minutes, true
}

func (d Device) GetScheduledNightModeIsActiveAt(now time.Time) bool {
	if !d.NightModeEnabled {
		return false
	}
	return d.scheduleActiveAt(nightSchedule, now)
}

func (d Device) GetNightModeNextChangeAt(now time.Time) *time.Time {
	if !d.NightModeEnabled {
		return nil
	}
	return d.scheduleNextChangeAt(nightSchedule, now)
}

func (d Device) GetNightModeOverrideActiveAt(now time.Time) bool {
	if d.NightModeOverride == nil || d.NightModeOverrideUntil == nil {
		return false
	}
	return now.Before(d.NightModeOverrideUntil.In(now.Location()))
}

func (d Device) GetScheduledDimModeIsActiveAt(now time.Time) bool {
	if !d.DimModeEnabled {
		return false
	}
	return d.scheduleActiveAt(dimSchedule, now)
}

func (d Device) GetDimModeNextChangeAt(now time.Time) *time.Time {
	if !d.DimModeEnabled {
		return nil
	}
	return d.scheduleNextChangeAt(dimSchedule, now)
}

func (d Device) GetDimModeOverrideActiveAt(now time.Time) bool {
	if d.DimModeOverride == nil || d.DimModeOverrideUntil == nil {
		return false
	}
	return now.Before(d.DimModeOverrideUntil.In(now.Location()))
}

// GetNightModeIsActiveAt checks if night mode is active at a specific time.
func (d Device) GetNightModeIsActiveAt(at time.Time) bool {
	if !d.NightModeEnabled {
		return false
	}

	at = at.In(d.GetLocation())
	if d.GetNightModeOverrideActiveAt(at) {
		return d.NightModeOverride != nil && *d.NightModeOverride
	}
	return d.GetScheduledNightModeIsActiveAt(at)
}

// GetNightModeIsActive checks if night mode is currently active for a device.
func (d Device) GetNightModeIsActive() bool {
	return d.GetNightModeIsActiveAt(time.Now())
}

// GetDimModeIsActiveAt checks if dim mode is active at a specific time.
func (d Device) GetDimModeIsActiveAt(at time.Time) bool {
	if !d.DimModeEnabled {
		return false
	}

	at = at.In(d.GetLocation())
	if d.GetNightModeIsActiveAt(at) {
		return false
	}
	if d.GetDimModeOverrideActiveAt(at) {
		return d.DimModeOverride != nil && *d.DimModeOverride
	}
	return d.GetScheduledDimModeIsActiveAt(at)
}

// GetDimModeIsActive checks if dim mode is active (dimming without full night mode).
func (d Device) GetDimModeIsActive() bool {
	return d.GetDimModeIsActiveAt(time.Now())
}

// GetEffectiveDwellTime returns the display duration for an app, falling back to the device default.
func (d *Device) GetEffectiveDwellTime(app *App) int {
	if app != nil && app.DisplayTime > 0 {
		return app.DisplayTime
	}
	return d.DefaultInterval
}

// GetEffectiveBrightness calculates the effective brightness of a device, accounting for night and dim modes.
func (d *Device) GetEffectiveBrightness() int {
	brightness := int(d.Brightness)
	if d.GetNightModeIsActive() {
		brightness = int(d.NightBrightness)
	} else if d.GetDimModeIsActive() && d.DimBrightness != nil {
		brightness = int(*d.DimBrightness)
	}
	return brightness
}

// OTACapable reports whether the device instance supports over-the-air firmware updates.
func (d *Device) OTACapable() bool {
	if !d.Type.SupportsOTA() {
		return false
	}
	v := d.Info.FirmwareVersion
	if v == "" {
		return false
	}
	if v == "dev" {
		return true
	}
	if d.Type.IsRaspberryPi() {
		return true
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}

	return semver.Compare(v, minOTAFirmwareVersion) >= 0
}

// PreferFirmwareUpdateUI reports whether the firmware page should emphasize
// over-the-air updates over USB flashing. Devices that have never checked in
// with the server are treated as new setups; once the device has connected or
// reported a firmware version, updates are prioritized.
func (d *Device) PreferFirmwareUpdateUI() bool {
	if d.LastSeen != nil {
		return true
	}
	return d.Info.FirmwareVersion != ""
}

func (d *Device) SupportsFirmwareFeatures() bool {
	if d.Info.ProtocolType != ProtocolWS {
		return false
	}
	if d.Info.FirmwareType != "ESP32" {
		return false
	}
	v := d.Info.FirmwareVersion
	if v == "" {
		return false
	}
	if v == "dev" {
		return true
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}

	return semver.Compare(v, minFirmwareFeaturesVersion) >= 0
}

func (d *Device) SupportsColorOrder() bool {
	v := d.Info.FirmwareVersion
	if v == "" {
		return false
	}
	if v == "dev" {
		return true
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}

	return semver.Compare(v, minColorOrderVersion) >= 0
}

func (d *Device) SupportsHTTPFirmwareCommands() bool {
	if d.Info.ProtocolType != ProtocolHTTP {
		return false
	}
	return d.Type.SupportsFirmware()
}

// GetApp looks up an app by its iname (installation ID) in the device's Apps list.
func (d *Device) GetApp(iname string) *App {
	for i := range d.Apps {
		if d.Apps[i].Iname == iname {
			return d.Apps[i]
		}
	}
	return nil
}

// GetPushedApp looks up a pushed app by the user-supplied installationID, which is
// stored in Path as "pushed:<installationID>" rather than in Iname.
func (d *Device) GetPushedApp(installationID string) *App {
	target := "pushed:" + installationID
	for i := range d.Apps {
		if d.Apps[i].Pushed && d.Apps[i].Path != nil && *d.Apps[i].Path == target {
			return d.Apps[i]
		}
	}
	return nil
}

// BrightnessScale returns the effective brightness scale string for the device:
// its custom scale if set, otherwise its type's default scale.
func (d Device) BrightnessScale() string {
	if d.CustomBrightnessScale != "" {
		return d.CustomBrightnessScale
	}
	return d.Type.DefaultBrightnessScale()
}

// BrightnessScaleMap returns the device's effective brightness scale parsed as a
// map, or nil if it cannot be parsed.
func (d Device) BrightnessScaleMap() map[int]int {
	return ParseCustomBrightnessScale(d.BrightnessScale())
}

// BrightnessUIScale returns the current brightness level (0-5) for the UI.
func (d Device) BrightnessUIScale() int {
	return d.Brightness.UIScale(d.BrightnessScaleMap())
}

// SupportsAudio reports whether the device type can support audio capabilities.
func (d Device) SupportsAudio() bool {
	return d.Type.SupportsAudio()
}

// GetAudioCapability returns the effective audio capability for the device:
// explicitly configured setting if present, otherwise default for device type.
func (d Device) GetAudioCapability() AudioCapability {
	if d.AudioCapability != nil && *d.AudioCapability != "" {
		return *d.AudioCapability
	}
	return d.Type.DefaultAudioCapability()
}

// HasSpeaker reports whether the device has speaker or buzzer audio hardware.
func (d Device) HasSpeaker() bool {
	return d.GetAudioCapability() != AudioCapNone
}

// IsMuted reports whether sound notifications are currently suppressed on the device
// (either manually muted or muted during active night mode or dim mode).
func (d Device) IsMuted() bool {
	if d.Muted {
		return true
	}
	if d.NightModeMute && d.GetNightModeIsActive() {
		return true
	}
	if d.DimModeMute && d.GetDimModeIsActive() {
		return true
	}
	return false
}

// clampVolume clamps a volume level to the valid range [0, 100].
func clampVolume(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// GetVolume returns the device sound volume (0-100).
func (d Device) GetVolume() int {
	return clampVolume(d.Volume)
}

// GetEffectiveVolume returns the device sound volume (0-100), taking active Night Mode or Dim Mode into account.
func (d Device) GetEffectiveVolume() int {
	if d.GetNightModeIsActive() && d.NightModeVolume != nil {
		return clampVolume(*d.NightModeVolume)
	}
	if d.GetDimModeIsActive() && d.DimModeVolume != nil {
		return clampVolume(*d.DimModeVolume)
	}
	return d.GetVolume()
}

// GetNightModeVolume returns the configured Night Mode volume (0-100), or falls back to GetVolume() if unset.
func (d Device) GetNightModeVolume() int {
	if d.NightModeVolume != nil {
		return clampVolume(*d.NightModeVolume)
	}
	return d.GetVolume()
}

// GetDimModeVolume returns the configured Dim Mode volume (0-100), or falls back to GetVolume() if unset.
func (d Device) GetDimModeVolume() int {
	if d.DimModeVolume != nil {
		return clampVolume(*d.DimModeVolume)
	}
	return d.GetVolume()
}
