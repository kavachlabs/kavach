// Package compose implements Kavach's black-box Docker Compose fault-exploration
// runner, deterministic schedule grammar/shrinker, HTTP/TCP fault proxy with
// optional .kavach v0.2 capsule capture, and standalone repro.sh exporter.
package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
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

var composeCandidateFiles = []string{
	"compose.yaml",
	"compose.yml",
	"docker-compose.yaml",
	"docker-compose.yml",
}

// ComposeSpec is the parsed subset of a docker-compose.yml / compose.yaml file.
type ComposeSpec struct {
	Version      string                     `json:"version,omitempty"`
	Name         string                     `json:"name,omitempty"`
	Services     map[string]*ComposeService `json:"services"`
	ServiceOrder []string                   `json:"service_order,omitempty"`
	Volumes      []string                   `json:"volumes,omitempty"`
	Networks     []string                   `json:"networks,omitempty"`
}

// ComposeService describes one service extracted from a compose file.
type ComposeService struct {
	Name          string            `json:"name"`
	Image         string            `json:"image,omitempty"`
	Build         string            `json:"build,omitempty"`
	ContainerName string            `json:"container_name,omitempty"`
	Command       []string          `json:"command,omitempty"`
	Ports         []PortMapping     `json:"ports,omitempty"`
	DependsOn     []DependsOnEntry  `json:"depends_on,omitempty"`
	Volumes       []VolumeMount     `json:"volumes,omitempty"`
	Environment   map[string]string `json:"environment,omitempty"`
	EnvOrder      []string          `json:"env_order,omitempty"`
	Networks      []string          `json:"networks,omitempty"`
}

// PortMapping describes a published/target port entry in a compose service.
type PortMapping struct {
	Raw       string `json:"raw,omitempty"`
	HostIP    string `json:"host_ip,omitempty"`
	Published int    `json:"published,omitempty"`
	Target    int    `json:"target,omitempty"`
	Protocol  string `json:"protocol,omitempty"`
}

// DependsOnEntry describes a service dependency and optional condition.
type DependsOnEntry struct {
	Service   string `json:"service"`
	Condition string `json:"condition,omitempty"`
}

