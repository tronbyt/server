package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"tronbyt-server/internal/apps"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIUploadApp(t *testing.T) {
	s := newTestServerAPI(t)
	path := filepath.Join("users", "testuser", "apps", "clock", "clock.star")
	filename := filepath.Join(s.DataDir, path)
	upload := func(body string, status int) {
		t.Helper()
		req := newAPIRequest(http.MethodPut, "/v0/apps/clock", "test_api_key", []byte(body))
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		require.Equal(t, status, rr.Code, rr.Body.String())
		assert.JSONEq(t, `{"appID":"clock","source":"custom"}`, rr.Body.String())
		got, err := os.ReadFile(filename)
		require.NoError(t, err)
		assert.Equal(t, body, string(got))
	}

	upload("load(\"render.star\", \"render\")\ndef main(config):\n    return render.Root(child=render.Text(\"Hi\"))\n", http.StatusCreated)
	list := apps.ListUserApps(s.DataDir, "testuser")
	require.Len(t, list, 1)
	assert.Equal(t, "clock", list[0].ID)
	assert.Equal(t, path, list[0].Path)

	// Pixlet writes compiled modules beside the source on the first render.
	root, err := s.openUserAppsRoot("testuser")
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	image, _, err := s.renderUploadedApp(t.Context(), nil, root, "clock/clock.star")
	require.NoError(t, err)
	require.NotEmpty(t, image)
	cache := filepath.Join(filepath.Dir(filename), ".starcache")
	require.DirExists(t, cache)
	upload("def main(config):\n    return []\n", http.StatusOK)
	require.DirExists(t, cache)

	before, err := os.Stat(filename)
	require.NoError(t, err)
	// A temporary file left by an interrupted upload must not block a retry.
	stale := filepath.Join(s.DataDir, "users", "testuser", "apps", ".upload-stale")
	require.NoError(t, os.WriteFile(stale, []byte("partial"), 0644))
	const prefix = "# café\ndef main(config):\n    return []\n#"
	upload(prefix+strings.Repeat("x", maxAppSourceBytes-len(prefix)), http.StatusOK)
	after, err := os.Stat(filename)
	require.NoError(t, err)
	assert.False(t, os.SameFile(before, after), "replacement must not truncate the original file in place")
}

func TestAPIUploadAppConcurrent(t *testing.T) {
	s := newTestServerAPI(t)
	bodies := []string{"def main(config):\n    return [1]\n", "def main(config):\n    return [2]\n"}
	statuses := make([]int, len(bodies))
	var ready, wg sync.WaitGroup
	ready.Add(len(bodies))
	for i, body := range bodies {
		wg.Go(func() {
			req := newAPIRequest(http.MethodPut, "/v0/apps/clock", "test_api_key", []byte(body))
			req.Header.Set("Content-Type", "text/plain")
			rr := httptest.NewRecorder()
			ready.Done()
			ready.Wait()
			s.Router.ServeHTTP(rr, req)
			statuses[i] = rr.Code
		})
	}
	wg.Wait()

	require.ElementsMatch(t, []int{http.StatusCreated, http.StatusOK}, statuses)
	root := filepath.Join(s.DataDir, "users", "testuser", "apps")
	got, err := os.ReadFile(filepath.Join(root, "clock", "clock.star"))
	require.NoError(t, err)
	assert.Equal(t, bodies[slices.Index(statuses, http.StatusOK)], string(got))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestAPIUploadAppPermissions(t *testing.T) {
	s := newTestServerAPI(t)
	for _, tt := range []struct {
		name, key, query string
		crossSite, block bool
		status           int
	}{
		{"missing key", "", "", false, false, http.StatusUnauthorized},
		{"device key", "device_api_key", "", false, false, http.StatusForbidden},
		{"query key", "", "?key=test_api_key", false, false, http.StatusUnauthorized},
		{"cross-site", "test_api_key", "", true, false, http.StatusForbidden},
		{"blocked", "test_api_key", "", false, true, http.StatusForbidden},
		{"admin", "admin_test_api_key", "", false, true, http.StatusCreated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s.Config.BlockCustomApps = tt.block
			req := httptest.NewRequest(http.MethodPut, "/v0/apps/clock"+tt.query, strings.NewReader("def main(config):\n    return []\n"))
			req.Header.Set("Content-Type", "text/plain")
			if tt.key != "" {
				req.Header.Set("Authorization", "Bearer "+tt.key)
			}
			if tt.crossSite {
				req.Header.Set("Sec-Fetch-Site", "cross-site")
			}
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, tt.status, rr.Code, rr.Body.String())
			assert.Empty(t, apps.ListUserApps(s.DataDir, "testuser"))
		})
	}
}

