package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
)

// Default .kavach compose paths.
const (
	DefaultKavachDir      = ".kavach"
	DefaultComposeConfig  = ".kavach/compose.yaml"
	DefaultWorkloadDir    = ".kavach/workload"
	DefaultChecksDir      = ".kavach/checks"
	DefaultFindingsDir    = ".kavach/findings"
	DefaultCapsulesSubdir = ".kavach/capsules"
)

// ComposeConfig represents .kavach/compose.yaml.
type ComposeConfig struct {
	BaseDir     string          `json:"-"`
	ComposeFile string          `json:"compose_file"`
	ProjectName string          `json:"project_name,omitempty"`
	Services    []ServiceTarget `json:"services,omitempty"`
	Proxies     []ProxyConfig   `json:"proxies,omitempty"`
	Workload    WorkloadConfig  `json:"workload,omitempty"`
	Checks      ChecksConfig    `json:"checks,omitempty"`
	Explore     ExploreConfig   `json:"explore,omitempty"`
}

// ServiceTarget configures a service under fault exploration.
type ServiceTarget struct {
	Name       string   `json:"name"`
	Image      string   `json:"image,omitempty"`
	Ports      []int    `json:"ports,omitempty"`
	DependsOn  []string `json:"depends_on,omitempty"`
	Volumes    []string `json:"volumes,omitempty"`
	Networks   []string `json:"networks,omitempty"`
	HealthURL  string   `json:"health_url,omitempty"`
	HealthCmd  []string `json:"health_cmd,omitempty"`
	Faultable  bool     `json:"faultable"`
	CorruptDir string   `json:"corrupt_dir,omitempty"`
}

// ProxyConfig configures a fault-injecting reverse proxy in front of a service.
type ProxyConfig struct {
	Name        string `json:"name"`
	Service     string `json:"service"`
	Mode        string `json:"mode,omitempty"` // "http" (default) or "tcp"
	ListenAddr  string `json:"listen_addr"`
	TargetAddr  string `json:"target_addr"`
	CapturePath string `json:"capture_path,omitempty"`
	MatchByStep bool   `json:"match_by_step,omitempty"`
}

// WorkloadConfig configures workload discovery and execution.
type WorkloadConfig struct {
	Dir          string             `json:"dir,omitempty"`
	Timeout      time.Duration      `json:"timeout,omitempty"`
	Steps        int                `json:"steps,omitempty"`
	Concurrency  int                `json:"concurrency,omitempty"`
	HTTPTarget   string             `json:"http_target,omitempty"`
	HTTPRequests []HTTPWorkloadStep `json:"http_requests,omitempty"`
	// Events is a file of events, one per line. Each run gets them in
	// $KAVACH_BATCH_DIR, ordered and split into batches as its schedule says.
	Events string `json:"events,omitempty"`
	// BatchSizes are the batch sizes to explore; the baseline uses the first.
	BatchSizes []int `json:"batch_sizes,omitempty"`
	// Orders are the event orders to explore: late, reverse, shuffle.
	Orders []string `json:"orders,omitempty"`
}

// HTTPWorkloadStep defines a built-in HTTP step for workloads without shell scripts.
type HTTPWorkloadStep struct {
	Name           string            `json:"name,omitempty"`
	Method         string            `json:"method"`
	Path           string            `json:"path"`
	Headers        map[string]string `json:"headers,omitempty"`
	Body           string            `json:"body,omitempty"`
	ExpectedStatus int               `json:"expected_status,omitempty"`
}

// ChecksConfig configures invariant/oracle check execution.
type ChecksConfig struct {
	Dir               string        `json:"dir,omitempty"`
	SQLService        string        `json:"sql_service,omitempty"`
	SQLCommand        []string      `json:"sql_command,omitempty"`
	Timeout           time.Duration `json:"timeout,omitempty"`
	PollInterval      time.Duration `json:"poll_interval,omitempty"`
	ErrorLogPatterns  []string      `json:"error_log_patterns,omitempty"`
	IgnoreLogPatterns []string      `json:"ignore_log_patterns,omitempty"`
}

