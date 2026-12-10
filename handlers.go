package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

//go:embed ui/index.html ui/manifest.webmanifest ui/sw.js ui/icon-192.png ui/icon-512.png
var uiFS embed.FS

// Server holds HTTP dependencies for appswitch.
type Server struct {
	store       *Store
	manager     *Manager
	enablePower bool
}

// NewServer constructs an HTTP Server wired to Store and Manager.
func NewServer(store *Store, manager *Manager) *Server {
	return &Server{
		store:       store,
		manager:     manager,
		enablePower: true,
	}
}

// SetPowerEnabled configures whether host power actions (shutdown/reboot) are enabled.
func (s *Server) SetPowerEnabled(enabled bool) {
	s.enablePower = enabled
}

// Routes returns the configured HTTP handler using Go stdlib routing.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("GET /sw.js", s.handleServiceWorker)
	mux.HandleFunc("GET /icon-192.png", s.handleIcon192)
	mux.HandleFunc("GET /icon-512.png", s.handleIcon512)
	mux.HandleFunc("GET /logos/{filename}", s.handleGetLogo)
	mux.HandleFunc("GET /api/system", s.handleSystemInfo)
	mux.HandleFunc("POST /api/system/power", s.handleSystemPower)
	mux.HandleFunc("GET /api/apps", s.handleListApps)
	mux.HandleFunc("POST /api/apps", s.handleCreateApp)
	mux.HandleFunc("DELETE /api/apps/{id}", s.handleDeleteApp)
	mux.HandleFunc("POST /api/apps/{id}/toggle", s.handleToggleApp)

	return withSecurityHeaders(mux)
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	serveEmbeddedAsset(w, "ui/index.html", "text/html; charset=utf-8", "no-cache")
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	serveEmbeddedAsset(w, "ui/manifest.webmanifest", "application/manifest+json; charset=utf-8", "no-cache")
}

func (s *Server) handleServiceWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Service-Worker-Allowed", "/")
	serveEmbeddedAsset(w, "ui/sw.js", "application/javascript; charset=utf-8", "no-cache")
}

func (s *Server) handleIcon192(w http.ResponseWriter, r *http.Request) {
	serveEmbeddedAsset(w, "ui/icon-192.png", "image/png", "public, max-age=86400")
}

func (s *Server) handleIcon512(w http.ResponseWriter, r *http.Request) {
	serveEmbeddedAsset(w, "ui/icon-512.png", "image/png", "public, max-age=86400")
}

func serveEmbeddedAsset(w http.ResponseWriter, assetPath, contentType, cacheControl string) {
	data, err := uiFS.ReadFile(assetPath)
	if err != nil {
		http.Error(w, "asset not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleGetLogo(w http.ResponseWriter, r *http.Request) {
	filename := r.PathValue("filename")
	fullPath, err := s.store.ResolveLogoPath(filename)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	info, err := os.Stat(fullPath)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(fullPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	if strings.EqualFold(filepath.Ext(filename), ".svg") {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, filename, info.ModTime(), f)
}

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	statuses := s.manager.ListStatuses(r.Context())
	if statuses == nil {
		statuses = []AppStatus{}
	}
	writeJSON(w, http.StatusOK, statuses)
}

type createAppJSONRequest struct {
	Name          string   `json:"name"`
	ContainerName string   `json:"container_name"`
	StatusCmd     []string `json:"status_cmd"`
	StartCmd      []string `json:"start_cmd"`
	StopCmd       []string `json:"stop_cmd"`
	Logo          string   `json:"logo"`
}

func (s *Server) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))

	var (
		app          App
		logoBytes    []byte
		logoFilename string
	)

	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxLogoSizeBytes+(1<<20))
		if err := r.ParseMultipartForm(maxLogoSizeBytes + (1 << 20)); err != nil {
			writeError(w, http.StatusBadRequest, "invalid multipart form or payload too large")
			return
		}

		statusCmd, err := parseCommandInput(r.FormValue("status_cmd"))
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid status_cmd: %v", err))
			return
		}
		startCmd, err := parseCommandInput(r.FormValue("start_cmd"))
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid start_cmd: %v", err))
			return
		}
		stopCmd, err := parseCommandInput(r.FormValue("stop_cmd"))
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid stop_cmd: %v", err))
			return
		}

		app = App{
			Name:          strings.TrimSpace(r.FormValue("name")),
			ContainerName: strings.TrimSpace(r.FormValue("container_name")),
			StatusCmd:     cleanCmdSlice(statusCmd),
			StartCmd:      cleanCmdSlice(startCmd),
			StopCmd:       cleanCmdSlice(stopCmd),
			Logo:          sanitizeLogoFilename(r.FormValue("logo")),
		}

		file, header, err := r.FormFile("logo")
		if err != nil && !errors.Is(err, http.ErrMissingFile) {
			writeError(w, http.StatusBadRequest, "failed to read logo upload")
			return
		}
		if file != nil {
			defer file.Close()
			buf, err := readAndValidateLogoUpload(file, header)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, ErrLogoTooLarge) {
					status = http.StatusRequestEntityTooLarge
				}
				writeError(w, status, err.Error())
				return
			}
			logoBytes = buf
			logoFilename = header.Filename
		}
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req createAppJSONRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		app = App{
			Name:          strings.TrimSpace(req.Name),
			ContainerName: strings.TrimSpace(req.ContainerName),
			StatusCmd:     cleanCmdSlice(req.StatusCmd),
			StartCmd:      cleanCmdSlice(req.StartCmd),
			StopCmd:       cleanCmdSlice(req.StopCmd),
			Logo:          sanitizeLogoFilename(req.Logo),
		}
	}

	if err := validateApp(app); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	created, err := s.store.Add(app)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrInvalidApp) {
			status = http.StatusBadRequest
		}
		writeError(w, status, err.Error())
		return
	}

	if len(logoBytes) > 0 {
		savedName, err := s.store.SaveLogo(created.ID, logoFilename, bytes.NewReader(logoBytes))
		if err != nil {
			_, _ = s.store.Delete(created.ID)
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.store.UpdateLogo(created.ID, savedName); err != nil {
			_, _ = s.store.Delete(created.ID)
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		created.Logo = savedName
	}

	status := s.manager.GetStatus(r.Context(), created)
	writeJSON(w, http.StatusCreated, status)
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing app id")
		return
	}

	removed, err := s.store.Delete(id)
	if err != nil {
		if errors.Is(err, ErrAppNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      removed.ID,
	})
}

