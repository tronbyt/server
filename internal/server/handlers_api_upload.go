package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"unicode/utf8"

	"go.starlark.net/syntax"
)

const maxAppSourceBytes = 1 << 20

var errAppUploadConflict = errors.New("existing upload is not a matching single-file app")

func (s *Server) handleUploadAppAPI(w http.ResponseWriter, r *http.Request) {
	appID, err := sanitizeAppID(r.PathValue("appID"))
	if err != nil || len(appID) > 128 {
		http.Error(w, "Invalid app ID", http.StatusBadRequest)
		return
	}

	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/plain" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		http.Error(w, "Content-Type must be text/plain; charset=utf-8", http.StatusUnsupportedMediaType)
		return
	}

	source, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAppSourceBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	if !utf8.Valid(source) || bytes.IndexByte(source, 0) >= 0 {
		http.Error(w, "Expected UTF-8 text", http.StatusBadRequest)
		return
	}

	// Check syntax without executing the app or loading any modules.
	var opts syntax.FileOptions
	file, err := opts.Parse(appID+".star", source, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(file.Stmts) == 0 {
		http.Error(w, "Empty Starlark source", http.StatusBadRequest)
		return
	}

	created, err := s.storeAppSource(GetUser(r).Username, appID, source)
	if errors.Is(err, errAppUploadConflict) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		slog.Error("Failed to store app source", "app_id", appID, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if created {
		w.WriteHeader(http.StatusCreated)
	}
	if err := json.NewEncoder(w).Encode(map[string]string{"appID": appID, "source": "custom"}); err != nil {
		slog.Error("Failed to encode app upload response", "error", err)
	}
}

func (s *Server) storeAppSource(username, appID string, source []byte) (bool, error) {
	root, err := s.openUserAppsRoot(username)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()

	// Stage outside the app directory so an interrupted upload can't leave
	// an extra file that would block future replacements.
	tmp := ".upload-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Remove(tmp) }()
	_, writeErr := f.Write(source)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return false, err
	}

	s.appUploadMu.Lock()
	defer s.appUploadMu.Unlock()

	if err := root.Mkdir(appID, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
		return false, err
	}
	info, err := root.Lstat(appID)
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errAppUploadConflict
	}

	// Discovery picks the first .star file. Never add a second entry point
	// or overwrite part of a package uploaded through the web UI.
	name := appID + ".star"
	entries, err := fs.ReadDir(root.FS(), appID)
	if err != nil {
		return false, err
	}
	created := true
	for _, entry := range entries {
		// Pixlet creates this directory when it compiles a single-file app.
		if entry.Name() == ".starcache" && entry.IsDir() {
			continue
		}
		if entry.Name() != name || !entry.Type().IsRegular() {
			return false, errAppUploadConflict
		}
		created = false
	}

	return created, root.Rename(tmp, path.Join(appID, name))
}