// VolumeMount describes a volume attached to a compose service.
type VolumeMount struct {
	Raw      string `json:"raw,omitempty"`
	Type     string `json:"type,omitempty"` // bind, volume, tmpfs
	Source   string `json:"source,omitempty"`
	Target   string `json:"target,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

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

// FindComposeFile finds a compose file inside dir or returns "".
func FindComposeFile(dir string) string {
	if dir == "" {
		dir = "."
	}
	for _, name := range composeCandidateFiles {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// LoadComposeSpec reads and parses a docker-compose.yml or compose.yaml file.
func LoadComposeSpec(path string) (*ComposeSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("compose: read %s: %w", path, err)
	}
	return ParseComposeSpec(data)
}

// ParseComposeSpec parses docker-compose.yml / compose.yaml bytes with zero external dependencies.
func ParseComposeSpec(data []byte) (*ComposeSpec, error) {
	root, err := parseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("compose: parse compose YAML: %w", err)
	}
	if root.kind != yamlMap {
		return nil, errors.New("compose: top-level YAML must be a mapping")
	}

	spec := &ComposeSpec{
		Services: make(map[string]*ComposeService),
	}
	if v, ok := root.fields["version"]; ok && v.kind == yamlScalar {
		spec.Version = v.scalar
	}
	if n, ok := root.fields["name"]; ok && n.kind == yamlScalar {
		spec.Name = n.scalar
	}
	if vols, ok := root.fields["volumes"]; ok && vols.kind == yamlMap {
		spec.Volumes = append(spec.Volumes, vols.keys...)
	}
	if nets, ok := root.fields["networks"]; ok && nets.kind == yamlMap {
		spec.Networks = append(spec.Networks, nets.keys...)
	}

	svcsNode, ok := root.fields["services"]
	if !ok {
		return nil, errors.New("compose: missing top-level \"services\" mapping")
	}
	if svcsNode.kind != yamlMap {
		return nil, errors.New("compose: \"services\" must be a mapping")
	}

	for _, name := range svcsNode.keys {
		svcNode := svcsNode.fields[name]
		svc, err := parseComposeService(name, svcNode)
		if err != nil {
			return nil, fmt.Errorf("compose: service %q: %w", name, err)
		}
		spec.Services[name] = svc
		spec.ServiceOrder = append(spec.ServiceOrder, name)
	}
	return spec, nil
}

func parseComposeService(name string, node *yamlNode) (*ComposeService, error) {
	if node == nil || node.kind != yamlMap {
		return nil, errors.New("service definition must be a mapping")
	}
	svc := &ComposeService{
		Name:        name,
		Environment: make(map[string]string),
	}

	if img, ok := node.fields["image"]; ok && img.kind == yamlScalar {
		svc.Image = img.scalar
	}
	if cn, ok := node.fields["container_name"]; ok && cn.kind == yamlScalar {
		svc.ContainerName = cn.scalar
	}
	if b, ok := node.fields["build"]; ok {
		switch b.kind {
		case yamlScalar:
			svc.Build = b.scalar
		case yamlMap:
			if ctx, ok := b.fields["context"]; ok {
				svc.Build = ctx.scalar
			}
		}
	}
	if cmd, ok := node.fields["command"]; ok {
		switch cmd.kind {
		case yamlScalar:
			if cmd.scalar != "" {
				svc.Command = strings.Fields(cmd.scalar)
			}
		case yamlSeq:
			for _, it := range cmd.items {
				svc.Command = append(svc.Command, it.scalar)
			}
		}
	}
	if ports, ok := node.fields["ports"]; ok && ports.kind == yamlSeq {
		for _, p := range ports.items {
			pm, err := parsePortMapping(p)
			if err != nil {
				return nil, err
			}
			svc.Ports = append(svc.Ports, pm)
		}
	}
	if deps, ok := node.fields["depends_on"]; ok {
		switch deps.kind {
		case yamlSeq:
			for _, it := range deps.items {
				if it.scalar != "" {
					svc.DependsOn = append(svc.DependsOn, DependsOnEntry{Service: it.scalar})
				}
			}
		case yamlMap:
			for _, depName := range deps.keys {
				entry := DependsOnEntry{Service: depName}
				if depBody := deps.fields[depName]; depBody != nil && depBody.kind == yamlMap {
					if cond, ok := depBody.fields["condition"]; ok {
						entry.Condition = cond.scalar
					}
				}
				svc.DependsOn = append(svc.DependsOn, entry)
			}
		}
	}
	if vols, ok := node.fields["volumes"]; ok && vols.kind == yamlSeq {
		for _, v := range vols.items {
			vm := parseVolumeMount(v)
			svc.Volumes = append(svc.Volumes, vm)
		}
	}
	if env, ok := node.fields["environment"]; ok {
		switch env.kind {
		case yamlMap:
			for _, k := range env.keys {
				svc.Environment[k] = env.fields[k].scalar
				svc.EnvOrder = append(svc.EnvOrder, k)
			}
		case yamlSeq:
			for _, it := range env.items {
				k, v, hasEq := strings.Cut(it.scalar, "=")
				if !hasEq {
					svc.Environment[k] = ""
				} else {
					svc.Environment[k] = v
				}
				svc.EnvOrder = append(svc.EnvOrder, k)
			}
		}
	}
	if nets, ok := node.fields["networks"]; ok {
		switch nets.kind {
		case yamlSeq:
			for _, it := range nets.items {
				if it.scalar != "" {
					svc.Networks = append(svc.Networks, it.scalar)
				}
			}
		case yamlMap:
			svc.Networks = append(svc.Networks, nets.keys...)
		}
	}
	return svc, nil
}

func parsePortMapping(node *yamlNode) (PortMapping, error) {
	if node.kind == yamlMap {
		pm := PortMapping{Protocol: "tcp"}
		if t, ok := node.fields["target"]; ok {
			pm.Target, _ = strconv.Atoi(expandComposeVar(t.scalar))
		}
		if p, ok := node.fields["published"]; ok {
			pm.Published, _ = strconv.Atoi(expandComposeVar(p.scalar))
		}
		if h, ok := node.fields["host_ip"]; ok {
			pm.HostIP = expandComposeVar(h.scalar)
		}
		if proto, ok := node.fields["protocol"]; ok && proto.scalar != "" {
			pm.Protocol = expandComposeVar(proto.scalar)
		}
		pm.Raw = fmt.Sprintf("%d:%d/%s", pm.Published, pm.Target, pm.Protocol)
		return pm, nil
	}

	raw := expandComposeVar(strings.TrimSpace(node.scalar))
	pm := PortMapping{Raw: raw, Protocol: "tcp"}
	mainPart := raw
	if before, after, ok := strings.Cut(raw, "/"); ok {
		mainPart = before
		if after != "" {
			pm.Protocol = after
		}
	}
	parts := strings.Split(mainPart, ":")
	switch len(parts) {
	case 1:
		t, err := parseComposePortInt(parts[0])
		if err != nil {
			return pm, fmt.Errorf("invalid port %q", raw)
		}
		pm.Target = t
	case 2:
		pub, err1 := parseComposePortInt(parts[0])
		tgt, err2 := parseComposePortInt(parts[1])
		if err1 != nil || err2 != nil {
			return pm, fmt.Errorf("invalid port %q", raw)
		}
		pm.Published = pub
		pm.Target = tgt
	case 3:
		pm.HostIP = parts[0]
		pub, err1 := parseComposePortInt(parts[1])
		tgt, err2 := parseComposePortInt(parts[2])
		if err1 != nil || err2 != nil {
			return pm, fmt.Errorf("invalid port %q", raw)
		}
		pm.Published = pub
		pm.Target = tgt
	default:
		return pm, fmt.Errorf("invalid port mapping %q", raw)
	}
	return pm, nil
}

func parseComposePortInt(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" || (strings.Contains(s, "${") && strings.Contains(s, "}")) {
		return 0, nil
	}
	return strconv.Atoi(s)
}

// expandComposeVar expands Docker Compose ${VAR:-default}, ${VAR-default}, and
// ${VAR} expressions using os.LookupEnv while honoring $$ escapes.
func expandComposeVar(s string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == '$' {
			b.WriteByte('$')
			i++
			continue
		}
		if i+1 < len(s) && s[i+1] == '{' {
			endRel := strings.IndexByte(s[i+2:], '}')
			if endRel >= 0 {
				expr := s[i+2 : i+2+endRel]
				if name, def, ok := strings.Cut(expr, ":-"); ok {
					if v, set := os.LookupEnv(name); set && v != "" {
						b.WriteString(v)
					} else {
						b.WriteString(def)
					}
				} else if name, def, ok := strings.Cut(expr, "-"); ok {
					if v, set := os.LookupEnv(name); set {
						b.WriteString(v)
					} else {
						b.WriteString(def)
					}
				} else if v, set := os.LookupEnv(expr); set {
					b.WriteString(v)
				} else {
					b.WriteString(s[i : i+3+endRel])
				}
				i += 2 + endRel
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func parseVolumeMount(node *yamlNode) VolumeMount {
	if node.kind == yamlMap {
		vm := VolumeMount{Type: "volume"}
		if t, ok := node.fields["type"]; ok && t.scalar != "" {
			vm.Type = t.scalar
		}
		if s, ok := node.fields["source"]; ok {
			vm.Source = s.scalar
		}
		if t, ok := node.fields["target"]; ok {
			vm.Target = t.scalar
		}
		if ro, ok := node.fields["read_only"]; ok {
			vm.ReadOnly = ro.scalar == "true" || ro.scalar == "1"
		}
		vm.Raw = vm.Source + ":" + vm.Target
		return vm
	}
	raw := strings.TrimSpace(node.scalar)
	vm := VolumeMount{Raw: raw}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		vm.Type = "volume"
		vm.Target = parts[0]
	case 2:
		vm.Source = parts[0]
		vm.Target = parts[1]
		vm.Type = inferVolumeType(vm.Source)
	default:
		vm.Source = parts[0]
		vm.Target = parts[1]
		vm.Type = inferVolumeType(vm.Source)
		for _, opt := range strings.Split(parts[2], ",") {
			if strings.TrimSpace(opt) == "ro" {
				vm.ReadOnly = true
			}
		}
	}
	return vm
}

func inferVolumeType(src string) string {
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~") {
		return "bind"
	}
	return "volume"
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
	root, err := parseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("compose: parse config YAML: %w", err)
	}
	if root.kind != yamlMap {
		return nil, errors.New("compose: config root must be a mapping")
	}

	cfg := &ComposeConfig{}
	if n, ok := root.fields["compose_file"]; ok {
		cfg.ComposeFile = n.scalar
	}
	if n, ok := root.fields["project_name"]; ok {
		cfg.ProjectName = n.scalar
	}

	if svcs, ok := root.fields["services"]; ok {
		if svcs.kind != yamlSeq {
			return nil, errors.New("compose: config \"services\" must be a sequence")
		}
		for _, it := range svcs.items {
			st, err := parseServiceTarget(it)
			if err != nil {
				return nil, err
			}
			cfg.Services = append(cfg.Services, st)
		}
	}

	if proxies, ok := root.fields["proxies"]; ok {
		if proxies.kind != yamlSeq {
			return nil, errors.New("compose: config \"proxies\" must be a sequence")
		}
		for _, it := range proxies.items {
			pc, err := parseProxyConfig(it)
			if err != nil {
				return nil, err
			}
			cfg.Proxies = append(cfg.Proxies, pc)
		}
	}

	if wl, ok := root.fields["workload"]; ok && wl.kind == yamlMap {
		if err := parseWorkloadConfig(wl, &cfg.Workload); err != nil {
			return nil, err
		}
	}
	if ch, ok := root.fields["checks"]; ok && ch.kind == yamlMap {
		if err := parseChecksConfig(ch, &cfg.Checks); err != nil {
			return nil, err
		}
	}
	if ex, ok := root.fields["explore"]; ok && ex.kind == yamlMap {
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

func parseServiceTarget(node *yamlNode) (ServiceTarget, error) {
	if node.kind != yamlMap {
		return ServiceTarget{}, errors.New("compose: service entry must be a mapping")
	}
	st := ServiceTarget{Faultable: true}
	if n, ok := node.fields["name"]; ok {
		st.Name = n.scalar
	}
	if n, ok := node.fields["image"]; ok {
		st.Image = n.scalar
	}
	if n, ok := node.fields["health_url"]; ok {
		st.HealthURL = n.scalar
	}
	if n, ok := node.fields["corrupt_dir"]; ok {
		st.CorruptDir = n.scalar
	}
	if n, ok := node.fields["faultable"]; ok {
		b, err := strconv.ParseBool(n.scalar)
		if err != nil {
			return st, fmt.Errorf("compose: service %q faultable: %w", st.Name, err)
		}
		st.Faultable = b
	}
	if p, ok := node.fields["ports"]; ok && p.kind == yamlSeq {
		for _, it := range p.items {
			port, err := strconv.Atoi(it.scalar)
			if err != nil {
				return st, fmt.Errorf("compose: service %q port %q: %w", st.Name, it.scalar, err)
			}
			st.Ports = append(st.Ports, port)
		}
	}
	st.DependsOn = readStringSeq(node.fields["depends_on"])
	st.Volumes = readStringSeq(node.fields["volumes"])
	st.Networks = readStringSeq(node.fields["networks"])
	st.HealthCmd = readStringSeq(node.fields["health_cmd"])
	return st, nil
}

func parseProxyConfig(node *yamlNode) (ProxyConfig, error) {
	if node.kind != yamlMap {
		return ProxyConfig{}, errors.New("compose: proxy entry must be a mapping")
	}
	pc := ProxyConfig{Mode: "http"}
	if n, ok := node.fields["name"]; ok {
		pc.Name = n.scalar
	}
	if n, ok := node.fields["service"]; ok {
		pc.Service = n.scalar
	}
	if n, ok := node.fields["mode"]; ok && n.scalar != "" {
		pc.Mode = strings.ToLower(n.scalar)
	}
	if n, ok := node.fields["listen_addr"]; ok {
		pc.ListenAddr = n.scalar
	}
	if n, ok := node.fields["target_addr"]; ok {
		pc.TargetAddr = n.scalar
	}
	if n, ok := node.fields["capture_path"]; ok {
		pc.CapturePath = n.scalar
	}
	if n, ok := node.fields["match_by_step"]; ok {
		b, err := strconv.ParseBool(n.scalar)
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

func parseWorkloadConfig(node *yamlNode, wl *WorkloadConfig) error {
	if n, ok := node.fields["dir"]; ok {
		wl.Dir = n.scalar
	}
	if n, ok := node.fields["http_target"]; ok {
		wl.HTTPTarget = n.scalar
	}
	if n, ok := node.fields["timeout"]; ok && n.scalar != "" {
		d, err := time.ParseDuration(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: workload timeout %q: %w", n.scalar, err)
		}
		wl.Timeout = d
	}
	if n, ok := node.fields["steps"]; ok && n.scalar != "" {
		v, err := strconv.Atoi(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: workload steps %q: %w", n.scalar, err)
		}
		wl.Steps = v
	}
	if n, ok := node.fields["concurrency"]; ok && n.scalar != "" {
		v, err := strconv.Atoi(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: workload concurrency %q: %w", n.scalar, err)
		}
		wl.Concurrency = v
	}
	if reqs, ok := node.fields["http_requests"]; ok && reqs.kind == yamlSeq {
		for _, it := range reqs.items {
			if it.kind != yamlMap {
				return errors.New("compose: workload http_requests entry must be a mapping")
			}
			step := HTTPWorkloadStep{Method: "GET"}
			if v, ok := it.fields["name"]; ok {
				step.Name = v.scalar
			}
			if v, ok := it.fields["method"]; ok && v.scalar != "" {
				step.Method = strings.ToUpper(v.scalar)
			}
			if v, ok := it.fields["path"]; ok {
				step.Path = v.scalar
			}
			if v, ok := it.fields["body"]; ok {
				step.Body = v.scalar
			}
			if v, ok := it.fields["expected_status"]; ok && v.scalar != "" {
				code, err := strconv.Atoi(v.scalar)
				if err != nil {
					return fmt.Errorf("compose: expected_status %q: %w", v.scalar, err)
				}
				step.ExpectedStatus = code
			}
			if h, ok := it.fields["headers"]; ok && h.kind == yamlMap {
				step.Headers = make(map[string]string, len(h.keys))
				for _, k := range h.keys {
					step.Headers[k] = h.fields[k].scalar
				}
			}
			wl.HTTPRequests = append(wl.HTTPRequests, step)
		}
	}
	return nil
}

func parseChecksConfig(node *yamlNode, ch *ChecksConfig) error {
	if n, ok := node.fields["dir"]; ok {
		ch.Dir = n.scalar
	}
	if n, ok := node.fields["sql_service"]; ok {
		ch.SQLService = n.scalar
	}
	ch.SQLCommand = readStringSeq(node.fields["sql_command"])
	if n, ok := node.fields["timeout"]; ok && n.scalar != "" {
		d, err := time.ParseDuration(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: checks timeout %q: %w", n.scalar, err)
		}
		ch.Timeout = d
	}
	if n, ok := node.fields["poll_interval"]; ok && n.scalar != "" {
		d, err := time.ParseDuration(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: checks poll_interval %q: %w", n.scalar, err)
		}
		ch.PollInterval = d
	}
	ch.ErrorLogPatterns = readStringSeq(node.fields["error_log_patterns"])
	ch.IgnoreLogPatterns = readStringSeq(node.fields["ignore_log_patterns"])
	return nil
}

func parseExploreConfig(node *yamlNode, ex *ExploreConfig) error {
	if n, ok := node.fields["trials"]; ok && n.scalar != "" {
		v, err := strconv.Atoi(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore trials %q: %w", n.scalar, err)
		}
		ex.Trials = v
	}
	if n, ok := node.fields["seed"]; ok && n.scalar != "" {
		v, err := strconv.ParseInt(n.scalar, 10, 64)
		if err != nil {
			return fmt.Errorf("compose: explore seed %q: %w", n.scalar, err)
		}
		ex.Seed = v
	}
	if n, ok := node.fields["max_faults"]; ok && n.scalar != "" {
		v, err := strconv.Atoi(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore max_faults %q: %w", n.scalar, err)
		}
		ex.MaxFaults = v
	}
	if n, ok := node.fields["confirm_runs"]; ok && n.scalar != "" {
		v, err := strconv.Atoi(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore confirm_runs %q: %w", n.scalar, err)
		}
		ex.ConfirmRuns = v
	}
	if n, ok := node.fields["shrink"]; ok && n.scalar != "" {
		b, err := strconv.ParseBool(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore shrink %q: %w", n.scalar, err)
		}
		ex.Shrink = b
	}
	if n, ok := node.fields["verify_baseline"]; ok && n.scalar != "" {
		b, err := strconv.ParseBool(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore verify_baseline %q: %w", n.scalar, err)
		}
		ex.VerifyBaseline = b
	}
	if n, ok := node.fields["output_dir"]; ok {
		ex.OutputDir = n.scalar
	}
	if n, ok := node.fields["recovery_wait"]; ok && n.scalar != "" {
		d, err := time.ParseDuration(n.scalar)
		if err != nil {
			return fmt.Errorf("compose: explore recovery_wait %q: %w", n.scalar, err)
		}
		ex.RecoveryWait = d
	}
	ex.ExcludeKinds = readStringSeq(node.fields["exclude_kinds"])
	return nil
}

func readStringSeq(node *yamlNode) []string {
	if node == nil {
		return nil
	}
	if node.kind == yamlScalar && node.scalar != "" {
		return []string{node.scalar}
	}
	if node.kind != yamlSeq {
		return nil
	}
	out := make([]string, 0, len(node.items))
	for _, it := range node.items {
		if it.scalar != "" {
			out = append(out, it.scalar)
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
	var b strings.Builder
	b.WriteString("# Kavach Docker Compose fault-exploration configuration\n")
	writeYAMLKV(&b, 0, "compose_file", c.ComposeFile)
	if c.ProjectName != "" {
		writeYAMLKV(&b, 0, "project_name", c.ProjectName)
	}
	if len(c.Services) > 0 {
		b.WriteString("services:\n")
		for _, s := range c.Services {
			fmt.Fprintf(&b, "  - name: %s\n", yamlQuote(s.Name))
			if s.Image != "" {
				writeYAMLKV(&b, 4, "image", s.Image)
			}
			if len(s.Ports) > 0 {
				b.WriteString("    ports: [")
				for i, p := range s.Ports {
					if i > 0 {
						b.WriteString(", ")
					}
					b.WriteString(strconv.Itoa(p))
				}
				b.WriteString("]\n")
			}
			if len(s.DependsOn) > 0 {
				writeYAMLInlineList(&b, 4, "depends_on", s.DependsOn)
			}
			if len(s.Volumes) > 0 {
				writeYAMLInlineList(&b, 4, "volumes", s.Volumes)
			}
			if len(s.Networks) > 0 {
				writeYAMLInlineList(&b, 4, "networks", s.Networks)
			}
			if s.HealthURL != "" {
				writeYAMLKV(&b, 4, "health_url", s.HealthURL)
			}
			if len(s.HealthCmd) > 0 {
				writeYAMLInlineList(&b, 4, "health_cmd", s.HealthCmd)
			}
			if s.CorruptDir != "" {
				writeYAMLKV(&b, 4, "corrupt_dir", s.CorruptDir)
			}
			fmt.Fprintf(&b, "    faultable: %t\n", s.Faultable)
		}
	}
	if len(c.Proxies) > 0 {
		b.WriteString("proxies:\n")
		for _, p := range c.Proxies {
			fmt.Fprintf(&b, "  - name: %s\n", yamlQuote(p.Name))
			writeYAMLKV(&b, 4, "service", p.Service)
			if p.Mode != "" {
				writeYAMLKV(&b, 4, "mode", p.Mode)
			}
			writeYAMLKV(&b, 4, "listen_addr", p.ListenAddr)
			writeYAMLKV(&b, 4, "target_addr", p.TargetAddr)
			if p.CapturePath != "" {
				writeYAMLKV(&b, 4, "capture_path", p.CapturePath)
			}
			if p.MatchByStep {
				b.WriteString("    match_by_step: true\n")
			}
		}
	}

	b.WriteString("workload:\n")
	writeYAMLKV(&b, 2, "dir", c.Workload.Dir)
	if c.Workload.Timeout > 0 {
		writeYAMLKV(&b, 2, "timeout", c.Workload.Timeout.String())
	}
	if c.Workload.Steps > 0 {
		fmt.Fprintf(&b, "  steps: %d\n", c.Workload.Steps)
	}
	if c.Workload.Concurrency > 0 {
		fmt.Fprintf(&b, "  concurrency: %d\n", c.Workload.Concurrency)
	}
	if c.Workload.HTTPTarget != "" {
		writeYAMLKV(&b, 2, "http_target", c.Workload.HTTPTarget)
	}

	b.WriteString("checks:\n")
	writeYAMLKV(&b, 2, "dir", c.Checks.Dir)
	if c.Checks.SQLService != "" {
		writeYAMLKV(&b, 2, "sql_service", c.Checks.SQLService)
	}
	if len(c.Checks.SQLCommand) > 0 {
		writeYAMLInlineList(&b, 2, "sql_command", c.Checks.SQLCommand)
	}
	if c.Checks.Timeout > 0 {
		writeYAMLKV(&b, 2, "timeout", c.Checks.Timeout.String())
	}
	if c.Checks.PollInterval > 0 {
		writeYAMLKV(&b, 2, "poll_interval", c.Checks.PollInterval.String())
	}
	if len(c.Checks.ErrorLogPatterns) > 0 {
		writeYAMLInlineList(&b, 2, "error_log_patterns", c.Checks.ErrorLogPatterns)
	}
	if len(c.Checks.IgnoreLogPatterns) > 0 {
		writeYAMLInlineList(&b, 2, "ignore_log_patterns", c.Checks.IgnoreLogPatterns)
	}

	b.WriteString("explore:\n")
	fmt.Fprintf(&b, "  trials: %d\n", c.Explore.Trials)
	fmt.Fprintf(&b, "  seed: %d\n", c.Explore.Seed)
	fmt.Fprintf(&b, "  max_faults: %d\n", c.Explore.MaxFaults)
	fmt.Fprintf(&b, "  confirm_runs: %d\n", c.Explore.ConfirmRuns)
	fmt.Fprintf(&b, "  shrink: %t\n", c.Explore.Shrink)
	fmt.Fprintf(&b, "  verify_baseline: %t\n", c.Explore.VerifyBaseline)
	if c.Explore.RecoveryWait > 0 {
		writeYAMLKV(&b, 2, "recovery_wait", c.Explore.RecoveryWait.String())
	}
	if len(c.Explore.ExcludeKinds) > 0 {
		writeYAMLInlineList(&b, 2, "exclude_kinds", c.Explore.ExcludeKinds)
	}
	if c.Explore.OutputDir != "" {
		writeYAMLKV(&b, 2, "output_dir", c.Explore.OutputDir)
	}

	return []byte(b.String()), nil
}

func writeYAMLKV(b *strings.Builder, indent int, key, val string) {
	b.WriteString(strings.Repeat(" ", indent))
	b.WriteString(key)
	b.WriteString(": ")
	b.WriteString(yamlQuote(val))
	b.WriteByte('\n')
}

func writeYAMLInlineList(b *strings.Builder, indent int, key string, vals []string) {
	b.WriteString(strings.Repeat(" ", indent))
	b.WriteString(key)
	b.WriteString(": [")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(yamlQuote(v))
	}
	b.WriteString("]\n")
}

func yamlQuote(s string) string {
	if s == "" {
		return `""`
	}
	needsQuote := strings.ContainsAny(s, ":#{}[]&*!|>'\"%@`,") ||
		strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") ||
		strings.HasPrefix(s, "-") || s == "true" || s == "false" || s == "null"
	if !needsQuote {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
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
			content := buildStarterWorkload(cfg)
			if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
				return nil, err
			}
			created = append(created, p)
		}
		if emptyDir(checksDir) {
			p := filepath.Join(checksDir, "eventually_01_ready.sh")
			content := buildStarterCheck(cfg)
			if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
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
		if sqlSvc == "" && (strings.Contains(imgLower, "postgres") || strings.Contains(imgLower, "mysql") || strings.Contains(imgLower, "mariadb")) {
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

func looksLikeConfigFile(src string) bool {
	s := strings.TrimSpace(src)
	if s == "" {
		return true
	}
	clean := filepath.Clean(s)
	if clean == "." || clean == "/" || strings.HasPrefix(clean, "/var/run/") || clean == "/var/run" {
		return true
	}
	ext := strings.ToLower(filepath.Ext(s))
	switch ext {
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
	if err != nil {
		return false
	}
	return len(entries) == 0
}

func buildStarterWorkload(cfg *ComposeConfig) string {
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\nset -euo pipefail\n")
	b.WriteString("# Record acknowledged, failed, and unknown operation IDs to:\n")
	b.WriteString("#   $KAVACH_ACKED  $KAVACH_FAILED  $KAVACH_UNKNOWN\n")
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

// --- Zero-dependency YAML subset parser ---

type yamlKind int

const (
	yamlScalar yamlKind = iota
	yamlMap
	yamlSeq
)

type yamlNode struct {
	kind   yamlKind
	scalar string
	quoted bool
	line   int
	keys   []string
	fields map[string]*yamlNode
	items  []*yamlNode
}

type yamlLine struct {
	num    int
	indent int
	text   string
}

func parseYAML(data []byte) (*yamlNode, error) {
	lines, err := preprocessYAML(string(data))
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return &yamlNode{kind: yamlMap, fields: map[string]*yamlNode{}}, nil
	}
	anchors := map[string]*yamlNode{}
	node, next, err := parseYAMLBlock(lines, 0, lines[0].indent, anchors)
	if err != nil {
		return nil, err
	}
	if next < len(lines) {
		return nil, fmt.Errorf("line %d: unexpected content %q", lines[next].num, lines[next].text)
	}
	return node, nil
}

func preprocessYAML(src string) ([]yamlLine, error) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	rawLines := strings.Split(src, "\n")
	var out []yamlLine
	for i, raw := range rawLines {
		lineNum := i + 1
		indent := 0
		for indent < len(raw) {
			if raw[indent] == ' ' {
				indent++
			} else if raw[indent] == '\t' {
				return nil, fmt.Errorf("line %d: tabs are not allowed for YAML indentation", lineNum)
			} else {
				break
			}
		}
		trimmed := stripYAMLComment(raw[indent:])
		trimmed = strings.TrimRight(trimmed, " \t")
		if trimmed == "" || trimmed == "---" || trimmed == "..." {
			continue
		}
		out = append(out, yamlLine{num: lineNum, indent: indent, text: trimmed})
	}
	return out, nil
}

func stripYAMLComment(s string) string {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return s[:i]
			}
		}
	}
	return s
}

