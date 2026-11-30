package compose

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ContainerState represents the runtime state of a compose service container.
type ContainerState string

const (
	StateStopped ContainerState = "stopped"
	StateRunning ContainerState = "running"
	StatePaused  ContainerState = "paused"
	StateKilled  ContainerState = "killed"
)

// ExecResult holds stdout, stderr, and exit code from ContainerDriver.Exec.
type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// ContainerDriver abstracts Docker Compose lifecycle and fault-injection primitives.
type ContainerDriver interface {
	Up(ctx context.Context) error
	Down(ctx context.Context) error
	Kill(ctx context.Context, service string) error
	Term(ctx context.Context, service string) error
	Start(ctx context.Context, service string) error
	Pause(ctx context.Context, service string) error
	Unpause(ctx context.Context, service string) error
	DisconnectNetwork(ctx context.Context, service, network string) error
	ConnectNetwork(ctx context.Context, service, network string) error
	Exec(ctx context.Context, service string, cmd []string) (ExecResult, error)
	Logs(ctx context.Context, service string, tail int) (string, error)
}

// DockerDriver implements ContainerDriver using the `docker` and `docker compose` CLIs.
type DockerDriver struct {
	ComposeFile string
	ProjectName string
	WorkDir     string
	DockerBin   string // defaults to "docker"
}

// NewDockerDriver creates a DockerDriver for composeFile and projectName.
func NewDockerDriver(composeFile, projectName, workDir string) *DockerDriver {
	return &DockerDriver{
		ComposeFile: composeFile,
		ProjectName: projectName,
		WorkDir:     workDir,
		DockerBin:   "docker",
	}
}

func (d *DockerDriver) bin() string {
	if d.DockerBin != "" {
		return d.DockerBin
	}
	return "docker"
}

func (d *DockerDriver) composeArgs(args ...string) []string {
	out := []string{"compose"}
	if d.ComposeFile != "" {
		out = append(out, "-f", d.ComposeFile)
	}
	if d.ProjectName != "" {
		out = append(out, "-p", d.ProjectName)
	}
	return append(out, args...)
}

func (d *DockerDriver) runCmd(ctx context.Context, args ...string) (ExecResult, error) {
	cmd := exec.CommandContext(ctx, d.bin(), args...)
	if d.WorkDir != "" {
		cmd.Dir = d.WorkDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := ExecResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, fmt.Errorf("compose: %s %s: %w (%s)", d.bin(), strings.Join(args, " "), err, strings.TrimSpace(res.Stderr))
	}
	return res, nil
}

// Up starts the compose stack and waits for services to be ready.
func (d *DockerDriver) Up(ctx context.Context) error {
	_, err := d.runCmd(ctx, d.composeArgs("up", "-d", "--wait", "--remove-orphans")...)
	return err
}

// Down stops and removes the compose stack and its anonymous volumes.
func (d *DockerDriver) Down(ctx context.Context) error {
	_, err := d.runCmd(ctx, d.composeArgs("down", "-v", "--remove-orphans")...)
	return err
}

// Kill sends SIGKILL to service and waits briefly until containers exit.
func (d *DockerDriver) Kill(ctx context.Context, service string) error {
	if _, err := d.runCmd(ctx, d.composeArgs("kill", "-s", "SIGKILL", service)...); err != nil {
		return err
	}
	d.waitStopped(ctx, service, 2*time.Second)
	return nil
}

// Term sends SIGTERM to service and waits briefly until containers exit so
// a subsequent Start always brings up a fresh process.
func (d *DockerDriver) Term(ctx context.Context, service string) error {
	if _, err := d.runCmd(ctx, d.composeArgs("kill", "-s", "SIGTERM", service)...); err != nil {
		return err
	}
	d.waitStopped(ctx, service, 5*time.Second)
	return nil
}

