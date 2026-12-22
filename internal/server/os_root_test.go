package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tronbyt-server/internal/data"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSoundsDoNotFollowEscapingSymlinks(t *testing.T) {
	s := newTestServer(t)
	require.NoError(t, s.DB.Create(&data.User{Username: "alice", APIKey: "alice-key"}).Error)

	secret := filepath.Join(s.DataDir, "secret.db")
	require.NoError(t, os.WriteFile(secret, []byte("secret"), 0644))

	appDir := filepath.Join(s.DataDir, "users", "alice", "repo", "apps", "myapp")
	require.NoError(t, os.MkdirAll(appDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(appDir, "ok.mp3"), []byte("app-sound"), 0644))
	require.NoError(t, s.EnsureSoundsDir())
	require.NoError(t, os.WriteFile(filepath.Join(s.SoundsDir(), "ok.mp3"), []byte("custom-sound"), 0644))
	for _, dir := range []string{appDir, s.SoundsDir()} {
		rel, err := filepath.Rel(dir, secret)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(rel, filepath.Join(dir, "evil.mp3")))
	}

	get := func(url string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, url, nil))
		return rr
	}

	for url, want := range map[string]string{
		"/sounds/myapp/ok.mp3?key=alice-key": "app-sound",
		"/static/custom_sounds/ok.mp3":       "custom-sound",
	} {
		rr := get(url)
		assert.Equal(t, http.StatusOK, rr.Code, url)
		assert.Equal(t, want, rr.Body.String(), url)
	}
	for _, url := range []string{
		"/sounds/myapp/evil.mp3?key=alice-key",
		"/api/sounds/evil.mp3",
		"/static/custom_sounds/evil.mp3",
	} {
		rr := get(url)
		assert.Equal(t, http.StatusNotFound, rr.Code, url)
		assert.NotContains(t, rr.Body.String(), "secret", url)
	}
	assert.False(t, s.customSoundExists("evil.mp3"))
}

func TestCustomSoundsDirMayBeSymlink(t *testing.T) {
	s := newTestServer(t)
	target := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(target, "ok.mp3"), []byte("x"), 0644))
	require.NoError(t, os.RemoveAll(s.SoundsDir()))
	require.NoError(t, os.Symlink(target, s.SoundsDir()))

	sounds, err := s.GetCustomSounds()
	require.NoError(t, err)
	assert.Len(t, sounds, 1)
	assert.True(t, s.customSoundExists("ok.mp3"))
}

func TestUnzipStaysInRoot(t *testing.T) {
	writeZip := func(t *testing.T, names ...string) string {
		t.Helper()
		f, err := os.Create(filepath.Join(t.TempDir(), "app.zip"))
		require.NoError(t, err)
		zw := zip.NewWriter(f)
		for _, name := range names {
			_, err := zw.Create(name)
			require.NoError(t, err)
		}
		require.NoError(t, zw.Close())
		require.NoError(t, f.Close())
		return f.Name()
	}

	parent := t.TempDir()
	dest := filepath.Join(parent, "dest")
	require.NoError(t, os.Mkdir(dest, 0755))
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	require.NoError(t, unzip(writeZip(t, "sub/", "sub/a.star", "./b.star", "new/c.star"), root))
	assert.FileExists(t, filepath.Join(dest, "sub", "a.star"))
	assert.FileExists(t, filepath.Join(dest, "b.star"))
	assert.FileExists(t, filepath.Join(dest, "new", "c.star"))

	require.Error(t, unzip(writeZip(t, "../evil.star"), root))
	assert.NoFileExists(t, filepath.Join(parent, "evil.star"))

	require.NoError(t, copyToRoot(root, "copy", os.DirFS(filepath.Join(dest, "sub"))))
	assert.FileExists(t, filepath.Join(dest, "copy", "a.star"))
}

func newUploadRequest(t *testing.T, field, filename string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile(field, filename)
	require.NoError(t, err)
	_, err = part.Write(content)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestImportUserConfigRejectsInvalidDeviceID(t *testing.T) {
	for name, id := range map[string]string{
		"empty":     "",
		"dot":       ".",
		"dotdot":    "..",
		"traversal": "x/../../sounds/pwn",
		"backslash": `a\b`,
		"nul":       "a\x00b",
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			user := data.User{Username: "testuser"}
			require.NoError(t, s.DB.Create(&user).Error)
			require.NoError(t, s.DB.Create(&data.Device{ID: "existing", Username: "testuser"}).Error)

			config, err := json.Marshal(data.User{Username: "testuser", Devices: []data.Device{{ID: id, Name: "imported"}}})
			require.NoError(t, err)
			req := newUploadRequest(t, "file", "config.json", config)
			s.handleImportUserConfig(httptest.NewRecorder(), req.WithContext(context.WithValue(req.Context(), userContextKey, &user)))

			var devices []data.Device
			require.NoError(t, s.DB.Find(&devices).Error)
			require.Len(t, devices, 1, "a rejected import must not change the user's devices")
			assert.Equal(t, "existing", devices[0].ID)
		})
	}
}

// Invalid IDs may already be in the database, so the upload must be confined too.
func TestOTAUploadStaysInFirmwareDir(t *testing.T) {
	s := newTestServer(t)
	device := data.Device{ID: "x/../../sounds/pwn", Username: "testuser"}
	require.NoError(t, s.DB.Create(&device).Error)
	require.NoError(t, s.EnsureSoundsDir())

	req := newUploadRequest(t, "firmware_file", "custom.bin", []byte("firmware"))
	rr := httptest.NewRecorder()
	s.handleTriggerOTA(rr, req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device)))
	assert.Equal(t, http.StatusInternalServerError, rr.Code)

	require.NoError(t, filepath.WalkDir(s.DataDir, func(p string, _ fs.DirEntry, err error) error {
		assert.NotEqual(t, ".bin", filepath.Ext(p), "unexpected file %s", p)
		return err
	}))
}

func TestFirmwareGenerateVersionErrors(t *testing.T) {
	s := newTestServer(t)
	device := data.Device{ID: "testdevice", Type: data.DeviceTidbytGen1}

	for version, want := range map[string]int{
		"../releases": http.StatusBadRequest,
		"..":          http.StatusBadRequest,
		"v9.9.9":      http.StatusNotFound,
	} {
		form := url.Values{"wifi_ap": {"a"}, "wifi_password": {"b"}, "img_url": {"http://example.com"}, "version": {version}}
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		s.handleFirmwareGeneratePost(rr, req.WithContext(context.WithValue(req.Context(), deviceContextKey, &device)))
		assert.Equal(t, want, rr.Code, "version %q", version)
	}
}