func cloneYAMLNode(n *yamlNode) *yamlNode {
	if n == nil {
		return nil
	}
	cp := *n
	if len(n.keys) > 0 {
		cp.keys = append([]string(nil), n.keys...)
	}
	if n.fields != nil {
		cp.fields = make(map[string]*yamlNode, len(n.fields))
		for k, v := range n.fields {
			cp.fields[k] = cloneYAMLNode(v)
		}
	}
	if len(n.items) > 0 {
		cp.items = make([]*yamlNode, len(n.items))
		for i, it := range n.items {
			cp.items[i] = cloneYAMLNode(it)
		}
	}
	return &cp
}

func extractYAMLAnchor(s string) (anchor, rest string) {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "&") {
		return "", t
	}
	i := 1
	for i < len(t) && t[i] != ' ' && t[i] != '\t' && t[i] != '[' && t[i] != '{' {
		i++
	}
	if i == 1 {
		return "", t
	}
	return t[1:i], strings.TrimSpace(t[i:])
}

func isYAMLAliasToken(t string) (string, bool) {
	if len(t) > 1 && t[0] == '*' && !strings.ContainsAny(t[1:], " \t*/[]{},\"'") {
		return t[1:], true
	}
	return "", false
}

func collectYAMLFlow(lines []yamlLine, pos int, initial string) (string, int, error) {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(initial))
	inSingle, inDouble, escaped := false, false, false
	depth := 0
	scan := func(seg string) {
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			if escaped {
				escaped = false
				continue
			}
			if inDouble {
				if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if c == '\'' {
					if i+1 < len(seg) && seg[i+1] == '\'' {
						i++
						continue
					}
					inSingle = false
				}
				continue
			}
			switch c {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '[', '{':
				depth++
			case ']', '}':
				if depth > 0 {
					depth--
				}
			}
		}
	}
	scan(b.String())
	for depth > 0 {
		pos++
		if pos >= len(lines) {
			return "", pos, fmt.Errorf("line %d: unterminated YAML flow collection", lines[pos-1].num)
		}
		seg := strings.TrimSpace(lines[pos].text)
		b.WriteByte(' ')
		b.WriteString(seg)
		scan(seg)
	}
	return b.String(), pos + 1, nil
}