func (d *DockerDriver) waitStopped(ctx context.Context, service string, timeout time.Duration) {
	psRes, err := d.runCmd(ctx, d.composeArgs("ps", "-a", "-q", service)...)
	if err != nil {
		return
	}
	cids := strings.Fields(psRes.Stdout)
	if len(cids) == 0 {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		allStopped := true
		for _, cid := range cids {
			res, ierr := d.runCmd(ctx, "inspect", "-f", "{{.State.Running}}", cid)
			if ierr == nil && strings.TrimSpace(res.Stdout) == "true" {
				allStopped = false
				break
			}
		}
		if allStopped || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Start starts a stopped/killed service.
func (d *DockerDriver) Start(ctx context.Context, service string) error {
	_, err := d.runCmd(ctx, d.composeArgs("start", service)...)
	return err
}

// Pause pauses service via cgroups freezer.
func (d *DockerDriver) Pause(ctx context.Context, service string) error {
	_, err := d.runCmd(ctx, d.composeArgs("pause", service)...)
	return err
}

// Unpause unpauses a paused service.
func (d *DockerDriver) Unpause(ctx context.Context, service string) error {
	_, err := d.runCmd(ctx, d.composeArgs("unpause", service)...)
	return err
}

func (d *DockerDriver) resolveContainerID(ctx context.Context, service string) (string, error) {
	res, err := d.runCmd(ctx, d.composeArgs("ps", "-q", service)...)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(res.Stdout)
	if idx := strings.IndexByte(id, '\n'); idx >= 0 {
		id = strings.TrimSpace(id[:idx])
	}
	if id == "" {
		return "", fmt.Errorf("compose: no running container found for service %q", service)
	}
	return id, nil
}

func (d *DockerDriver) resolveDefaultNetwork(ctx context.Context, containerID string) (string, error) {
	res, err := d.runCmd(ctx, "inspect", "-f", "{{range $k,$v := .NetworkSettings.Networks}}{{$k}} {{end}}", containerID)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) == 0 {
		if d.ProjectName != "" {
			return d.ProjectName + "_default", nil
		}
		return "default", nil
	}
	return fields[0], nil
}

// DisconnectNetwork disconnects service from network (or its first attached network if empty).
func (d *DockerDriver) DisconnectNetwork(ctx context.Context, service, network string) error {
	cid, err := d.resolveContainerID(ctx, service)
	if err != nil {
		return err
	}
	if network == "" {
		network, err = d.resolveDefaultNetwork(ctx, cid)
		if err != nil {
			return err
		}
	}
	_, err = d.runCmd(ctx, "network", "disconnect", "-f", network, cid)
	return err
}

// ConnectNetwork connects service to network (or default project network if empty).
func (d *DockerDriver) ConnectNetwork(ctx context.Context, service, network string) error {
	cid, err := d.resolveContainerID(ctx, service)
	if err != nil {
		return err
	}
	if network == "" && d.ProjectName != "" {
		network = d.ProjectName + "_default"
	}
	if network == "" {
		return errors.New("compose: network name required for ConnectNetwork")
	}
	_, err = d.runCmd(ctx, "network", "connect", network, cid)
	return err
}

// Exec runs cmd inside service and returns its stdout/stderr/exit code.
func (d *DockerDriver) Exec(ctx context.Context, service string, cmd []string) (ExecResult, error) {
	if len(cmd) == 0 {
		return ExecResult{}, errors.New("compose: empty exec command")
	}
	args := d.composeArgs(append([]string{"exec", "-T", service}, cmd...)...)
	return d.runCmd(ctx, args...)
}

// Logs fetches container logs for service.
func (d *DockerDriver) Logs(ctx context.Context, service string, tail int) (string, error) {
	args := []string{"logs", "--no-color"}
	if tail > 0 {
		args = append(args, "--tail", strconv.Itoa(tail))
	}
	args = append(args, service)
	res, err := d.runCmd(ctx, d.composeArgs(args...)...)
	if err != nil {
		return res.Stdout + res.Stderr, err
	}
	return res.Stdout + res.Stderr, nil
}

// --- Volume / File Corruption Helpers ---

// CorruptFile mutates path deterministically according to mode (flip, zero, trunc).
func CorruptFile(path string, mode CorruptMode, seed int64) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("compose: stat %s: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("compose: %s is a directory", path)
	}
	size := info.Size()
	if size == 0 {
		return fmt.Errorf("compose: cannot corrupt empty file %s", path)
	}

	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0xa5a5a5a55a5a5a5a))

	switch mode {
	case CorruptTrunc:
		newSize := int64(0)
		if size > 1 {
			newSize = 1 + rng.Int64N(size-1)
		}
		if err := os.Truncate(path, newSize); err != nil {
			return fmt.Errorf("compose: truncate %s: %w", path, err)
		}
		return nil

	case CorruptFlip:
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("compose: open %s: %w", path, err)
		}
		defer f.Close()
		offset := rng.Int64N(size)
		var b [1]byte
		if _, err := f.ReadAt(b[:], offset); err != nil {
			return fmt.Errorf("compose: read %s: %w", path, err)
		}
		bit := uint(rng.IntN(8))
		b[0] ^= 1 << bit
		if _, err := f.WriteAt(b[:], offset); err != nil {
			return fmt.Errorf("compose: write %s: %w", path, err)
		}
		return f.Sync()

	case CorruptZero:
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("compose: open %s: %w", path, err)
		}
		defer f.Close()
		offset := rng.Int64N(size)
		zeroLen := int64(512)
		if rem := size - offset; rem < zeroLen {
			zeroLen = rem
		}
		if zeroLen <= 0 {
			zeroLen = 1
		}
		zeros := make([]byte, zeroLen)
		if _, err := f.WriteAt(zeros, offset); err != nil {
			return fmt.Errorf("compose: zero %s: %w", path, err)
		}
		return f.Sync()

	default:
		return fmt.Errorf("compose: unsupported corrupt mode %q", mode)
	}
}