func (s *Server) handleToggleApp(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing app id")
		return
	}

	res, err := s.manager.Toggle(r.Context(), id)
	if err != nil {
		if errors.Is(err, ErrAppNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusInternalServerError, res)
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSystemInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"power_enabled": s.enablePower,
	})
}

type systemPowerRequest struct {
	Action string `json:"action"`
}

func (s *Server) handleSystemPower(w http.ResponseWriter, r *http.Request) {
	if !s.enablePower {
		writeError(w, http.StatusForbidden, "power actions are disabled")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req systemPowerRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	req.Action = strings.ToLower(strings.TrimSpace(req.Action))

	if err := s.manager.TriggerPower(r.Context(), req.Action); err != nil {
		switch {
		case errors.Is(err, ErrInvalidPowerAction):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, ErrPowerPermission):
			writeError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, ErrPowerInProgress):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]string{
		"status": "scheduled",
		"action": req.Action,
	})
}

func readAndValidateLogoUpload(file multipart.File, header *multipart.FileHeader) ([]byte, error) {
	ext := strings.ToLower(filepath.Ext(filepath.Base(header.Filename)))
	if !allowedLogoExts[ext] {
		return nil, fmt.Errorf("%w: unsupported extension %q (allowed: png, jpg, jpeg, webp, gif, svg, ico)", ErrInvalidLogo, ext)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxLogoSizeBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read logo file: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: uploaded file is empty", ErrInvalidLogo)
	}
	if int64(len(data)) > maxLogoSizeBytes {
		return nil, ErrLogoTooLarge
	}
	return data, nil
}

// parseCommandInput accepts a JSON string array, newline-separated arguments,
// or space-separated arguments with basic single/double quote support.
func parseCommandInput(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	if strings.HasPrefix(trimmed, "[") {
		var args []string
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return nil, fmt.Errorf("invalid JSON command array: %w", err)
		}
		return cleanCmdSlice(args), nil
	}

	if strings.Contains(trimmed, "\n") {
		lines := strings.Split(trimmed, "\n")
		var args []string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line != "" {
				args = append(args, line)
			}
		}
		return args, nil
	}

	return splitShellArgs(trimmed)
}

// splitShellArgs splits a single-line command into argv tokens without invoking a shell.
func splitShellArgs(input string) ([]string, error) {
	var args []string
	var cur strings.Builder
	var quote rune
	inToken := false
	escaped := false

	for _, r := range input {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			inToken = true
			continue
		}

		if r == '\\' && quote != '\'' {
			escaped = true
			inToken = true
			continue
		}

		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			inToken = true
			continue
		}

		if r == '\'' || r == '"' {
			quote = r
			inToken = true
			continue
		}

		if unicode.IsSpace(r) {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}

		cur.WriteRune(r)
		inToken = true
	}

	if escaped {
		return nil, errors.New("trailing backslash in command")
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote in command")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{
		"error": msg,
	})
}