func parseYAMLBlock(lines []yamlLine, pos, baseIndent int, anchors map[string]*yamlNode) (*yamlNode, int, error) {
	if pos >= len(lines) {
		return &yamlNode{kind: yamlScalar}, pos, nil
	}
	t := lines[pos].text
	if strings.HasPrefix(t, "[") || strings.HasPrefix(t, "{") {
		flowText, nextPos, err := collectYAMLFlow(lines, pos, t)
		if err != nil {
			return nil, pos, err
		}
		node, err := parseYAMLValueToken(flowText, lines[pos].num, anchors)
		if err != nil {
			return nil, pos, err
		}
		return node, nextPos, nil
	}
	if isYAMLSeqItem(t) {
		return parseYAMLSeq(lines, pos, baseIndent, anchors)
	}
	return parseYAMLMap(lines, pos, baseIndent, anchors)
}

func isYAMLSeqItem(text string) bool {
	return text == "-" || strings.HasPrefix(text, "- ")
}

func parseYAMLSeq(lines []yamlLine, pos, baseIndent int, anchors map[string]*yamlNode) (*yamlNode, int, error) {
	seq := &yamlNode{kind: yamlSeq, line: lines[pos].num}
	for pos < len(lines) {
		ln := lines[pos]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, pos, fmt.Errorf("line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if !isYAMLSeqItem(ln.text) {
			break
		}
		rest := ""
		if len(ln.text) > 1 {
			rest = strings.TrimLeft(ln.text[1:], " ")
		}
		itemIndent := ln.indent + 2
		if len(ln.text) > 1 {
			spaces := len(ln.text) - 1 - len(rest)
			if spaces > 0 {
				itemIndent = ln.indent + 1 + spaces
			}
		}
		itemAnchor, rem := extractYAMLAnchor(rest)
		if rem == "" {
			pos++
			var child *yamlNode
			if pos < len(lines) && lines[pos].indent > ln.indent {
				var next int
				var err error
				child, next, err = parseYAMLBlock(lines, pos, lines[pos].indent, anchors)
				if err != nil {
					return nil, next, err
				}
				pos = next
			} else {
				child = &yamlNode{kind: yamlScalar, line: ln.num}
			}
			if itemAnchor != "" {
				anchors[itemAnchor] = child
			}
			seq.items = append(seq.items, child)
			continue
		}
		if k, v, isKV := splitYAMLKeyVal(rem); isKV {
			itemMap := &yamlNode{
				kind:   yamlMap,
				line:   ln.num,
				fields: make(map[string]*yamlNode),
			}
			valNode, nextPos, err := parseYAMLMapValue(lines, pos, itemIndent, v, ln.num, anchors)
			if err != nil {
				return nil, nextPos, err
			}
			var merges []*yamlNode
			if k == "<<" {
				if valNode.kind == yamlSeq {
					merges = append(merges, valNode.items...)
				} else {
					merges = append(merges, valNode)
				}
			} else {
				itemMap.keys = append(itemMap.keys, k)
				itemMap.fields[k] = valNode
			}
			pos = nextPos
			if pos < len(lines) && lines[pos].indent == itemIndent && !isYAMLSeqItem(lines[pos].text) {
				cont, next, err := parseYAMLMap(lines, pos, itemIndent, anchors)
				if err != nil {
					return nil, next, err
				}
				for _, ck := range cont.keys {
					if _, dup := itemMap.fields[ck]; !dup {
						itemMap.keys = append(itemMap.keys, ck)
					}
					itemMap.fields[ck] = cont.fields[ck]
				}
				pos = next
			}
			if len(merges) > 0 {
				if err := applyYAMLMerges(itemMap, merges); err != nil {
					return nil, pos, err
				}
			}
			if itemAnchor != "" {
				anchors[itemAnchor] = itemMap
			}
			seq.items = append(seq.items, itemMap)
			continue
		}
		if strings.HasPrefix(rem, "[") || strings.HasPrefix(rem, "{") {
			flowText, nextPos, err := collectYAMLFlow(lines, pos, rem)
			if err != nil {
				return nil, pos, err
			}
			itemNode, err := parseYAMLValueToken(flowText, ln.num, anchors)
			if err != nil {
				return nil, pos, err
			}
			if itemAnchor != "" {
				anchors[itemAnchor] = itemNode
			}
			seq.items = append(seq.items, itemNode)
			pos = nextPos
			continue
		}
		itemNode, err := parseYAMLValueToken(rem, ln.num, anchors)
		if err != nil {
			return nil, pos, err
		}
		if itemAnchor != "" {
			anchors[itemAnchor] = itemNode
		}
		seq.items = append(seq.items, itemNode)
		pos++
	}
	return seq, pos, nil
}

