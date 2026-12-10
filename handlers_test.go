package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockRunner struct {
	mu           sync.Mutex
	running      map[string]bool
	executed     [][]string
	powerActions []string
	powerErr     error
	failNext     error
	delay        time.Duration
	activeCalls  int32
	maxParallel  int32
}

func newMockRunner() *mockRunner {
	return &mockRunner{
		running: make(map[string]bool),
	}
}

func (m *mockRunner) IsRunning(_ context.Context, containerName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running[containerName], nil
}

func (m *mockRunner) CheckStatusCmd(_ context.Context, cmd []string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(cmd) > 0 {
		key := cmd[len(cmd)-1]
		return m.running[key], nil
	}
	return false, nil
}

func (m *mockRunner) Power(_ context.Context, action string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.powerErr != nil {
		err := m.powerErr
		m.powerErr = nil
		return err
	}
	m.powerActions = append(m.powerActions, action)
	return nil
}

func (m *mockRunner) RunCommand(_ context.Context, cmd []string) (string, error) {
	cur := atomic.AddInt32(&m.activeCalls, 1)
	for {
		prev := atomic.LoadInt32(&m.maxParallel)
		if cur <= prev || atomic.CompareAndSwapInt32(&m.maxParallel, prev, cur) {
			break
		}
	}
	defer atomic.AddInt32(&m.activeCalls, -1)

	if m.delay > 0 {
		time.Sleep(m.delay)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	cp := append([]string(nil), cmd...)
	m.executed = append(m.executed, cp)

	if m.failNext != nil {
		err := m.failNext
		m.failNext = nil
		return "boom", err
	}

	// Simulate docker compose / docker / systemctl transitions by service/container key.
	if len(cmd) > 0 {
		last := cmd[len(cmd)-1]
		switch {
		case last == "-d":
			m.running["jellyfin"] = true
		case last == "stop":
			m.running["jellyfin"] = false
		case len(cmd) >= 2 && cmd[len(cmd)-2] == "start":
			m.running[last] = true
		case len(cmd) >= 2 && cmd[len(cmd)-2] == "stop":
			m.running[last] = false
		}
	}
	return "ok", nil
}

func TestParseCommandInput(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{
			name: "json array",
			in:   `["docker", "compose", "-f", "/srv/jellyfin/docker-compose.yml", "up", "-d"]`,
			want: []string{"docker", "compose", "-f", "/srv/jellyfin/docker-compose.yml", "up", "-d"},
		},
		{
			name: "multiline",
			in:   "docker\ncompose\n-f\n/srv/my app/docker-compose.yml\nup\n-d\n",
			want: []string{"docker", "compose", "-f", "/srv/my app/docker-compose.yml", "up", "-d"},
		},
		{
			name: "quoted single line",
			in:   `docker compose -f "/srv/my app/docker-compose.yml" up -d`,
			want: []string{"docker", "compose", "-f", "/srv/my app/docker-compose.yml", "up", "-d"},
		},
		{
			name:    "unclosed quote",
			in:      `docker compose -f "/srv/unclosed up`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCommandInput(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestHTTPEndpointsAndToggleSerialization(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	runner := newMockRunner()
	runner.delay = 25 * time.Millisecond
	mgr := NewManager(store, runner)
	srv := NewServer(store, mgr)
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// 1. GET / serves embedded UI.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("appswitch")) {
		t.Fatalf("unexpected GET / response: status=%d", resp.StatusCode)
	}

	// 2. POST /api/apps via multipart form with logo.
	var formBuf bytes.Buffer
	mw := multipart.NewWriter(&formBuf)
	_ = mw.WriteField("name", "Jellyfin")
	_ = mw.WriteField("container_name", "jellyfin")
	_ = mw.WriteField("start_cmd", "docker compose -f /srv/jellyfin/docker-compose.yml up -d")
	_ = mw.WriteField("stop_cmd", "docker compose -f /srv/jellyfin/docker-compose.yml stop")
	fw, err := mw.CreateFormFile("logo", "jellyfin.png")
	if err != nil {
		t.Fatalf("CreateFormFile failed: %v", err)
	}
	_, _ = fw.Write([]byte("pngdata"))
	_ = mw.Close()

	resp, err = http.Post(ts.URL+"/api/apps", mw.FormDataContentType(), &formBuf)
	if err != nil {
		t.Fatalf("POST /api/apps failed: %v", err)
	}
	var created AppStatus
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", resp.StatusCode)
	}
	if created.ID != "jellyfin" || created.Logo != "jellyfin.png" {
		t.Fatalf("unexpected created app: %+v", created)
	}

	// 3. GET /logos/{filename} serves uploaded logo, and rejects traversal.
	resp, err = http.Get(ts.URL + "/logos/jellyfin.png")
	if err != nil {
		t.Fatalf("GET /logos/jellyfin.png failed: %v", err)
	}
	logoBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(logoBody) != "pngdata" {
		t.Fatalf("unexpected logo response: status=%d body=%q", resp.StatusCode, string(logoBody))
	}

	resp, err = http.Get(ts.URL + "/logos/..%2Fapps.json")
	if err != nil {
		t.Fatalf("GET traversal check failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for traversal attempt, got %d", resp.StatusCode)
	}

	// 4. Concurrent POST /api/apps/{id}/toggle calls must serialize via per-app mutex.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := http.Post(ts.URL+"/api/apps/jellyfin/toggle", "application/json", nil)
			if err != nil {
				t.Errorf("toggle request failed: %v", err)
				return
			}
			r.Body.Close()
			if r.StatusCode != http.StatusOK {
				t.Errorf("expected 200 from toggle, got %d", r.StatusCode)
			}
		}()
	}
	wg.Wait()

	if maxP := atomic.LoadInt32(&runner.maxParallel); maxP != 1 {
		t.Fatalf("expected max parallel command executions for same app to be 1, got %d", maxP)
	}

	// After 2 toggles from stopped -> started -> stopped, running should be false.
	resp, err = http.Get(ts.URL + "/api/apps")
	if err != nil {
		t.Fatalf("GET /api/apps failed: %v", err)
	}
	var listed []AppStatus
	_ = json.NewDecoder(resp.Body).Decode(&listed)
	resp.Body.Close()
	if len(listed) != 1 || listed[0].Running {
		t.Fatalf("expected 1 stopped app after 2 toggles, got %+v", listed)
	}

	// 5. Failed command returns 500 with error details.
	runner.mu.Lock()
	runner.failNext = errors.New("exit status 1")
	runner.mu.Unlock()
	resp, err = http.Post(ts.URL+"/api/apps/jellyfin/toggle", "application/json", nil)
	if err != nil {
		t.Fatalf("failed toggle request error: %v", err)
	}
	var errRes ToggleResult
	_ = json.NewDecoder(resp.Body).Decode(&errRes)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || errRes.Error == "" {
		t.Fatalf("expected 500 with error message, got status=%d res=%+v", resp.StatusCode, errRes)
	}

	// 6. DELETE /api/apps/{id} removes app and logo.
	req, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/apps/jellyfin", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from DELETE, got %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/logos/jellyfin.png")
	if err != nil {
		t.Fatalf("GET deleted logo failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for deleted app logo, got %d", resp.StatusCode)
	}
}