func TestAPIUploadAppRejectsInvalidUpdates(t *testing.T) {
	s := newTestServerAPI(t)
	dir := filepath.Join(s.DataDir, "users", "testuser", "apps", "clock")
	require.NoError(t, os.MkdirAll(dir, 0755))
	filename := filepath.Join(dir, "clock.star")
	const original = "def main(config):\n    return []\n"
	require.NoError(t, os.WriteFile(filename, []byte(original), 0644))

	for _, tt := range []struct {
		name, id, contentType, body string
		status                      int
	}{
		{"path", "..%2Fclock", "text/plain", original, http.StatusBadRequest},
		{"extension", "clock.star", "text/plain", original, http.StatusBadRequest},
		{"long ID", strings.Repeat("x", 129), "text/plain", original, http.StatusBadRequest},
		{"no media type", "clock", "", original, http.StatusUnsupportedMediaType},
		{"json", "clock", "application/json", "{}", http.StatusUnsupportedMediaType},
		{"charset", "clock", "text/plain; charset=latin1", original, http.StatusUnsupportedMediaType},
		{"empty", "clock", "text/plain", "", http.StatusBadRequest},
		{"comments", "clock", "text/plain", "# empty\n", http.StatusBadRequest},
		{"nul", "clock", "text/plain", original + "# \x00", http.StatusBadRequest},
		{"utf8", "clock", "text/plain", original + "# \xff", http.StatusBadRequest},
		{"syntax", "clock", "text/plain", "def main(", http.StatusBadRequest},
		{"one byte over limit", "clock", "text/plain", original + strings.Repeat(" ", maxAppSourceBytes+1-len(original)), http.StatusRequestEntityTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := newAPIRequest(http.MethodPut, "/v0/apps/"+tt.id, "test_api_key", []byte(tt.body))
			req.Header.Set("Content-Type", tt.contentType)
			rr := httptest.NewRecorder()
			s.Router.ServeHTTP(rr, req)
			assert.Equal(t, tt.status, rr.Code, rr.Body.String())
			got, err := os.ReadFile(filename)
			require.NoError(t, err)
			assert.Equal(t, original, string(got))
		})
	}
}

func TestAPIUploadAppConflicts(t *testing.T) {
	s := newTestServerAPI(t)
	assertConflict := func(t *testing.T, id string) {
		t.Helper()
		req := newAPIRequest(http.MethodPut, "/v0/apps/"+id, "test_api_key", []byte("def main(config):\n    return []\n"))
		req.Header.Set("Content-Type", "text/plain")
		rr := httptest.NewRecorder()
		s.Router.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusConflict, rr.Code)
	}

	root := filepath.Join(s.DataDir, "users", "testuser", "apps")
	t.Run("symlink", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(root, "sibling"), 0755))
		require.NoError(t, os.Symlink("sibling", filepath.Join(root, "alias")))
		assertConflict(t, "alias")
		assert.NoFileExists(t, filepath.Join(root, "sibling", "alias.star"))
	})

	for id, files := range map[string][]string{
		"other":   {"main.star"},
		"cache":   {"cache.star", ".starcache"},
		"bundle":  {"bundle.star", "helper.star"},
		"image":   {"image.webp"},
		"preview": {"preview.star", "preview.webp"},
	} {
		t.Run(id, func(t *testing.T) {
			dir := filepath.Join(root, id)
			require.NoError(t, os.MkdirAll(dir, 0755))
			for _, name := range files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("original"), 0644))
			}
			assertConflict(t, id)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, entries, len(files))
			for _, name := range files {
				got, err := os.ReadFile(filepath.Join(dir, name))
				require.NoError(t, err)
				assert.Equal(t, "original", string(got))
			}
		})
	}
}