func applyYAMLMerges(m *yamlNode, merges []*yamlNode) error {
	for _, src := range merges {
		if src == nil || src.kind != yamlMap {
			line := 0
			if src != nil {
				line = src.line
			}
			return fmt.Errorf("line %d: merge key << expects mapping or sequence of mappings", line)
		}
		for _, mk := range src.keys {
			if _, exists := m.fields[mk]; !exists {
				m.keys = append(m.keys, mk)
				m.fields[mk] = cloneYAMLNode(src.fields[mk])
			}
		}
	}
	return nil
}

func parseYAMLMap(lines []yamlLine, pos, baseIndent int, anchors map[string]*yamlNode) (*yamlNode, int, error) {
	m := &yamlNode{
		kind:   yamlMap,
		line:   lines[pos].num,
		fields: make(map[string]*yamlNode),
	}
	var merges []*yamlNode
	for pos < len(lines) {
		ln := lines[pos]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, pos, fmt.Errorf("line %d: unexpected indentation %d (expected %d)", ln.num, ln.indent, baseIndent)
		}
		if isYAMLSeqItem(ln.text) {
			break
		}
		k, v, ok := splitYAMLKeyVal(ln.text)
		if !ok {
			return nil, pos, fmt.Errorf("line %d: expected key: value, got %q", ln.num, ln.text)
		}
		valNode, nextPos, err := parseYAMLMapValue(lines, pos, baseIndent, v, ln.num, anchors)
		if err != nil {
			return nil, nextPos, err
		}
		if k == "<<" {
			if valNode.kind == yamlSeq {
				merges = append(merges, valNode.items...)
			} else {
				merges = append(merges, valNode)
			}
		} else {
			if _, exists := m.fields[k]; !exists {
				m.keys = append(m.keys, k)
			}
			m.fields[k] = valNode
		}
		pos = nextPos
	}
	if len(merges) > 0 {
		if err := applyYAMLMerges(m, merges); err != nil {
			return nil, pos, err
		}
	}
	return m, pos, nil
}

