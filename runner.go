package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	defaultInspectTimeout = 5 * time.Second
	defaultCommandTimeout = 120 * time.Second
	defaultPowerDelay     = 500 * time.Millisecond
	maxOutputBytes        = 16 * 1024
)

var (
	ErrInvalidPowerAction = errors.New("invalid power action")
	ErrPowerPermission    = errors.New("power action not permitted without password")
	ErrPowerInProgress    = errors.New("power action already in progress")
)

// Runner abstracts Docker/service status checks and direct command execution.
type Runner interface {
	IsRunning(ctx context.Context, containerName string) (bool, error)
	CheckStatusCmd(ctx context.Context, cmd []string) (bool, error)
	RunCommand(ctx context.Context, cmd []string) (string, error)
	Power(ctx context.Context, action string) error
}

// ExecRunner executes commands directly via os/exec without a shell.
type ExecRunner struct {
	InspectTimeout time.Duration
	CommandTimeout time.Duration
	PowerDelay     time.Duration
}

// NewExecRunner constructs an ExecRunner with sensible default timeouts.
func NewExecRunner() *ExecRunner {
	return &ExecRunner{
		InspectTimeout: defaultInspectTimeout,
		CommandTimeout: defaultCommandTimeout,
	}
}

// IsRunning checks container state using `docker inspect -f '{{.State.Running}}' <container_name>`.
func (r *ExecRunner) IsRunning(ctx context.Context, containerName string) (bool, error) {
	containerName = strings.TrimSpace(containerName)
	if containerName == "" {
		return false, nil
	}

	timeout := r.InspectTimeout
	if timeout <= 0 {
		timeout = defaultInspectTimeout
	}
	inspectCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(inspectCtx, "docker", "inspect", "-f", "{{.State.Running}}", containerName)
	outBytes, err := cmd.CombinedOutput()
	out := strings.TrimSpace(string(outBytes))
	if err != nil {
		// If the container does not exist (e.g. removed by `docker compose down`), treat it as stopped.
		if strings.Contains(strings.ToLower(out), "no such object") || strings.Contains(strings.ToLower(out), "no such container") {
			return false, nil
		}
		if out != "" {
			return false, fmt.Errorf("%w: %s", err, out)
		}
		return false, err
	}

	return strings.EqualFold(out, "true"), nil
}

// CheckStatusCmd executes a custom status command (e.g., `systemctl is-active --quiet <unit>`).
// Exit code 0 indicates running unless stdout explicitly reports false/inactive/dead/stopped;
// non-zero process exit indicates stopped.
func (r *ExecRunner) CheckStatusCmd(ctx context.Context, cmd []string) (bool, error) {
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		return false, errors.New("status command must not be empty")
	}

	timeout := r.InspectTimeout
	if timeout <= 0 {
		timeout = defaultInspectTimeout
	}
	statusCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := exec.CommandContext(statusCtx, cmd[0], cmd[1:]...)
	outBytes, err := c.CombinedOutput()
	out := strings.ToLower(strings.TrimSpace(string(outBytes)))
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return false, nil
		}
		return false, fmt.Errorf("status command %q failed: %w", cmd[0], err)
	}

	switch out {
	case "false", "inactive", "dead", "stopped":
		return false, nil
	default:
		return true, nil
	}
}

// RunCommand executes cmd[0] with cmd[1:] directly via os/exec (never via sh -c).
func (r *ExecRunner) RunCommand(ctx context.Context, cmd []string) (string, error) {
	if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
		return "", errors.New("command must not be empty")
	}

	timeout := r.CommandTimeout
	if timeout <= 0 {
		timeout = defaultCommandTimeout
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := exec.CommandContext(cmdCtx, cmd[0], cmd[1:]...)
	outBytes, err := c.CombinedOutput()
	out := truncateOutput(strings.TrimSpace(string(outBytes)), maxOutputBytes)
	if err != nil {
		if out != "" {
			return out, fmt.Errorf("command %q failed: %w (%s)", cmd[0], err, out)
		}
		return "", fmt.Errorf("command %q failed: %w", cmd[0], err)
	}
	return out, nil
}

func truncateOutput(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	return s[:limit] + "\n... [output truncated]"
}