func TestSystemdStatusCmdAPIAndExecRunner(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	runner := newMockRunner()
	mgr := NewManager(store, runner)
	srv := NewServer(store, mgr)
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// Create a systemd-backed service via JSON POST /api/apps.
	payload := `{"name":"Caddy","status_cmd":["systemctl","is-active","--quiet","caddy"],"start_cmd":["sudo","systemctl","start","caddy"],"stop_cmd":["sudo","systemctl","stop","caddy"]}`
	resp, err := http.Post(ts.URL+"/api/apps", "application/json", bytes.NewBufferString(payload))
	if err != nil {
		t.Fatalf("POST /api/apps failed: %v", err)
	}
	var created AppStatus
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d", resp.StatusCode)
	}
	if created.Running || len(created.StatusCmd) != 4 {
		t.Fatalf("unexpected created systemd app: %+v", created)
	}

	// Toggle on -> should run start_cmd and report running=true via status_cmd.
	resp, err = http.Post(ts.URL+"/api/apps/caddy/toggle", "application/json", nil)
	if err != nil {
		t.Fatalf("toggle start failed: %v", err)
	}
	var started ToggleResult
	_ = json.NewDecoder(resp.Body).Decode(&started)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !started.Running || started.Action != "started" {
		t.Fatalf("expected started & running, got status=%d res=%+v", resp.StatusCode, started)
	}

	// Toggle off -> should run stop_cmd and report running=false via status_cmd.
	resp, err = http.Post(ts.URL+"/api/apps/caddy/toggle", "application/json", nil)
	if err != nil {
		t.Fatalf("toggle stop failed: %v", err)
	}
	var stopped ToggleResult
	_ = json.NewDecoder(resp.Body).Decode(&stopped)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || stopped.Running || stopped.Action != "stopped" {
		t.Fatalf("expected stopped & not running, got status=%d res=%+v", resp.StatusCode, stopped)
	}

	// Exercise real ExecRunner.CheckStatusCmd with standard commands.
	execRunner := NewExecRunner()
	ctx := context.Background()

	if ok, err := execRunner.CheckStatusCmd(ctx, []string{"true"}); err != nil || !ok {
		t.Fatalf("expected true -> (true, nil), got (%v, %v)", ok, err)
	}
	if ok, err := execRunner.CheckStatusCmd(ctx, []string{"false"}); err != nil || ok {
		t.Fatalf("expected false -> (false, nil), got (%v, %v)", ok, err)
	}
	if ok, err := execRunner.CheckStatusCmd(ctx, []string{"echo", "inactive"}); err != nil || ok {
		t.Fatalf("expected echo inactive -> (false, nil), got (%v, %v)", ok, err)
	}
	if ok, err := execRunner.CheckStatusCmd(ctx, []string{"echo", "active"}); err != nil || !ok {
		t.Fatalf("expected echo active -> (true, nil), got (%v, %v)", ok, err)
	}
}