func parseYAMLMapValue(lines []yamlLine, pos, keyIndent int, valText string, lineNum int, anchors map[string]*yamlNode) (*yamlNode, int, error) {
	anchor, rem := extractYAMLAnchor(valText)
	store := func(n *yamlNode) *yamlNode {
		if anchor != "" {
			anchors[anchor] = n
		}
		return n
	}

	if rem == "|" || rem == ">" || rem == "|-" || rem == ">-" || rem == "|+" || rem == ">+" {
		// Block scalar: consume lines indented strictly deeper than keyIndent.
		pos++
		var parts []string
		blockIndent := -1
		for pos < len(lines) && lines[pos].indent > keyIndent {
			if blockIndent < 0 {
				blockIndent = lines[pos].indent
			}
			pad := ""
			if lines[pos].indent > blockIndent {
				pad = strings.Repeat(" ", lines[pos].indent-blockIndent)
			}
			parts = append(parts, pad+lines[pos].text)
			pos++
		}
		sep := "\n"
		if strings.HasPrefix(rem, ">") {
			sep = " "
		}
		return store(&yamlNode{kind: yamlScalar, scalar: strings.Join(parts, sep), line: lineNum}), pos, nil
	}
	if rem != "" {
		if strings.HasPrefix(rem, "[") || strings.HasPrefix(rem, "{") {
			flowText, nextPos, err := collectYAMLFlow(lines, pos, rem)
			if err != nil {
				return nil, pos, err
			}
			node, err := parseYAMLValueToken(flowText, lineNum, anchors)
			if err != nil {
				return nil, pos, err
			}
			return store(node), nextPos, nil
		}
		node, err := parseYAMLValueToken(rem, lineNum, anchors)
		if err != nil {
			return nil, pos, err
		}
		return store(node), pos + 1, nil
	}
	pos++
	if pos >= len(lines) {
		return store(&yamlNode{kind: yamlScalar, line: lineNum}), pos, nil
	}
	next := lines[pos]
	if next.indent < keyIndent || (next.indent == keyIndent && !isYAMLSeqItem(next.text)) {
		return store(&yamlNode{kind: yamlScalar, line: lineNum}), pos, nil
	}
	node, nextPos, err := parseYAMLBlock(lines, pos, next.indent, anchors)
	if err != nil {
		return nil, nextPos, err
	}
	return store(node), nextPos, nil
}

