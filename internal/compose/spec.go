// Package compose implements Kavach's black-box Docker Compose fault-exploration
// runner, deterministic schedule grammar/shrinker, HTTP/TCP fault proxy with
// optional .kavach v0.2 capsule capture, and standalone repro.sh exporter.
package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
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

// FindComposeFile finds a compose file inside dir or returns "".
func FindComposeFile(dir string) string {
	if dir == "" {
		dir = "."
	}
	for _, name := range composeCandidateFiles {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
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
	root, err := kconfig.ParseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("compose: parse compose YAML: %w", err)
	}
	if root.Kind != kconfig.YAMLMap {
		return nil, errors.New("compose: top-level YAML must be a mapping")
	}

	spec := &ComposeSpec{
		Version:  root.Field("version").StringValue(),
		Name:     root.Field("name").StringValue(),
		Services: make(map[string]*ComposeService),
	}
	if vols := root.Field("volumes"); vols != nil && vols.Kind == kconfig.YAMLMap {
		spec.Volumes = append(spec.Volumes, vols.Keys...)
	}
	if nets := root.Field("networks"); nets != nil && nets.Kind == kconfig.YAMLMap {
		spec.Networks = append(spec.Networks, nets.Keys...)
	}

	svcsNode := root.Field("services")
	if svcsNode == nil {
		return nil, errors.New("compose: missing top-level \"services\" mapping")
	}
	if svcsNode.Kind != kconfig.YAMLMap {
		return nil, errors.New("compose: \"services\" must be a mapping")
	}

	for _, name := range svcsNode.Keys {
		svc, err := parseComposeService(name, svcsNode.Fields[name])
		if err != nil {
			return nil, fmt.Errorf("compose: service %q: %w", name, err)
		}
		spec.Services[name] = svc
		spec.ServiceOrder = append(spec.ServiceOrder, name)
	}
	return spec, nil
}

func parseComposeService(name string, node *kconfig.YAMLNode) (*ComposeService, error) {
	if node == nil || node.Kind != kconfig.YAMLMap {
		return nil, errors.New("service definition must be a mapping")
	}
	svc := &ComposeService{
		Name:          name,
		Image:         node.Field("image").StringValue(),
		ContainerName: node.Field("container_name").StringValue(),
		Environment:   make(map[string]string),
	}

	if b := node.Field("build"); b != nil {
		switch b.Kind {
		case kconfig.YAMLScalar:
			svc.Build = b.StringValue()
		case kconfig.YAMLMap:
			svc.Build = b.Field("context").StringValue()
		}
	}
	if cmd := node.Field("command"); cmd != nil {
		switch cmd.Kind {
		case kconfig.YAMLScalar:
			if s := cmd.StringValue(); s != "" {
				svc.Command = strings.Fields(s)
			}
		case kconfig.YAMLSeq:
			for _, it := range cmd.Items {
				svc.Command = append(svc.Command, it.StringValue())
			}
		}
	}
	if ports := node.Field("ports"); ports != nil && ports.Kind == kconfig.YAMLSeq {
		for _, p := range ports.Items {
			pm, err := parsePortMapping(p)
			if err != nil {
				return nil, err
			}
			svc.Ports = append(svc.Ports, pm)
		}
	}
	if deps := node.Field("depends_on"); deps != nil {
		switch deps.Kind {
		case kconfig.YAMLSeq:
			for _, it := range deps.Items {
				if s := it.StringValue(); s != "" {
					svc.DependsOn = append(svc.DependsOn, DependsOnEntry{Service: s})
				}
			}
		case kconfig.YAMLMap:
			for _, depName := range deps.Keys {
				entry := DependsOnEntry{Service: depName}
				if depBody := deps.Fields[depName]; depBody != nil && depBody.Kind == kconfig.YAMLMap {
					entry.Condition = depBody.Field("condition").StringValue()
				}
				svc.DependsOn = append(svc.DependsOn, entry)
			}
		}
	}
	if vols := node.Field("volumes"); vols != nil && vols.Kind == kconfig.YAMLSeq {
		for _, v := range vols.Items {
			svc.Volumes = append(svc.Volumes, parseVolumeMount(v))
		}
	}
	if env := node.Field("environment"); env != nil {
		switch env.Kind {
		case kconfig.YAMLMap:
			for _, k := range env.Keys {
				svc.Environment[k] = env.Fields[k].StringValue()
				svc.EnvOrder = append(svc.EnvOrder, k)
			}
		case kconfig.YAMLSeq:
			for _, it := range env.Items {
				k, v, _ := strings.Cut(it.StringValue(), "=")
				svc.Environment[k] = v
				svc.EnvOrder = append(svc.EnvOrder, k)
			}
		}
	}
	if nets := node.Field("networks"); nets != nil {
		switch nets.Kind {
		case kconfig.YAMLSeq:
			svc.Networks = readStringSeq(nets)
		case kconfig.YAMLMap:
			svc.Networks = append(svc.Networks, nets.Keys...)
		}
	}
	return svc, nil
}

func parsePortMapping(node *kconfig.YAMLNode) (PortMapping, error) {
	if node.Kind == kconfig.YAMLMap {
		pm := PortMapping{Protocol: "tcp"}
		if t := node.Field("target").StringValue(); t != "" {
			pm.Target, _ = strconv.Atoi(expandComposeVar(t))
		}
		if p := node.Field("published").StringValue(); p != "" {
			pm.Published, _ = strconv.Atoi(expandComposeVar(p))
		}
		if h := node.Field("host_ip").StringValue(); h != "" {
			pm.HostIP = expandComposeVar(h)
		}
		if proto := node.Field("protocol").StringValue(); proto != "" {
			pm.Protocol = expandComposeVar(proto)
		}
		pm.Raw = fmt.Sprintf("%d:%d/%s", pm.Published, pm.Target, pm.Protocol)
		return pm, nil
	}

	raw := expandComposeVar(strings.TrimSpace(node.StringValue()))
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
	case 2, 3:
		pubIdx := 0
		if len(parts) == 3 {
			pm.HostIP = parts[0]
			pubIdx = 1
		}
		pub, err1 := parseComposePortInt(parts[pubIdx])
		tgt, err2 := parseComposePortInt(parts[pubIdx+1])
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
			if endRel := strings.IndexByte(s[i+2:], '}'); endRel >= 0 {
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

func parseVolumeMount(node *kconfig.YAMLNode) VolumeMount {
	if node.Kind == kconfig.YAMLMap {
		vm := VolumeMount{
			Type:   "volume",
			Source: node.Field("source").StringValue(),
			Target: node.Field("target").StringValue(),
		}
		if t := node.Field("type").StringValue(); t != "" {
			vm.Type = t
		}
		if ro := node.Field("read_only").StringValue(); ro == "true" || ro == "1" {
			vm.ReadOnly = true
		}
		vm.Raw = vm.Source + ":" + vm.Target
		return vm
	}
	raw := strings.TrimSpace(node.StringValue())
	vm := VolumeMount{Raw: raw}
	parts := strings.Split(raw, ":")
	if len(parts) == 1 {
		vm.Type = "volume"
		vm.Target = parts[0]
		return vm
	}
	vm.Source = parts[0]
	vm.Target = parts[1]
	vm.Type = inferVolumeType(vm.Source)
	if len(parts) >= 3 {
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
