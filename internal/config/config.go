package config

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/caarlos0/env/v11"
	"github.com/joho/godotenv"
)

type Settings struct {
	NibletCloudURL         string `env:"NIBLET_CLOUD_URL"         envDefault:"https://cloud.heyniblet.com"`
	DBDSN                  string `env:"DB_DSN"                   envDefault:"data/tronbyt.db"`
	DataDir                string `env:"DATA_DIR"                 envDefault:"data"`
	Production             bool   `env:"PRODUCTION"               envDefault:"true"`
	EnableUserRegistration bool   `env:"ENABLE_USER_REGISTRATION" envDefault:"true"`
	EnablePprof            bool   `env:"ENABLE_PPROF"`
	MaxUsers               int    `env:"MAX_USERS"`
	SingleUserAutoLogin    bool   `env:"SINGLE_USER_AUTO_LOGIN"`
	SystemAppsAutoRefresh  bool   `env:"SYSTEM_APPS_AUTO_REFRESH" envDefault:"true"`
	SystemAppsRepo         string `env:"SYSTEM_APPS_REPO"         envDefault:"https://github.com/tronbyt/apps.git"`
	AppsViewerURL          string `env:"APPS_VIEWER_URL"          envDefault:"https://apps.tronbyt.com/"`
	MaxRepoSizeMB          int64  `env:"MAX_REPO_SIZE_MB"         envDefault:"750"`
	CustomAppsAutoRefresh  bool   `env:"CUSTOM_APPS_AUTO_REFRESH"`
	BlockCustomApps        bool   `env:"BLOCK_CUSTOM_APPS"`
	GitHubToken            string `env:"GITHUB_TOKEN"`
	// FirmwareIncludeAlpha fetches the draft "alpha" GitHub release. Requires GitHubToken with firmware repo access.
	FirmwareIncludeAlpha bool   `env:"FIRMWARE_INCLUDE_ALPHA"`
	RedisURL             string `env:"REDIS_URL"`
	Host                 string `env:"TRONBYT_HOST"            envDefault:""`
	Port                 string `env:"TRONBYT_PORT"            envDefault:"8000"`
	UnixSocket           string `env:"TRONBYT_UNIX_SOCKET"`
	SSLKeyFile           string `env:"TRONBYT_SSL_KEYFILE"`
	SSLCertFile          string `env:"TRONBYT_SSL_CERTFILE"`
	TrustedProxies       string `env:"TRONBYT_TRUSTED_PROXIES" envDefault:"*"`
	LogLevel             string `env:"LOG_LEVEL"               envDefault:"INFO"`
	LogFormat            string `env:"LOG_FORMAT"              envDefault:"text"`
	EnableUpdateChecks   bool   `env:"ENABLE_UPDATE_CHECKS"    envDefault:"true"`
	AltSvcMode           string `env:"ALT_SVC_MODE"            envDefault:"external"` // "internal" or "external"

	// Multi-Chunk Buffer Limits (bytes)
	MaxChunkSizeESP int `env:"TRONBYT_MAX_CHUNK_SIZE_ESP" envDefault:"450000"`
	MaxChunkSizeRPi int `env:"TRONBYT_MAX_CHUNK_SIZE_RPI" envDefault:"5242880"`

	// Screeny Integration Configuration
	ScreenyStudioURL   string `env:"SCREENY_STUDIO_URL"`
	ScreenyFPS         int    `env:"SCREENY_FPS"          envDefault:"30"`
	ScreenyScaleFilter string `env:"SCREENY_SCALE_FILTER" envDefault:"bicubic"`

	// Awtrix Integration Configuration
	AwtrixURL         string `env:"AWTRIX_URL"`
	AwtrixFPS         int    `env:"AWTRIX_FPS"          envDefault:"15"`
	AwtrixScaleFilter string `env:"AWTRIX_SCALE_FILTER" envDefault:"bicubic"`
	AwtrixLayout      string `env:"AWTRIX_LAYOUT"       envDefault:"center"`

	// OIDC Configuration
	OIDCEnabled          bool   `env:"OIDC_ENABLED"`
	OIDCIssuerURL        string `env:"OIDC_ISSUER_URL"`
	OIDCClientID         string `env:"OIDC_CLIENT_ID"`
	OIDCClientSecret     string `env:"OIDC_CLIENT_SECRET"`
	OIDCAdditionalScopes string `env:"OIDC_ADDITIONAL_SCOPES"`
	OIDCAllowAutoCreate  bool   `env:"OIDC_ALLOW_AUTO_CREATE"`
	OIDCAdminGroupClaim  string `env:"OIDC_ADMIN_GROUP_CLAIM" envDefault:"groups"`
	OIDCAdminGroupValue  string `env:"OIDC_ADMIN_GROUP_VALUE"`
	OIDCUsernameClaim    string `env:"OIDC_USERNAME_CLAIM"    envDefault:"preferred_username"`
}

func (s *Settings) SystemAppsDir() string {
	return filepath.Join(s.DataDir, "system-apps")
}

// MaxRepoSize returns the maximum allowed size in bytes of a git repo
// (system apps or custom app repos) before it is re-cloned from scratch.
func (s *Settings) MaxRepoSize() int64 {
	return s.MaxRepoSizeMB * 1024 * 1024
}

// TemplateConfig holds configuration values needed in templates.
type TemplateConfig struct {
	EnableUserRegistration bool
	SingleUserAutoLogin    bool
	SystemAppsAutoRefresh  bool
	Production             bool
}

func LoadSettings() (*Settings, error) {
	// Load .env file if it exists
	if _, err := os.Stat(".env"); err == nil {
		if err := godotenv.Load(); err != nil {
			slog.Warn("Error loading .env file", "error", err)
		}
	}

	cfg := Settings{}
	if err := env.Parse(&cfg); err != nil {
		return nil, err
	}

	// An explicitly empty URL disables Niblet network activity.
	if value, set := os.LookupEnv("NIBLET_CLOUD_URL"); set {
		cfg.NibletCloudURL = value
	}
	return &cfg, nil
}