func splitYAMLKeyVal(text string) (string, string, bool) {
	inSingle, inDouble, escaped := false, false, false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(text) && text[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ':':
			if i+1 == len(text) || text[i+1] == ' ' {
				rawKey := strings.TrimSpace(text[:i])
				key, _, err := parseYAMLScalar(rawKey)
				if err != nil || key == "" {
					return "", "", false
				}
				val := ""
				if i+1 < len(text) {
					val = strings.TrimSpace(text[i+1:])
				}
				return key, val, true
			}
		}
	}
	return "", "", false
}

func parseYAMLValueToken(text string, lineNum int, anchors map[string]*yamlNode) (*yamlNode, error) {
	anchor, t := extractYAMLAnchor(text)
	wrap := func(n *yamlNode) *yamlNode {
		if anchor != "" && anchors != nil {
			anchors[anchor] = n
		}
		return n
	}
	if name, isAlias := isYAMLAliasToken(t); isAlias {
		target, ok := anchors[name]
		if !ok {
			return nil, fmt.Errorf("line %d: undefined YAML alias *%s", lineNum, name)
		}
		return wrap(cloneYAMLNode(target)), nil
	}
	if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
		n, err := parseYAMLFlowSeq(t[1:len(t)-1], lineNum, anchors)
		if err != nil {
			return nil, err
		}
		return wrap(n), nil
	}
	if strings.HasPrefix(t, "{") && strings.HasSuffix(t, "}") {
		n, err := parseYAMLFlowMap(t[1:len(t)-1], lineNum, anchors)
		if err != nil {
			return nil, err
		}
		return wrap(n), nil
	}
	s, quoted, err := parseYAMLScalar(t)
	if err != nil {
		return nil, fmt.Errorf("line %d: %w", lineNum, err)
	}
	if !quoted && (s == "~" || s == "null") {
		s = ""
	}
	return wrap(&yamlNode{kind: yamlScalar, scalar: s, quoted: quoted, line: lineNum}), nil
}