// ExploreConfig configures randomized schedule exploration and shrinking.
type ExploreConfig struct {
	Trials         int           `json:"trials,omitempty"`
	Seed           int64         `json:"seed,omitempty"`
	MaxFaults      int           `json:"max_faults,omitempty"`
	ConfirmRuns    int           `json:"confirm_runs,omitempty"`
	Shrink         bool          `json:"shrink,omitempty"`
	ExcludeKinds   []string      `json:"exclude_kinds,omitempty"`
	OutputDir      string        `json:"output_dir,omitempty"`
	VerifyBaseline bool          `json:"verify_baseline,omitempty"`
	RecoveryWait   time.Duration `json:"recovery_wait,omitempty"`
}

// InitResult reports what Init created and discovered.
type InitResult struct {
	ComposeFile  string         `json:"compose_file"`
	ConfigPath   string         `json:"config_path"`
	WorkloadDir  string         `json:"workload_dir"`
	ChecksDir    string         `json:"checks_dir"`
	CreatedFiles []string       `json:"created_files"`
	Spec         *ComposeSpec   `json:"spec"`
	Config       *ComposeConfig `json:"config"`
}

// DefaultComposeConfigValues populates sensible defaults for empty fields on ComposeConfig.
func DefaultComposeConfigValues(cfg *ComposeConfig) {
	if cfg.Workload.Dir == "" {
		cfg.Workload.Dir = DefaultWorkloadDir
	}
	if cfg.Workload.Timeout <= 0 {
		cfg.Workload.Timeout = 60 * time.Second
	}
	if cfg.Workload.Steps <= 0 {
		cfg.Workload.Steps = 8
	}
	if cfg.Workload.Concurrency <= 0 {
		cfg.Workload.Concurrency = 1
	}
	if cfg.Workload.Events != "" {
		if len(cfg.Workload.BatchSizes) == 0 {
			cfg.Workload.BatchSizes = slices.Clone(defaultBatchSizes)
		}
		if len(cfg.Workload.Orders) == 0 {
			cfg.Workload.Orders = slices.Clone(allOrders)
		}
	}
	if cfg.Checks.Dir == "" {
		cfg.Checks.Dir = DefaultChecksDir
	}
	if cfg.Checks.Timeout <= 0 {
		cfg.Checks.Timeout = 30 * time.Second
	}
	if cfg.Checks.PollInterval <= 0 {
		cfg.Checks.PollInterval = 500 * time.Millisecond
	}
	if cfg.Explore.Trials <= 0 {
		cfg.Explore.Trials = 25
	}
	if cfg.Explore.MaxFaults <= 0 {
		cfg.Explore.MaxFaults = 3
	}
	if cfg.Explore.ConfirmRuns <= 0 {
		cfg.Explore.ConfirmRuns = 2
	}
	if cfg.Explore.OutputDir == "" {
		cfg.Explore.OutputDir = DefaultFindingsDir
	}
	if cfg.Explore.RecoveryWait <= 0 {
		cfg.Explore.RecoveryWait = 200 * time.Millisecond
	}
}

// LoadComposeConfig reads and validates .kavach/compose.yaml.
func LoadComposeConfig(path string) (*ComposeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("compose: read config %s: %w", path, err)
	}
	cfg, err := ParseComposeConfig(data)
	if err != nil {
		return nil, err
	}
	if abs, err := filepath.Abs(path); err == nil {
		dir := filepath.Dir(abs)
		if filepath.Base(dir) == DefaultKavachDir {
			dir = filepath.Dir(dir)
		}
		cfg.BaseDir = dir
	}
	return cfg, nil
}