// CorruptDir deterministically chooses a non-empty regular file under dir and
// applies CorruptFile to it. Returns the corrupted file path.
func CorruptDir(dir string, mode CorruptMode, seed int64) (string, error) {
	var candidates []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			candidates = append(candidates, p)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("compose: walk %s: %w", dir, err)
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("compose: no non-empty regular files in %s", dir)
	}
	sort.Strings(candidates)
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x517cc1b727220a95))
	chosen := candidates[rng.IntN(len(candidates))]
	if err := CorruptFile(chosen, mode, seed); err != nil {
		return "", err
	}
	return chosen, nil
}

// ApplyVolumeCorruption applies a corruption fault either to a local bind path
// or inside the container via driver.Exec.
func ApplyVolumeCorruption(ctx context.Context, driver ContainerDriver, svc *ServiceTarget, target string, mode CorruptMode, seed int64) error {
	path := target
	if path == "" && svc != nil {
		if svc.CorruptDir != "" {
			path = svc.CorruptDir
		} else if len(svc.Volumes) > 0 {
			path = svc.Volumes[0]
		}
	}
	if path != "" {
		if st, err := os.Stat(path); err == nil {
			if st.IsDir() {
				_, err = CorruptDir(path, mode, seed)
				return err
			}
			return CorruptFile(path, mode, seed)
		}
	}
	if driver == nil || svc == nil {
		return fmt.Errorf("compose: no accessible volume path %q for corruption", path)
	}
	if path == "" {
		path = "/var/lib/data"
	}
	// Fallback inside container for named Docker volumes.
	var cmd []string
	switch mode {
	case CorruptTrunc:
		cmd = []string{"sh", "-c", fmt.Sprintf("f=$(find %q -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && truncate -s 50%% \"$f\"", path)}
	case CorruptZero:
		cmd = []string{"sh", "-c", fmt.Sprintf("f=$(find %q -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && dd if=/dev/zero of=\"$f\" bs=64 count=1 conv=notrunc 2>/dev/null", path)}
	case CorruptFlip:
		cmd = []string{"sh", "-c", fmt.Sprintf("f=$(find %q -type f -size +0c | sort | head -n1); [ -n \"$f\" ] && printf '\\377' | dd of=\"$f\" bs=1 count=1 conv=notrunc 2>/dev/null", path)}
	default:
		return fmt.Errorf("compose: unsupported corrupt mode %q", mode)
	}
	_, err := driver.Exec(ctx, svc.Name, cmd)
	return err
}

// --- In-Memory MockDriver for Fast Unit Tests ---

// DriverOp records one invocation on MockDriver.
type DriverOp struct {
	Op      string   `json:"op"`
	Service string   `json:"service,omitempty"`
	Network string   `json:"network,omitempty"`
	Cmd     []string `json:"cmd,omitempty"`
}

// MockDriver is a thread-safe in-memory ContainerDriver for deterministic unit tests.
type MockDriver struct {
	mu           sync.Mutex
	Services     []string
	UpCount      int
	DownCount    int
	States       map[string]ContainerState
	Disconnected map[string]map[string]bool
	ServiceLogs  map[string][]string
	Ops          []DriverOp
	OnExec       func(ctx context.Context, service string, cmd []string) (ExecResult, error)
	OnOp         func(op DriverOp) error
}

// NewMockDriver creates a MockDriver initialized for services.
func NewMockDriver(services ...string) *MockDriver {
	states := make(map[string]ContainerState, len(services))
	for _, s := range services {
		states[s] = StateStopped
	}
	return &MockDriver{
		Services:     append([]string(nil), services...),
		States:       states,
		Disconnected: make(map[string]map[string]bool),
		ServiceLogs:  make(map[string][]string),
	}
}