func parseYAMLFlowSeq(inner string, lineNum int, anchors map[string]*yamlNode) (*yamlNode, error) {
	seq := &yamlNode{kind: yamlSeq, line: lineNum}
	parts := splitFlowCSV(inner)
	for _, p := range parts {
		if p == "" {
			continue
		}
		n, err := parseYAMLValueToken(p, lineNum, anchors)
		if err != nil {
			return nil, err
		}
		seq.items = append(seq.items, n)
	}
	return seq, nil
}

func parseYAMLFlowMap(inner string, lineNum int, anchors map[string]*yamlNode) (*yamlNode, error) {
	m := &yamlNode{kind: yamlMap, line: lineNum, fields: make(map[string]*yamlNode)}
	parts := splitFlowCSV(inner)
	for _, p := range parts {
		if p == "" {
			continue
		}
		k, v, ok := splitYAMLKeyVal(p)
		if !ok {
			return nil, fmt.Errorf("line %d: invalid flow map entry %q", lineNum, p)
		}
		val, err := parseYAMLValueToken(v, lineNum, anchors)
		if err != nil {
			return nil, err
		}
		if _, exists := m.fields[k]; !exists {
			m.keys = append(m.keys, k)
		}
		m.fields[k] = val
	}
	return m, nil
}

func splitFlowCSV(s string) []string {
	var out []string
	var cur strings.Builder
	inSingle, inDouble, escaped := false, false, false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if inDouble {
			cur.WriteByte(c)
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					cur.WriteByte(s[i+1])
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
			cur.WriteByte(c)
		case '\'':
			inSingle = true
			cur.WriteByte(c)
		case '[', '{':
			depth++
			cur.WriteByte(c)
		case ']', '}':
			if depth > 0 {
				depth--
			}
			cur.WriteByte(c)
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(cur.String()))
				cur.Reset()
				continue
			}
			cur.WriteByte(c)
		default:
			cur.WriteByte(c)
		}
	}
	if tail := strings.TrimSpace(cur.String()); tail != "" {
		out = append(out, tail)
	}
	return out
}

func parseYAMLScalar(s string) (string, bool, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		u, err := strconv.Unquote(s)
		if err != nil {
			return "", true, fmt.Errorf("invalid double-quoted string %s: %w", s, err)
		}
		return u, true, nil
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, "''", "'")
		return inner, true, nil
	}
	return s, false, nil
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