// ParseComposeConfig parses .kavach/compose.yaml bytes with zero external dependencies.
func ParseComposeConfig(data []byte) (*ComposeConfig, error) {
	root, err := kconfig.ParseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("compose: parse config YAML: %w", err)
	}
	if root.Kind != kconfig.YAMLMap {
		return nil, errors.New("compose: config root must be a mapping")
	}

	cfg := &ComposeConfig{
		ComposeFile: root.Field("compose_file").StringValue(),
		ProjectName: root.Field("project_name").StringValue(),
	}

	if svcs := root.Field("services"); svcs != nil {
		if svcs.Kind != kconfig.YAMLSeq {
			return nil, errors.New("compose: config \"services\" must be a sequence")
		}
		for _, it := range svcs.Items {
			st, err := parseServiceTarget(it)
			if err != nil {
				return nil, err
			}
			cfg.Services = append(cfg.Services, st)
		}
	}

	if proxies := root.Field("proxies"); proxies != nil {
		if proxies.Kind != kconfig.YAMLSeq {
			return nil, errors.New("compose: config \"proxies\" must be a sequence")
		}
		for _, it := range proxies.Items {
			pc, err := parseProxyConfig(it)
			if err != nil {
				return nil, err
			}
			cfg.Proxies = append(cfg.Proxies, pc)
		}
	}

	if wl := root.Field("workload"); wl != nil && wl.Kind == kconfig.YAMLMap {
		if err := parseWorkloadConfig(wl, &cfg.Workload); err != nil {
			return nil, err
		}
	}
	if ch := root.Field("checks"); ch != nil && ch.Kind == kconfig.YAMLMap {
		if err := parseChecksConfig(ch, &cfg.Checks); err != nil {
			return nil, err
		}
	}
	if ex := root.Field("explore"); ex != nil && ex.Kind == kconfig.YAMLMap {
		if err := parseExploreConfig(ex, &cfg.Explore); err != nil {
			return nil, err
		}
	}

	DefaultComposeConfigValues(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readOpt[T any](node *kconfig.YAMLNode, key, section string, parse func(string) (T, error), dst *T) error {
	if s := node.Field(key).StringValue(); s != "" {
		v, err := parse(s)
		if err != nil {
			return fmt.Errorf("compose: %s %s %q: %w", section, key, s, err)
		}
		*dst = v
	}
	return nil
}

func parseInt64Base10(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

func parseServiceTarget(node *kconfig.YAMLNode) (ServiceTarget, error) {
	if node.Kind != kconfig.YAMLMap {
		return ServiceTarget{}, errors.New("compose: service entry must be a mapping")
	}
	st := ServiceTarget{
		Name:       node.Field("name").StringValue(),
		Image:      node.Field("image").StringValue(),
		HealthURL:  node.Field("health_url").StringValue(),
		CorruptDir: node.Field("corrupt_dir").StringValue(),
		Faultable:  true,
		DependsOn:  readStringSeq(node.Field("depends_on")),
		Volumes:    readStringSeq(node.Field("volumes")),
		Networks:   readStringSeq(node.Field("networks")),
		HealthCmd:  readStringSeq(node.Field("health_cmd")),
	}
	if f := node.Field("faultable"); f != nil {
		b, err := strconv.ParseBool(f.StringValue())
		if err != nil {
			return st, fmt.Errorf("compose: service %q faultable: %w", st.Name, err)
		}
		st.Faultable = b
	}
	if p := node.Field("ports"); p != nil && p.Kind == kconfig.YAMLSeq {
		for _, it := range p.Items {
			port, err := strconv.Atoi(it.StringValue())
			if err != nil {
				return st, fmt.Errorf("compose: service %q port %q: %w", st.Name, it.StringValue(), err)
			}
			st.Ports = append(st.Ports, port)
		}
	}
	return st, nil
}

func parseProxyConfig(node *kconfig.YAMLNode) (ProxyConfig, error) {
	if node.Kind != kconfig.YAMLMap {
		return ProxyConfig{}, errors.New("compose: proxy entry must be a mapping")
	}
	pc := ProxyConfig{
		Name:        node.Field("name").StringValue(),
		Service:     node.Field("service").StringValue(),
		Mode:        "http",
		ListenAddr:  node.Field("listen_addr").StringValue(),
		TargetAddr:  node.Field("target_addr").StringValue(),
		CapturePath: node.Field("capture_path").StringValue(),
	}
	if m := node.Field("mode").StringValue(); m != "" {
		pc.Mode = strings.ToLower(m)
	}
	if f := node.Field("match_by_step"); f != nil {
		b, err := strconv.ParseBool(f.StringValue())
		if err != nil {
			return pc, fmt.Errorf("compose: proxy %q match_by_step: %w", pc.Name, err)
		}
		pc.MatchByStep = b
	}
	if pc.Name == "" {
		pc.Name = pc.Service
	}
	return pc, nil
}

func parseWorkloadConfig(node *kconfig.YAMLNode, wl *WorkloadConfig) error {
	wl.Dir = node.Field("dir").StringValue()
	wl.HTTPTarget = node.Field("http_target").StringValue()
	if err := readOpt(node, "timeout", "workload", time.ParseDuration, &wl.Timeout); err != nil {
		return err
	}
	if err := readOpt(node, "steps", "workload", strconv.Atoi, &wl.Steps); err != nil {
		return err
	}
	if err := readOpt(node, "concurrency", "workload", strconv.Atoi, &wl.Concurrency); err != nil {
		return err
	}
	wl.Events = node.Field("events").StringValue()
	wl.Orders = readStringSeq(node.Field("orders"))
	for _, s := range readStringSeq(node.Field("batch_sizes")) {
		n, err := strconv.Atoi(s)
		if err != nil {
			return fmt.Errorf("compose: invalid workload batch_sizes entry %q", s)
		}
		wl.BatchSizes = append(wl.BatchSizes, n)
	}
	if reqs := node.Field("http_requests"); reqs != nil && reqs.Kind == kconfig.YAMLSeq {
		for _, it := range reqs.Items {
			if it.Kind != kconfig.YAMLMap {
				return errors.New("compose: workload http_requests entry must be a mapping")
			}
			step := HTTPWorkloadStep{
				Name:   it.Field("name").StringValue(),
				Method: "GET",
				Path:   it.Field("path").StringValue(),
				Body:   it.Field("body").StringValue(),
			}
			if m := it.Field("method").StringValue(); m != "" {
				step.Method = strings.ToUpper(m)
			}
			if err := readOpt(it, "expected_status", "workload", strconv.Atoi, &step.ExpectedStatus); err != nil {
				return err
			}
			if h := it.Field("headers"); h != nil && h.Kind == kconfig.YAMLMap {
				step.Headers = make(map[string]string, len(h.Keys))
				for _, k := range h.Keys {
					step.Headers[k] = h.Fields[k].StringValue()
				}
			}
			wl.HTTPRequests = append(wl.HTTPRequests, step)
		}
	}
	return nil
}

func parseChecksConfig(node *kconfig.YAMLNode, ch *ChecksConfig) error {
	ch.Dir = node.Field("dir").StringValue()
	ch.SQLService = node.Field("sql_service").StringValue()
	ch.SQLCommand = readStringSeq(node.Field("sql_command"))
	if err := readOpt(node, "timeout", "checks", time.ParseDuration, &ch.Timeout); err != nil {
		return err
	}
	if err := readOpt(node, "poll_interval", "checks", time.ParseDuration, &ch.PollInterval); err != nil {
		return err
	}
	ch.ErrorLogPatterns = readStringSeq(node.Field("error_log_patterns"))
	ch.IgnoreLogPatterns = readStringSeq(node.Field("ignore_log_patterns"))
	return nil
}

func parseExploreConfig(node *kconfig.YAMLNode, ex *ExploreConfig) error {
	if err := readOpt(node, "trials", "explore", strconv.Atoi, &ex.Trials); err != nil {
		return err
	}
	if err := readOpt(node, "seed", "explore", parseInt64Base10, &ex.Seed); err != nil {
		return err
	}
	if err := readOpt(node, "max_faults", "explore", strconv.Atoi, &ex.MaxFaults); err != nil {
		return err
	}
	if err := readOpt(node, "confirm_runs", "explore", strconv.Atoi, &ex.ConfirmRuns); err != nil {
		return err
	}
	if err := readOpt(node, "shrink", "explore", strconv.ParseBool, &ex.Shrink); err != nil {
		return err
	}
	if err := readOpt(node, "verify_baseline", "explore", strconv.ParseBool, &ex.VerifyBaseline); err != nil {
		return err
	}
	ex.OutputDir = node.Field("output_dir").StringValue()
	if err := readOpt(node, "recovery_wait", "explore", time.ParseDuration, &ex.RecoveryWait); err != nil {
		return err
	}
	ex.ExcludeKinds = readStringSeq(node.Field("exclude_kinds"))
	return nil
}

func readStringSeq(node *kconfig.YAMLNode) []string {
	if node == nil {
		return nil
	}
	if node.Kind == kconfig.YAMLScalar {
		if s := node.StringValue(); s != "" {
			return []string{s}
		}
		return nil
	}
	if node.Kind != kconfig.YAMLSeq {
		return nil
	}
	out := make([]string, 0, len(node.Items))
	for _, it := range node.Items {
		if s := it.StringValue(); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Validate checks ComposeConfig invariants.
func (c *ComposeConfig) Validate() error {
	if c == nil {
		return errors.New("compose: nil config")
	}
	seenSvc := make(map[string]bool, len(c.Services))
	for _, s := range c.Services {
		if strings.TrimSpace(s.Name) == "" {
			return errors.New("compose: service entry missing name")
		}
		if seenSvc[s.Name] {
			return fmt.Errorf("compose: duplicate service %q", s.Name)
		}
		seenSvc[s.Name] = true
	}
	for _, p := range c.Proxies {
		if p.Service == "" {
			return fmt.Errorf("compose: proxy %q missing service", p.Name)
		}
		if p.Mode != "" && p.Mode != "http" && p.Mode != "tcp" {
			return fmt.Errorf("compose: proxy %q unsupported mode %q", p.Name, p.Mode)
		}
		if p.TargetAddr == "" {
			return fmt.Errorf("compose: proxy %q missing target_addr", p.Name)
		}
	}
	if err := validateVariations(c.Workload); err != nil {
		return err
	}
	if c.Explore.Trials < 0 || c.Explore.MaxFaults < 0 || c.Explore.ConfirmRuns < 0 {
		return errors.New("compose: explore trials/max_faults/confirm_runs cannot be negative")
	}
	return nil
}

// WriteComposeConfig serializes cfg to path atomically.
func WriteComposeConfig(path string, cfg *ComposeConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := cfg.MarshalYAML()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// MarshalYAML renders ComposeConfig into clean YAML.
func (c *ComposeConfig) MarshalYAML() ([]byte, error) {
	if c == nil {
		return nil, errors.New("compose: nil config")
	}
	var w kconfig.YAMLWriter
	w.Line("# Kavach Docker Compose fault-exploration configuration")
	w.KVAlways(0, "compose_file", c.ComposeFile)
	w.KV(0, "project_name", c.ProjectName)

	if len(c.Services) > 0 {
		w.Line("services:")
		for _, s := range c.Services {
			w.Line("  - name: " + kconfig.FormatYAMLScalar(s.Name))
			w.KV(4, "image", s.Image)
			if len(s.Ports) > 0 {
				ports := make([]string, len(s.Ports))
				for i, p := range s.Ports {
					ports[i] = strconv.Itoa(p)
				}
				w.Raw(4, "ports", "["+strings.Join(ports, ", ")+"]")
			}
			w.List(4, "depends_on", s.DependsOn)
			w.List(4, "volumes", s.Volumes)
			w.List(4, "networks", s.Networks)
			w.KV(4, "health_url", s.HealthURL)
			w.List(4, "health_cmd", s.HealthCmd)
			w.KV(4, "corrupt_dir", s.CorruptDir)
			w.BoolAlways(4, "faultable", s.Faultable)
		}
	}
	if len(c.Proxies) > 0 {
		w.Line("proxies:")
		for _, p := range c.Proxies {
			w.Line("  - name: " + kconfig.FormatYAMLScalar(p.Name))
			w.KVAlways(4, "service", p.Service)
			w.KV(4, "mode", p.Mode)
			w.KVAlways(4, "listen_addr", p.ListenAddr)
			w.KVAlways(4, "target_addr", p.TargetAddr)
			w.KV(4, "capture_path", p.CapturePath)
			w.Bool(4, "match_by_step", p.MatchByStep)
		}
	}

	w.Line("workload:")
	w.KVAlways(2, "dir", c.Workload.Dir)
	if c.Workload.Timeout > 0 {
		w.KVAlways(2, "timeout", c.Workload.Timeout.String())
	}
	w.Int(2, "steps", c.Workload.Steps)
	w.Int(2, "concurrency", c.Workload.Concurrency)
	w.KV(2, "http_target", c.Workload.HTTPTarget)
	w.KV(2, "events", c.Workload.Events)
	if len(c.Workload.BatchSizes) > 0 {
		sizes := make([]string, len(c.Workload.BatchSizes))
		for i, n := range c.Workload.BatchSizes {
			sizes[i] = strconv.Itoa(n)
		}
		w.Raw(2, "batch_sizes", "["+strings.Join(sizes, ", ")+"]")
	}
	w.List(2, "orders", c.Workload.Orders)

	w.Line("checks:")
	w.KVAlways(2, "dir", c.Checks.Dir)
	w.KV(2, "sql_service", c.Checks.SQLService)
	w.List(2, "sql_command", c.Checks.SQLCommand)
	if c.Checks.Timeout > 0 {
		w.KVAlways(2, "timeout", c.Checks.Timeout.String())
	}
	if c.Checks.PollInterval > 0 {
		w.KVAlways(2, "poll_interval", c.Checks.PollInterval.String())
	}
	w.List(2, "error_log_patterns", c.Checks.ErrorLogPatterns)
	w.List(2, "ignore_log_patterns", c.Checks.IgnoreLogPatterns)

	w.Line("explore:")
	w.Raw(2, "trials", strconv.Itoa(c.Explore.Trials))
	w.Raw(2, "seed", strconv.FormatInt(c.Explore.Seed, 10))
	w.Raw(2, "max_faults", strconv.Itoa(c.Explore.MaxFaults))
	w.Raw(2, "confirm_runs", strconv.Itoa(c.Explore.ConfirmRuns))
	w.BoolAlways(2, "shrink", c.Explore.Shrink)
	w.BoolAlways(2, "verify_baseline", c.Explore.VerifyBaseline)
	if c.Explore.RecoveryWait > 0 {
		w.KVAlways(2, "recovery_wait", c.Explore.RecoveryWait.String())
	}
	w.List(2, "exclude_kinds", c.Explore.ExcludeKinds)
	w.KV(2, "output_dir", c.Explore.OutputDir)

	return w.Bytes(), nil
}

// Init scaffolds .kavach/compose.yaml, .kavach/workload/, and .kavach/checks/
// for repoDir using composeFile (or auto-discovering docker-compose.yml / compose.yaml).
// When auto is true, Init also creates starter smoke workload & check scripts if
// those directories are empty.
func Init(repoDir, composeFile string, auto bool) (*InitResult, error) {
	if repoDir == "" {
		repoDir = "."
	}
	if composeFile == "" {
		composeFile = FindComposeFile(repoDir)
		if composeFile == "" {
			return nil, fmt.Errorf("compose: no compose.yaml or docker-compose.yml found in %s", repoDir)
		}
	} else if !filepath.IsAbs(composeFile) {
		if _, err := os.Stat(composeFile); err != nil {
			candidate := filepath.Join(repoDir, composeFile)
			if _, err2 := os.Stat(candidate); err2 == nil {
				composeFile = candidate
			}
		}
	}

	spec, err := LoadComposeSpec(composeFile)
	if err != nil {
		return nil, err
	}

	relCompose := composeFile
	if r, err := filepath.Rel(repoDir, composeFile); err == nil && !strings.HasPrefix(r, "..") {
		relCompose = filepath.ToSlash(r)
	}

	cfg := buildConfigFromSpec(relCompose, spec)

	workloadDir := filepath.Join(repoDir, DefaultWorkloadDir)
	checksDir := filepath.Join(repoDir, DefaultChecksDir)
	configPath := filepath.Join(repoDir, DefaultComposeConfig)

	if err := os.MkdirAll(workloadDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(checksDir, 0o755); err != nil {
		return nil, err
	}

	var created []string
	if _, err := os.Stat(configPath); os.IsNotExist(err) || auto {
		if err := WriteComposeConfig(configPath, cfg); err != nil {
			return nil, err
		}
		created = append(created, configPath)
	}

	if auto {
		if emptyDir(workloadDir) {
			p := filepath.Join(workloadDir, "serial_01_smoke.sh")
			if err := os.WriteFile(p, []byte(buildStarterWorkload(cfg)), 0o755); err != nil {
				return nil, err
			}
			created = append(created, p)
		}
		if emptyDir(checksDir) {
			p := filepath.Join(checksDir, "eventually_01_ready.sh")
			if err := os.WriteFile(p, []byte(buildStarterCheck(cfg)), 0o755); err != nil {
				return nil, err
			}
			created = append(created, p)
		}
	}

	return &InitResult{
		ComposeFile:  relCompose,
		ConfigPath:   configPath,
		WorkloadDir:  workloadDir,
		ChecksDir:    checksDir,
		CreatedFiles: created,
		Spec:         spec,
		Config:       cfg,
	}, nil
}

func buildConfigFromSpec(relCompose string, spec *ComposeSpec) *ComposeConfig {
	cfg := &ComposeConfig{
		ComposeFile: relCompose,
		ProjectName: spec.Name,
		Explore: ExploreConfig{
			Trials:         25,
			Seed:           1,
			MaxFaults:      3,
			ConfirmRuns:    2,
			Shrink:         true,
			VerifyBaseline: true,
			OutputDir:      DefaultFindingsDir,
			RecoveryWait:   250 * time.Millisecond,
		},
	}

	var sqlSvc string
	for _, name := range spec.ServiceOrder {
		svc := spec.Services[name]
		target := ServiceTarget{
			Name:      name,
			Image:     svc.Image,
			Faultable: true,
			Networks:  append([]string(nil), svc.Networks...),
		}
		for _, d := range svc.DependsOn {
			target.DependsOn = append(target.DependsOn, d.Service)
		}
		for _, p := range svc.Ports {
			if p.Published > 0 {
				target.Ports = append(target.Ports, p.Published)
			} else if p.Target > 0 {
				target.Ports = append(target.Ports, p.Target)
			}
		}
		for _, v := range svc.Volumes {
			if v.Source != "" {
				target.Volumes = append(target.Volumes, v.Source)
			} else if v.Target != "" {
				target.Volumes = append(target.Volumes, v.Target)
			}
			if v.Type == "bind" && !v.ReadOnly && !looksLikeConfigFile(v.Source) && target.CorruptDir == "" {
				target.CorruptDir = v.Source
			}
		}
		imgLower := strings.ToLower(svc.Image)
		if sqlSvc == "" && isSQLImage(imgLower) {
			sqlSvc = name
		}
		if len(target.Ports) > 0 && !isInfraImage(imgLower) {
			target.HealthURL = fmt.Sprintf("http://127.0.0.1:%d/", target.Ports[0])
			cfg.Proxies = append(cfg.Proxies, ProxyConfig{
				Name:       name + "-proxy",
				Service:    name,
				Mode:       "http",
				ListenAddr: "127.0.0.1:0",
				TargetAddr: fmt.Sprintf("127.0.0.1:%d", target.Ports[0]),
			})
		}
		cfg.Services = append(cfg.Services, target)
	}
	if sqlSvc != "" {
		cfg.Checks.SQLService = sqlSvc
	}
	DefaultComposeConfigValues(cfg)
	return cfg
}

func isSQLImage(imgLower string) bool {
	return strings.Contains(imgLower, "postgres") || strings.Contains(imgLower, "mysql") || strings.Contains(imgLower, "mariadb")
}

func looksLikeConfigFile(src string) bool {
	s := strings.TrimSpace(src)
	if s == "" {
		return true
	}
	clean := filepath.Clean(s)
	if clean == "." || clean == "/" || strings.HasPrefix(clean, "/var/run/") || clean == "/var/run" {
		return true
	}
	switch strings.ToLower(filepath.Ext(s)) {
	case ".ini", ".conf", ".cfg", ".yml", ".yaml", ".json", ".toml", ".sql", ".sh", ".crt", ".pem", ".key", ".env", ".sock":
		return true
	}
	return false
}

func isInfraImage(img string) bool {
	for _, kw := range []string{
		"postgres", "mysql", "mariadb", "pgbouncer", "redis", "mongo",
		"clickhouse", "typesense", "meilisearch", "minio",
		"kafka", "redpanda", "rabbitmq", "nats", "zookeeper", "etcd",
		"prometheus", "grafana", "jaeger", "tempo", "loki", "otel",
		"mailhog", "mailpit", "localstack", "vector", "envoy",
		"curlimages", "alpine", "busybox", "debian", "ubuntu",
	} {
		if strings.Contains(img, kw) {
			return true
		}
	}
	return false
}

func emptyDir(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

func buildStarterWorkload(cfg *ComposeConfig) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\nset -euo pipefail\n")
	b.WriteString("# Record acknowledged, failed, and unknown operation IDs to:\n")
	b.WriteString("#   $KAVACH_ACKED  $KAVACH_FAILED  $KAVACH_UNKNOWN\n")
	b.WriteString("# Exit nonzero only if the workload could not finish: that run is inconclusive.\n")
	b.WriteString("# Report a broken rule from a check, or print KAVACH_VIOLATION=<what broke>.\n")
	b.WriteString("# With workload.events set, send each file of \"$KAVACH_BATCH_DIR\"/*.jsonl in turn:\n")
	b.WriteString("# kavach then explores batch sizes and event orders.\n")
	if len(cfg.Proxies) > 0 {
		b.WriteString("TARGET=\"${KAVACH_PROXY_URL:-http://" + cfg.Proxies[0].TargetAddr + "}\"\n")
		b.WriteString("echo \"smoke workload targeting $TARGET\"\n")
	} else {
		b.WriteString("echo \"smoke workload running\"\n")
	}
	return b.String()
}

func buildStarterCheck(cfg *ComposeConfig) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# kavach: within=15s poll=1s\n")
	b.WriteString("set -euo pipefail\n")
	if len(cfg.Proxies) > 0 {
		b.WriteString("TARGET=\"${KAVACH_TARGET_URL:-http://" + cfg.Proxies[0].TargetAddr + "}\"\n")
		b.WriteString("curl -sf \"$TARGET\" >/dev/null || exit 1\n")
	} else {
		b.WriteString("exit 0\n")
	}
	return b.String()
}

// SortedServices returns service names sorted alphabetically for deterministic iteration.
func (c *ComposeConfig) SortedServices() []string {
	names := make([]string, 0, len(c.Services))
	for _, s := range c.Services {
		names = append(names, s.Name)
	}
	sort.Strings(names)
	return names
}