// ToggleResult is returned by POST /api/apps/{id}/toggle.
type ToggleResult struct {
	App     AppStatus `json:"app"`
	Action  string    `json:"action"`
	Running bool      `json:"running"`
	Output  string    `json:"output,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// Manager coordinates Store persistence, per-app serialization, and Runner execution.
type Manager struct {
	store          *Store
	runner         Runner
	powerMu        sync.Mutex
	powerScheduled bool
}

// NewManager creates a Manager with the provided Store and Runner.
func NewManager(store *Store, runner Runner) *Manager {
	return &Manager{
		store:  store,
		runner: runner,
	}
}

// ListStatuses fetches all configured apps along with their live running state.
func (m *Manager) ListStatuses(ctx context.Context) []AppStatus {
	apps := m.store.List()
	statuses := make([]AppStatus, len(apps))

	var wg sync.WaitGroup
	for i, app := range apps {
		wg.Add(1)
		go func(idx int, a App) {
			defer wg.Done()
			statuses[idx] = m.GetStatus(ctx, a)
		}(i, app)
	}
	wg.Wait()

	return statuses
}

// GetStatus returns the live AppStatus for a single App.
func (m *Manager) GetStatus(ctx context.Context, app App) AppStatus {
	info := m.store.GetRuntimeInfo(app.ID)
	lastErr := info.LastError

	running, err := m.checkLiveRunning(ctx, app, info.FallbackRunning)
	if err != nil {
		running = false
		if lastErr == "" {
			lastErr = err.Error()
		}
	}

	return AppStatus{
		App:        app,
		Running:    running,
		LastOutput: info.LastOutput,
		LastError:  lastErr,
	}
}

func (m *Manager) checkLiveRunning(ctx context.Context, app App, fallback bool) (bool, error) {
	if len(app.StatusCmd) > 0 {
		return m.runner.CheckStatusCmd(ctx, app.StatusCmd)
	}
	if app.ContainerName != "" {
		return m.runner.IsRunning(ctx, app.ContainerName)
	}
	return fallback, nil
}

// Toggle serializes concurrent toggle requests per app, checks live state, and executes start_cmd or stop_cmd.
func (m *Manager) Toggle(ctx context.Context, id string) (ToggleResult, error) {
	if _, ok := m.store.Get(id); !ok {
		return ToggleResult{}, ErrAppNotFound
	}

	mu := m.store.AppMutex(id)
	mu.Lock()
	defer mu.Unlock()

	app, ok := m.store.Get(id)
	if !ok {
		return ToggleResult{}, ErrAppNotFound
	}

	info := m.store.GetRuntimeInfo(id)
	currentRunning, err := m.checkLiveRunning(ctx, app, info.FallbackRunning)
	if err != nil {
		errMsg := fmt.Sprintf("status check failed: %v", err)
		m.store.SetRuntimeInfo(id, nil, "", errMsg)
		status := m.GetStatus(ctx, app)
		return ToggleResult{
			App:     status,
			Running: status.Running,
			Error:   errMsg,
		}, err
	}

	var (
		action        string
		cmd           []string
		targetRunning bool
	)
	if currentRunning {
		action = "stopped"
		cmd = app.StopCmd
		targetRunning = false
	} else {
		action = "started"
		cmd = app.StartCmd
		targetRunning = true
	}

	output, err := m.runner.RunCommand(ctx, cmd)
	if err != nil {
		m.store.SetRuntimeInfo(id, nil, output, err.Error())
		status := m.GetStatus(ctx, app)
		return ToggleResult{
			App:     status,
			Action:  action,
			Running: status.Running,
			Output:  output,
			Error:   err.Error(),
		}, err
	}

	m.store.SetRuntimeInfo(id, &targetRunning, output, "")
	status := m.GetStatus(ctx, app)
	return ToggleResult{
		App:     status,
		Action:  action,
		Running: status.Running,
		Output:  output,
	}, nil
}

// TriggerPower validates and schedules a host shutdown or reboot action.
func (m *Manager) TriggerPower(ctx context.Context, action string) error {
	if action != "shutdown" && action != "reboot" {
		return fmt.Errorf("%w: %q", ErrInvalidPowerAction, action)
	}

	m.powerMu.Lock()
	if m.powerScheduled {
		m.powerMu.Unlock()
		return ErrPowerInProgress
	}
	m.powerScheduled = true
	m.powerMu.Unlock()

	if err := m.runner.Power(ctx, action); err != nil {
		m.powerMu.Lock()
		m.powerScheduled = false
		m.powerMu.Unlock()
		return err
	}
	return nil
}

// Power verifies permission and schedules `systemctl poweroff` or `systemctl reboot`.
func (r *ExecRunner) Power(ctx context.Context, action string) error {
	var verb string
	switch action {
	case "shutdown":
		verb = "poweroff"
	case "reboot":
		verb = "reboot"
	default:
		return fmt.Errorf("%w: %q", ErrInvalidPowerAction, action)
	}

	var cmd []string
	if os.Geteuid() == 0 {
		cmd = []string{"systemctl", verb}
	} else {
		checkCtx, cancel := context.WithTimeout(ctx, defaultInspectTimeout)
		defer cancel()
		checkCmd := exec.CommandContext(checkCtx, "sudo", "-n", "-l", "systemctl", verb)
		outBytes, err := checkCmd.CombinedOutput()
		if err != nil {
			detail := strings.TrimSpace(string(outBytes))
			if detail != "" {
				return fmt.Errorf("%w (add sudoers NOPASSWD for systemctl %s): %s", ErrPowerPermission, verb, detail)
			}
			return fmt.Errorf("%w (add sudoers NOPASSWD for systemctl %s)", ErrPowerPermission, verb)
		}
		cmd = []string{"sudo", "-n", "systemctl", verb}
	}

	delay := r.PowerDelay
	if delay <= 0 {
		delay = defaultPowerDelay
	}

	go func(args []string, wait time.Duration) {
		time.Sleep(wait)
		c := exec.Command(args[0], args[1:]...)
		if out, err := c.CombinedOutput(); err != nil {
			log.Printf("power action %q failed: %v (%s)", action, err, strings.TrimSpace(string(out)))
		}
	}(cmd, delay)

	return nil
}