func TestSystemPowerEndpoints(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	runner := newMockRunner()
	mgr := NewManager(store, runner)
	srv := NewServer(store, mgr)
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// 1. GET /api/system reports power_enabled=true by default.
	resp, err := http.Get(ts.URL + "/api/system")
	if err != nil {
		t.Fatalf("GET /api/system failed: %v", err)
	}
	var sysInfo struct {
		PowerEnabled bool `json:"power_enabled"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sysInfo)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !sysInfo.PowerEnabled {
		t.Fatalf("expected power_enabled=true, got status=%d info=%+v", resp.StatusCode, sysInfo)
	}

	// 2. Invalid power action returns 400.
	resp, err = http.Post(ts.URL+"/api/system/power", "application/json", bytes.NewBufferString(`{"action":"hibernate"}`))
	if err != nil {
		t.Fatalf("POST invalid power action failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid action, got %d", resp.StatusCode)
	}

	// 3. Permission error returns 403 and does not lock future attempts.
	runner.mu.Lock()
	runner.powerErr = ErrPowerPermission
	runner.mu.Unlock()
	resp, err = http.Post(ts.URL+"/api/system/power", "application/json", bytes.NewBufferString(`{"action":"shutdown"}`))
	if err != nil {
		t.Fatalf("POST permission error failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for ErrPowerPermission, got %d", resp.StatusCode)
	}

	// 4. Valid shutdown returns 202 Accepted.
	resp, err = http.Post(ts.URL+"/api/system/power", "application/json", bytes.NewBufferString(`{"action":"shutdown"}`))
	if err != nil {
		t.Fatalf("POST shutdown failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", resp.StatusCode)
	}

	// 5. Duplicate power request returns 409 Conflict.
	resp, err = http.Post(ts.URL+"/api/system/power", "application/json", bytes.NewBufferString(`{"action":"reboot"}`))
	if err != nil {
		t.Fatalf("POST duplicate power failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", resp.StatusCode)
	}

	// 6. Disabling power actions returns 403 and power_enabled=false.
	srv.SetPowerEnabled(false)
	resp, err = http.Post(ts.URL+"/api/system/power", "application/json", bytes.NewBufferString(`{"action":"reboot"}`))
	if err != nil {
		t.Fatalf("POST disabled power failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when power disabled, got %d", resp.StatusCode)
	}
}

func TestPWAAssets(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	srv := NewServer(store, NewManager(store, newMockRunner()))
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	// Check manifest.webmanifest
	resp, err := http.Get(ts.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatalf("GET /manifest.webmanifest failed: %v", err)
	}
	manifestBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for manifest, got %d", resp.StatusCode)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("manifest is not valid JSON: %v", err)
	}
	if manifest["display"] != "standalone" {
		t.Fatalf("expected display=standalone, got %v", manifest["display"])
	}

	// Check sw.js
	resp, err = http.Get(ts.URL + "/sw.js")
	if err != nil {
		t.Fatalf("GET /sw.js failed: %v", err)
	}
	swBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(swBytes, []byte("appswitch-shell")) {
		t.Fatalf("unexpected /sw.js response: status=%d", resp.StatusCode)
	}

	// Check PNG icons
	for _, path := range []string{"/icon-192.png", "/icon-512.png"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		iconBytes, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(iconBytes) < 100 || string(iconBytes[:4]) != "\x89PNG" {
			t.Fatalf("unexpected %s response: status=%d len=%d", path, resp.StatusCode, len(iconBytes))
		}
	}
}
