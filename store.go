package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	ErrAppNotFound    = errors.New("app not found")
	ErrInvalidApp     = errors.New("invalid app configuration")
	ErrInvalidLogo    = errors.New("invalid logo file")
	ErrLogoTooLarge   = errors.New("logo file exceeds size limit")
	maxLogoSizeBytes  = int64(5 << 20) // 5 MiB
	allowedLogoExts   = map[string]bool{
		".png":  true,
		".jpg":  true,
		".jpeg": true,
		".webp": true,
		".gif":  true,
		".svg":  true,
		".ico":  true,
	}
)

// App represents a managed container/service entry persisted in apps.json.
type App struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	ContainerName string   `json:"container_name,omitempty"`
	StatusCmd     []string `json:"status_cmd,omitempty"`
	StartCmd      []string `json:"start_cmd"`
	StopCmd       []string `json:"stop_cmd"`
	Logo          string   `json:"logo,omitempty"`
}

// RuntimeInfo tracks in-memory state for an app (last command output/error and fallback running state).
type RuntimeInfo struct {
	FallbackRunning bool
	LastOutput      string
	LastError       string
}

// AppStatus is the API representation of an App enriched with live status.
type AppStatus struct {
	App
	Running    bool   `json:"running"`
	LastOutput string `json:"last_output,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

// Store manages persistent app configuration in apps.json and local logo files.
type Store struct {
	dataDir  string
	appsPath string
	logosDir string

	mu   sync.RWMutex
	apps []App

	lockMu   sync.Mutex
	appLocks map[string]*sync.Mutex

	stateMu      sync.RWMutex
	runtimeState map[string]RuntimeInfo
}

// NewStore initializes the data directory, logos directory, and loads apps.json if present.
func NewStore(dataDir string) (*Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("data directory must not be empty")
	}
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	logosDir := filepath.Join(absDataDir, "logos")
	if err := os.MkdirAll(logosDir, 0o755); err != nil {
		return nil, fmt.Errorf("create logos dir: %w", err)
	}

	s := &Store{
		dataDir:      absDataDir,
		appsPath:     filepath.Join(absDataDir, "apps.json"),
		logosDir:     logosDir,
		apps:         []App{},
		appLocks:     make(map[string]*sync.Mutex),
		runtimeState: make(map[string]RuntimeInfo),
	}

	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// LogosDir returns the absolute path to the directory storing local logos.
func (s *Store) LogosDir() string {
	return s.logosDir
}

func (s *Store) load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.appsPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.apps = []App{}
			return nil
		}
		return fmt.Errorf("read apps.json: %w", err)
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		s.apps = []App{}
		return nil
	}

	var apps []App
	if err := json.Unmarshal(data, &apps); err != nil {
		return fmt.Errorf("parse apps.json: %w", err)
	}
	if apps == nil {
		apps = []App{}
	}
	s.apps = apps
	return nil
}

// List returns a copy of all configured apps.
func (s *Store) List() []App {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]App, len(s.apps))
	for i, a := range s.apps {
		out[i] = cloneApp(a)
	}
	return out
}

// Get returns a copy of the app with the given ID.
func (s *Store) Get(id string) (App, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, a := range s.apps {
		if a.ID == id {
			return cloneApp(a), true
		}
	}
	return App{}, false
}

// Add validates, assigns a unique ID, and atomically persists a new app.
func (s *Store) Add(app App) (App, error) {
	app.Name = strings.TrimSpace(app.Name)
	app.ContainerName = strings.TrimSpace(app.ContainerName)
	app.Logo = sanitizeLogoFilename(app.Logo)
	app.StatusCmd = cleanCmdSlice(app.StatusCmd)
	app.StartCmd = cleanCmdSlice(app.StartCmd)
	app.StopCmd = cleanCmdSlice(app.StopCmd)

	if err := validateApp(app); err != nil {
		return App{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	app.ID = s.uniqueIDLocked(app.Name)
	prev := s.apps
	next := make([]App, len(prev)+1)
	copy(next, prev)
	next[len(prev)] = cloneApp(app)
	s.apps = next

	if err := s.saveLocked(); err != nil {
		s.apps = prev
		return App{}, err
	}

	return cloneApp(app), nil
}

// UpdateLogo updates the logo filename for an existing app and persists apps.json.
func (s *Store) UpdateLogo(id, logoFilename string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i, a := range s.apps {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		return ErrAppNotFound
	}

	oldLogo := s.apps[idx].Logo
	s.apps[idx].Logo = sanitizeLogoFilename(logoFilename)
	if err := s.saveLocked(); err != nil {
		s.apps[idx].Logo = oldLogo
		return err
	}
	return nil
}

// Delete removes an app from apps.json and cleans up its logo file if no longer referenced.
func (s *Store) Delete(id string) (App, error) {
	s.mu.Lock()
	idx := -1
	for i, a := range s.apps {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		s.mu.Unlock()
		return App{}, ErrAppNotFound
	}

	removed := cloneApp(s.apps[idx])
	prev := s.apps
	next := make([]App, 0, len(prev)-1)
	next = append(next, prev[:idx]...)
	next = append(next, prev[idx+1:]...)
	s.apps = next

	if err := s.saveLocked(); err != nil {
		s.apps = prev
		s.mu.Unlock()
		return App{}, err
	}

	logoStillUsed := false
	if removed.Logo != "" {
		for _, a := range s.apps {
			if a.Logo == removed.Logo {
				logoStillUsed = true
				break
			}
		}
	}
	s.mu.Unlock()

	s.stateMu.Lock()
	delete(s.runtimeState, id)
	s.stateMu.Unlock()

	if removed.Logo != "" && !logoStillUsed {
		_ = s.deleteLogoFile(removed.Logo)
	}

	return removed, nil
}

// AppMutex returns a dedicated mutex for serializing operations on a given app ID.
func (s *Store) AppMutex(id string) *sync.Mutex {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()

	m, ok := s.appLocks[id]
	if !ok {
		m = &sync.Mutex{}
		s.appLocks[id] = m
	}
	return m
}

// SetRuntimeInfo stores the latest action output, error, and optional fallback running state.
func (s *Store) SetRuntimeInfo(id string, fallbackRunning *bool, output, errMsg string) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	info := s.runtimeState[id]
	if fallbackRunning != nil {
		info.FallbackRunning = *fallbackRunning
	}
	info.LastOutput = output
	info.LastError = errMsg
	s.runtimeState[id] = info
}

// GetRuntimeInfo returns the in-memory runtime metadata for an app.
func (s *Store) GetRuntimeInfo(id string) RuntimeInfo {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	return s.runtimeState[id]
}

// SaveLogo reads an uploaded logo stream and stores it safely in logosDir using an atomic rename.
func (s *Store) SaveLogo(appID, originalFilename string, r io.Reader) (string, error) {
	ext := strings.ToLower(filepath.Ext(filepath.Base(originalFilename)))
	if !allowedLogoExts[ext] {
		return "", fmt.Errorf("%w: unsupported extension %q", ErrInvalidLogo, ext)
	}

	limited := io.LimitReader(r, maxLogoSizeBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", fmt.Errorf("read logo upload: %w", err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("%w: empty file", ErrInvalidLogo)
	}
	if int64(len(data)) > maxLogoSizeBytes {
		return "", ErrLogoTooLarge
	}

	safeID := slugify(appID)
	tmpFile, err := os.CreateTemp(s.logosDir, safeID+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp logo: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write logo: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("sync logo: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close logo: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return "", fmt.Errorf("chmod logo: %w", err)
	}

	finalName := safeID + ext
	finalPath := filepath.Join(s.logosDir, finalName)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return "", fmt.Errorf("rename logo: %w", err)
	}
	cleanup = false
	return finalName, nil
}

// ResolveLogoPath safely validates and resolves a logo filename inside logosDir.
func (s *Store) ResolveLogoPath(filename string) (string, error) {
	if filename == "" || filename == "." || filename == ".." {
		return "", ErrInvalidLogo
	}
	if strings.ContainsAny(filename, "/\\") {
		return "", ErrInvalidLogo
	}
	base := filepath.Base(filename)
	if base != filename {
		return "", ErrInvalidLogo
	}

	fullPath := filepath.Join(s.logosDir, base)
	rel, err := filepath.Rel(s.logosDir, fullPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrInvalidLogo
	}
	return fullPath, nil
}

func (s *Store) deleteLogoFile(filename string) error {
	p, err := s.ResolveLogoPath(filename)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// saveLocked atomically writes s.apps to s.appsPath via temp file + Sync + Rename.
// Caller must hold s.mu.
func (s *Store) saveLocked() error {
	payload, err := json.MarshalIndent(s.apps, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal apps.json: %w", err)
	}
	payload = append(payload, '\n')

	tmpFile, err := os.CreateTemp(s.dataDir, "apps-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp apps.json: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp apps.json: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync temp apps.json: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp apps.json: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("chmod temp apps.json: %w", err)
	}

	if err := os.Rename(tmpPath, s.appsPath); err != nil {
		return fmt.Errorf("rename apps.json: %w", err)
	}
	cleanup = false
	return nil
}

func (s *Store) uniqueIDLocked(name string) string {
	base := slugify(name)
	candidate := base
	suffix := 2
	for s.idExistsLocked(candidate) {
		candidate = fmt.Sprintf("%s-%d", base, suffix)
		suffix++
	}
	return candidate
}

func (s *Store) idExistsLocked(id string) bool {
	for _, a := range s.apps {
		if a.ID == id {
			return true
		}
	}
	return false
}

func validateApp(app App) error {
	if app.Name == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidApp)
	}
	if len(app.StartCmd) == 0 || app.StartCmd[0] == "" {
		return fmt.Errorf("%w: start_cmd must be a non-empty command list", ErrInvalidApp)
	}
	if len(app.StopCmd) == 0 || app.StopCmd[0] == "" {
		return fmt.Errorf("%w: stop_cmd must be a non-empty command list", ErrInvalidApp)
	}
	return nil
}

func cleanCmdSlice(cmd []string) []string {
	var out []string
	for _, part := range cmd {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func sanitizeLogoFilename(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return ""
	}
	return filepath.Base(name)
}

func cloneApp(a App) App {
	c := a
	if a.StatusCmd != nil {
		c.StatusCmd = append([]string(nil), a.StatusCmd...)
	}
	if a.StartCmd != nil {
		c.StartCmd = append([]string(nil), a.StartCmd...)
	}
	if a.StopCmd != nil {
		c.StopCmd = append([]string(nil), a.StopCmd...)
	}
	return c
}

func slugify(input string) string {
	lower := strings.ToLower(strings.TrimSpace(input))
	var b strings.Builder
	lastHyphen := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastHyphen = false
		} else if !lastHyphen && b.Len() > 0 {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "app"
	}
	return res
}