func (m *MockDriver) recordOp(op DriverOp) error {
	m.Ops = append(m.Ops, op)
	if m.OnOp != nil {
		return m.OnOp(op)
	}
	return nil
}

// Up transitions all known services to StateRunning and clears network partitions.
func (m *MockDriver) Up(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.UpCount++
	m.Disconnected = make(map[string]map[string]bool)
	for _, s := range m.Services {
		m.States[s] = StateRunning
	}
	for s := range m.States {
		m.States[s] = StateRunning
	}
	return m.recordOp(DriverOp{Op: "up"})
}

// Down transitions all services to StateStopped.
func (m *MockDriver) Down(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.DownCount++
	for s := range m.States {
		m.States[s] = StateStopped
	}
	m.Disconnected = make(map[string]map[string]bool)
	return m.recordOp(DriverOp{Op: "down"})
}

// Kill marks service as StateKilled.
func (m *MockDriver) Kill(_ context.Context, service string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.States[service] = StateKilled
	return m.recordOp(DriverOp{Op: "kill", Service: service})
}

// Term marks service as StateStopped.
func (m *MockDriver) Term(_ context.Context, service string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.States[service] = StateStopped
	return m.recordOp(DriverOp{Op: "term", Service: service})
}

// Start marks service as StateRunning.
func (m *MockDriver) Start(_ context.Context, service string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.States[service] = StateRunning
	return m.recordOp(DriverOp{Op: "start", Service: service})
}

// Pause marks service as StatePaused.
func (m *MockDriver) Pause(_ context.Context, service string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.States[service] = StatePaused
	return m.recordOp(DriverOp{Op: "pause", Service: service})
}

// Unpause marks service as StateRunning.
func (m *MockDriver) Unpause(_ context.Context, service string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.States[service] = StateRunning
	return m.recordOp(DriverOp{Op: "unpause", Service: service})
}

// DisconnectNetwork marks service disconnected from network.
func (m *MockDriver) DisconnectNetwork(_ context.Context, service, network string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if network == "" {
		network = "default"
	}
	if m.Disconnected[service] == nil {
		m.Disconnected[service] = make(map[string]bool)
	}
	m.Disconnected[service][network] = true
	return m.recordOp(DriverOp{Op: "disconnect", Service: service, Network: network})
}

// ConnectNetwork reconnects service to network.
func (m *MockDriver) ConnectNetwork(_ context.Context, service, network string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if network == "" {
		network = "default"
	}
	if m.Disconnected[service] != nil {
		delete(m.Disconnected[service], network)
	}
	return m.recordOp(DriverOp{Op: "connect", Service: service, Network: network})
}

// Exec delegates to OnExec if set, or records the op and returns ExitCode 0.
func (m *MockDriver) Exec(ctx context.Context, service string, cmd []string) (ExecResult, error) {
	m.mu.Lock()
	_ = m.recordOp(DriverOp{Op: "exec", Service: service, Cmd: append([]string(nil), cmd...)})
	onExec := m.OnExec
	state := m.States[service]
	m.mu.Unlock()

	if state == StateKilled || state == StateStopped {
		return ExecResult{ExitCode: 1, Stderr: "container not running"}, fmt.Errorf("compose: service %q is %s", service, state)
	}
	if onExec != nil {
		return onExec(ctx, service, cmd)
	}
	return ExecResult{ExitCode: 0}, nil
}

// AppendLog appends synthetic log lines for service (useful in tests).
func (m *MockDriver) AppendLog(service string, lines ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ServiceLogs[service] = append(m.ServiceLogs[service], lines...)
}

// Logs returns recorded synthetic logs for service.
func (m *MockDriver) Logs(_ context.Context, service string, tail int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = m.recordOp(DriverOp{Op: "logs", Service: service})
	lines := m.ServiceLogs[service]
	if tail > 0 && tail < len(lines) {
		lines = lines[len(lines)-tail:]
	}
	return strings.Join(lines, "\n"), nil
}

// StateOf returns the current mocked state of service.
func (m *MockDriver) StateOf(service string) ContainerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.States[service]
}

// IsDisconnected reports whether service is currently disconnected from network.
func (m *MockDriver) IsDisconnected(service, network string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if network == "" {
		network = "default"
	}
	return m.Disconnected[service][network]
}

// SnapshotOps returns a copy of all recorded DriverOps.
func (m *MockDriver) SnapshotOps() []DriverOp {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DriverOp, len(m.Ops))
	copy(out, m.Ops)
	return out
}

// ClearLogs clears synthetic logs across all services.
func (m *MockDriver) ClearLogs() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ServiceLogs = make(map[string][]string)
}
