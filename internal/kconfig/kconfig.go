// Package kconfig parses, validates, and writes Kavach git-native YAML
// configuration files (.kavach/config.yaml and .kavach/invariants.yaml)
// with zero external dependencies.
package kconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Default git-native .kavach/ paths.
const (
	DefaultDir               = ".kavach"
	DefaultConfigFile        = ".kavach/config.yaml"
	DefaultInvariantsFile    = ".kavach/invariants.yaml"
	DefaultKnownFindingsFile = ".kavach/known-findings.yaml"
	DefaultCapsulesDir       = ".kavach/capsules"
	DefaultMapJSONFile       = ".kavach/map.json"
	DefaultMapHTMLFile       = ".kavach/map.html"
)

// Supported declarative invariant kinds in .kavach/invariants.yaml.
const (
	KindAtMostOnceEmit             = "at_most_once_emit"
	KindAtLeastOnceEmit            = "at_least_once_emit"
	KindAntiLobotomy               = "anti_lobotomy"
	KindNonNegative                = "non_negative"
	KindConservation               = "conservation"
	KindSometimes                  = "sometimes"
	KindEventually                 = "eventually"
	KindValueKeep                  = "value_keep"
	KindCausalOrder                = "causal_order"
	KindOffsetSafety               = "offset_safety"
	KindBatchFramingEquivalence    = "batch_framing_equivalence"
	KindFaultAbsorptionEquivalence = "fault_absorption_equivalence"
)

// IsMetamorphicKind reports whether kind is a multi-run metamorphic oracle
// evaluated by comparing a transformed replay against baseline sink effects.
func IsMetamorphicKind(kind string) bool {
	return kind == KindBatchFramingEquivalence || kind == KindFaultAbsorptionEquivalence
}

// KafkaTopicFromSource extracts the topic name from a "kafka:<topic>" or
// "kafka-batch:<topic>" source string (excluding "kafka:control").
func KafkaTopicFromSource(source string) (string, bool) {
	s := strings.TrimSpace(source)
	if s == "" || s == "kafka:control" {
		return "", false
	}
	for _, prefix := range []string{"kafka-batch:", "kafka:"} {
		if topic, ok := strings.CutPrefix(s, prefix); ok {
			topic = strings.TrimSpace(topic)
			return topic, topic != ""
		}
	}
	return "", false
}

// Supported sink delivery semantics in .kavach/invariants.yaml (sinks:).
const (
	DeliveryAtLeastOnce = "at_least_once"
	DeliveryAtMostOnce  = "at_most_once"
	DeliveryExactlyOnce = "exactly_once"
)

// Supported scopes for causal_order invariants.
const (
	ScopeStep  = "step"
	ScopeTrace = "trace"
)

// Supported retry_scope values for at_most_once_emit invariants.
const (
	RetryScopeInProcess = "in_process"
	RetryScopeRebalance = "rebalance"
	RetryScopeAll       = "all"
)

// Supported retry_containment values and defaults for offset_safety invariants.
const (
	RetryContainmentRewind        = "rewind"
	RetryContainmentPause         = "pause"
	RetryContainmentRewindOrPause = "rewind_or_pause"

	DefaultSeekSink = "kafka:seek"
)

// Supported modes and PII scrubbing levels in .kavach/config.yaml.
const (
	ModeDriver = "driver"
	ModeScoped = "scoped"
	ModeRecord = "record"
	ModeReplay = "replay"
	ModeOff    = "off"

	PIIScrubOff      = "off"
	PIIScrubStandard = "standard"
	PIIScrubStrict   = "strict"
)

// Config represents .kavach/config.yaml.
type Config struct {
	Service   string   `yaml:"service" json:"service"`
	Mode      string   `yaml:"mode,omitempty" json:"mode,omitempty"`
	PII       string   `yaml:"pii,omitempty" json:"pii,omitempty"`
	RingPath  string   `yaml:"ring_path,omitempty" json:"ring_path,omitempty"`
	VaultPath string   `yaml:"vault_path,omitempty" json:"vault_path,omitempty"`
	Variants  int      `yaml:"variants,omitempty" json:"variants,omitempty"`
	Drivers   []string `yaml:"drivers,omitempty" json:"drivers,omitempty"`
}

// SinkSpec describes the delivery and idempotency guarantees of a downstream
// sink in .kavach/invariants.yaml.
type SinkSpec struct {
	Delivery   string `yaml:"delivery" json:"delivery"` // "at_least_once" | "at_most_once" | "exactly_once"
	Idempotent bool   `yaml:"idempotent,omitempty" json:"idempotent,omitempty"`
	DedupKey   string `yaml:"dedup_key,omitempty" json:"dedup_key,omitempty"`
	Downstream string `yaml:"downstream,omitempty" json:"downstream,omitempty"`
}

// InvariantsFile represents .kavach/invariants.yaml.
type InvariantsFile struct {
	Service    string              `yaml:"service" json:"service"`
	Sinks      map[string]SinkSpec `yaml:"sinks,omitempty" json:"sinks,omitempty"`
	Invariants []InvariantRule     `yaml:"invariants" json:"invariants"`
}

// InvariantRule declares one declarative invariant checked during replay and
// fix verification.
type InvariantRule struct {
	Name               string   `yaml:"name" json:"name"`
	Kind               string   `yaml:"kind" json:"kind"`
	Sink               string   `yaml:"sink,omitempty" json:"sink,omitempty"`
	Sinks              []string `yaml:"sinks,omitempty" json:"sinks,omitempty"`
	Key                string   `yaml:"key,omitempty" json:"key,omitempty"`
	Field              string   `yaml:"field,omitempty" json:"field,omitempty"`
	OnErrorEmitCount   *int     `yaml:"on_error_emit_count,omitempty" json:"on_error_emit_count,omitempty"`
	MinRatioVsBaseline float64  `yaml:"min_ratio_vs_baseline,omitempty" json:"min_ratio_vs_baseline,omitempty"`
	Expr               string   `yaml:"expr,omitempty" json:"expr,omitempty"`
	Anchor             string   `yaml:"anchor,omitempty" json:"anchor,omitempty"`
	Target             string   `yaml:"target,omitempty" json:"target,omitempty"`
	WithinSteps        int      `yaml:"within_steps,omitempty" json:"within_steps,omitempty"`
	WithinMS           int64    `yaml:"within_ms,omitempty" json:"within_ms,omitempty"`
	Match              string   `yaml:"match,omitempty" json:"match,omitempty"`
	OnceSet            bool     `yaml:"once_set,omitempty" json:"once_set,omitempty"`
	Value              string   `yaml:"value,omitempty" json:"value,omitempty"`

	// causal_order fields.
	Before               string   `yaml:"before,omitempty" json:"before,omitempty"`
	After                []string `yaml:"after,omitempty" json:"after,omitempty"`
	Scope                string   `yaml:"scope,omitempty" json:"scope,omitempty"` // "step" (default) | "trace"
	RequireBeforePresent *bool    `yaml:"require_before_present,omitempty" json:"require_before_present,omitempty"`

	// offset_safety fields.
	Source                 string `yaml:"source,omitempty" json:"source,omitempty"`
	CommitSink             string `yaml:"commit_sink,omitempty" json:"commit_sink,omitempty"`
	SeekSink               string `yaml:"seek_sink,omitempty" json:"seek_sink,omitempty"`
	DLQSink                string `yaml:"dlq_sink,omitempty" json:"dlq_sink,omitempty"`
	ForbidCommitPastFailed *bool  `yaml:"forbid_commit_past_failed,omitempty" json:"forbid_commit_past_failed,omitempty"`
	RetryContainment       string `yaml:"retry_containment,omitempty" json:"retry_containment,omitempty"` // "rewind" | "pause" | "rewind_or_pause"

	// at_most_once_emit retry domain scope.
	RetryScope string `yaml:"retry_scope,omitempty" json:"retry_scope,omitempty"` // "in_process" | "rebalance" | "all"

	// at_least_once_emit and metamorphic fields.
	ConsistentPayloadOnRetry bool     `yaml:"consistent_payload_on_retry,omitempty" json:"consistent_payload_on_retry,omitempty"`
	IgnoreFields             []string `yaml:"ignore_fields,omitempty" json:"ignore_fields,omitempty"`

	// fault_absorption_equivalence fields.
	Gateways []string `yaml:"gateways,omitempty" json:"gateways,omitempty"`
}

// KnownFinding records a suppressed or acknowledged finding in
// .kavach/known-findings.yaml.
type KnownFinding struct {
	Signature string `yaml:"signature" json:"signature"`
	Reason    string `yaml:"reason,omitempty" json:"reason,omitempty"`
	AddedAt   string `yaml:"added_at,omitempty" json:"added_at,omitempty"`
	Fixture   string `yaml:"fixture,omitempty" json:"fixture,omitempty"`
}

// KnownFindingsFile represents .kavach/known-findings.yaml.
type KnownFindingsFile struct {
	Service  string         `yaml:"service,omitempty" json:"service,omitempty"`
	Findings []KnownFinding `yaml:"findings" json:"findings"`
}

// IntPtr returns a pointer to v (useful for setting InvariantRule.OnErrorEmitCount).
func IntPtr(v int) *int { return &v }

// BoolPtr returns a pointer to v (useful for setting InvariantRule.RequireBeforePresent
// and InvariantRule.ForbidCommitPastFailed).
func BoolPtr(v bool) *bool { return &v }

// DefaultConfig returns a sensible default Config for service.
func DefaultConfig(service string) *Config {
	return &Config{
		Service:   service,
		Mode:      ModeDriver,
		PII:       PIIScrubStandard,
		VaultPath: DefaultCapsulesDir,
		Variants:  25,
	}
}

func findConfigFile(dir, rel string) string {
	if dir == "" {
		dir = "."
	}
	p := filepath.Join(dir, rel)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

func writeYAMLFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func parseRootMap(data []byte, fileLabel string) (*YAMLNode, error) {
	root, err := ParseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("kconfig: parse %s: %w", fileLabel, err)
	}
	if root.Kind != YAMLMap {
		return nil, fmt.Errorf("kconfig: parse %s: root must be a YAML mapping", fileLabel)
	}
	return root, nil
}

func requireMapping(n *YAMLNode, what string) error {
	if n != nil && n.Kind == YAMLMap {
		return nil
	}
	line := 0
	if n != nil {
		line = n.Line
	}
	return fmt.Errorf("line %d: expected %s mapping", line, what)
}

// FindInvariantsFile returns filepath.Join(dir, DefaultInvariantsFile) if that
// file exists and is not a directory, or "" otherwise.
func FindInvariantsFile(dir string) string {
	return findConfigFile(dir, DefaultInvariantsFile)
}

// Validate checks Config fields for validity.
func (c *Config) Validate() error {
	if c == nil {
		return errors.New("kconfig: nil config")
	}
	switch c.Mode {
	case "", ModeDriver, ModeScoped, ModeRecord, ModeReplay, ModeOff:
	default:
		return fmt.Errorf("kconfig: unsupported mode %q", c.Mode)
	}
	switch c.PII {
	case "", PIIScrubOff, PIIScrubStandard, PIIScrubStrict:
	default:
		return fmt.Errorf("kconfig: unsupported pii mode %q", c.PII)
	}
	if c.Variants < 0 {
		return fmt.Errorf("kconfig: variants must not be negative (%d)", c.Variants)
	}
	return nil
}

// ParseConfig parses YAML bytes into a validated Config.
func ParseConfig(data []byte) (*Config, error) {
	root, err := parseRootMap(data, "config.yaml")
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	for _, k := range root.Keys {
		v := root.Fields[k]
		switch k {
		case "service":
			cfg.Service, err = v.AsString()
		case "mode":
			cfg.Mode, err = v.AsString()
		case "pii":
			cfg.PII, err = v.AsString()
		case "ring_path":
			cfg.RingPath, err = v.AsString()
		case "vault_path":
			cfg.VaultPath, err = v.AsString()
		case "variants":
			cfg.Variants, err = v.AsInt()
		case "drivers":
			cfg.Drivers, err = v.AsStringSlice()
		default:
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("kconfig: %s: %w", k, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadConfig reads and parses a .kavach/config.yaml file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// MarshalConfig renders cfg as clean, deterministic YAML.
func MarshalConfig(cfg *Config) ([]byte, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	var w YAMLWriter
	w.KV(0, "service", cfg.Service)
	w.KV(0, "mode", cfg.Mode)
	w.KV(0, "pii", cfg.PII)
	w.KV(0, "ring_path", cfg.RingPath)
	w.KV(0, "vault_path", cfg.VaultPath)
	w.Int(0, "variants", cfg.Variants)
	w.List(0, "drivers", cfg.Drivers)
	return w.Bytes(), nil
}

// WriteConfig writes cfg as YAML to path, creating parent directories as needed.
func WriteConfig(path string, cfg *Config) error {
	b, err := MarshalConfig(cfg)
	if err != nil {
		return err
	}
	return writeYAMLFile(path, b)
}

// Validate checks a single SinkSpec for validity.
func (s SinkSpec) Validate() error {
	switch s.Delivery {
	case DeliveryAtLeastOnce, DeliveryAtMostOnce, DeliveryExactlyOnce:
		return nil
	case "":
		return errors.New("sink is missing delivery")
	default:
		return fmt.Errorf("sink has unsupported delivery %q (want at_least_once, at_most_once, or exactly_once)", s.Delivery)
	}
}

// Validate checks InvariantsFile, declared sinks, and all contained rules for validity.
func (f *InvariantsFile) Validate() error {
	if f == nil {
		return errors.New("kconfig: nil invariants file")
	}
	if len(f.Sinks) > 0 {
		names := sortedKeys(f.Sinks)
		for _, name := range names {
			if strings.TrimSpace(name) == "" {
				return errors.New("kconfig: sink name must not be empty")
			}
			if err := f.Sinks[name].Validate(); err != nil {
				return fmt.Errorf("kconfig: sink %q: %w", name, err)
			}
		}
	}
	seen := make(map[string]bool, len(f.Invariants))
	for i, r := range f.Invariants {
		if err := r.Validate(); err != nil {
			return fmt.Errorf("kconfig: invariant[%d]: %w", i, err)
		}
		if seen[r.Name] {
			return fmt.Errorf("kconfig: duplicate invariant name %q", r.Name)
		}
		seen[r.Name] = true
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// SinkSpecFor looks up sink metadata in f.Sinks.
func (f *InvariantsFile) SinkSpecFor(sink string) (SinkSpec, bool) {
	if f == nil || len(f.Sinks) == 0 {
		return SinkSpec{}, false
	}
	s, ok := f.Sinks[sink]
	return s, ok
}

// IsIdempotentSink reports whether sink is declared in f.Sinks with Idempotent == true.
func (f *InvariantsFile) IsIdempotentSink(sink string) bool {
	s, ok := f.SinkSpecFor(sink)
	return ok && s.Idempotent
}

// Validate checks a single InvariantRule for validity.
func (r InvariantRule) Validate() error {
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("invariant is missing name")
	}
	switch r.Kind {
	case KindAtMostOnceEmit:
		if r.OnErrorEmitCount != nil && *r.OnErrorEmitCount < 0 {
			return fmt.Errorf("invariant %q: on_error_emit_count must not be negative (%d)", r.Name, *r.OnErrorEmitCount)
		}
		switch r.RetryScope {
		case "", RetryScopeInProcess, RetryScopeRebalance, RetryScopeAll:
		default:
			return fmt.Errorf("invariant %q: at_most_once_emit unsupported retry_scope %q (want in_process, rebalance, or all)", r.Name, r.RetryScope)
		}
	case KindAtLeastOnceEmit:
		hasSink := false
		for _, s := range r.TargetSinks() {
			if strings.TrimSpace(s) != "" {
				hasSink = true
				break
			}
		}
		if !hasSink {
			return fmt.Errorf("invariant %q: at_least_once_emit requires sink", r.Name)
		}
		return validateNonEmptyEntries(r, "ignore_fields", r.IgnoreFields)
	case KindAntiLobotomy:
		if r.MinRatioVsBaseline < 0 {
			return fmt.Errorf("invariant %q: min_ratio_vs_baseline must not be negative (%g)", r.Name, r.MinRatioVsBaseline)
		}
	case KindNonNegative, KindConservation, KindValueKeep:
		if strings.TrimSpace(r.Field) == "" && strings.TrimSpace(r.Expr) == "" {
			return fmt.Errorf("invariant %q: %s requires field", r.Name, r.Kind)
		}
	case KindSometimes:
		if strings.TrimSpace(r.Match) == "" && strings.TrimSpace(r.Field) == "" &&
			strings.TrimSpace(r.Target) == "" && strings.TrimSpace(r.Expr) == "" &&
			len(r.TargetSinks()) == 0 {
			return fmt.Errorf("invariant %q: sometimes requires match, field, target, expr, or sink", r.Name)
		}
		return validateWithinBounds(r)
	case KindEventually:
		if strings.TrimSpace(r.Anchor) == "" {
			return fmt.Errorf("invariant %q: eventually requires anchor", r.Name)
		}
		if strings.TrimSpace(r.Target) == "" {
			return fmt.Errorf("invariant %q: eventually requires target", r.Name)
		}
		return validateWithinBounds(r)
	case KindCausalOrder:
		if strings.TrimSpace(r.Before) == "" {
			return fmt.Errorf("invariant %q: causal_order requires before", r.Name)
		}
		if len(r.After) == 0 {
			return fmt.Errorf("invariant %q: causal_order requires after", r.Name)
		}
		for _, a := range r.After {
			if strings.TrimSpace(a) == "" {
				return fmt.Errorf("invariant %q: causal_order after target must not be empty", r.Name)
			}
		}
		switch r.Scope {
		case "", ScopeStep, ScopeTrace:
		default:
			return fmt.Errorf("invariant %q: causal_order unsupported scope %q (want step or trace)", r.Name, r.Scope)
		}
	case KindOffsetSafety:
		if strings.TrimSpace(r.Source) == "" {
			return fmt.Errorf("invariant %q: offset_safety requires source", r.Name)
		}
		if strings.TrimSpace(r.CommitSink) == "" {
			return fmt.Errorf("invariant %q: offset_safety requires commit_sink", r.Name)
		}
		switch r.RetryContainment {
		case "", RetryContainmentRewind, RetryContainmentPause, RetryContainmentRewindOrPause:
		default:
			return fmt.Errorf("invariant %q: offset_safety unsupported retry_containment %q (want rewind, pause, or rewind_or_pause)", r.Name, r.RetryContainment)
		}
	case KindBatchFramingEquivalence:
		src := strings.TrimSpace(r.Source)
		if src == "" {
			return fmt.Errorf("invariant %q: batch_framing_equivalence requires source (e.g. kafka:events)", r.Name)
		}
		if _, ok := KafkaTopicFromSource(src); !ok {
			return fmt.Errorf("invariant %q: batch_framing_equivalence source %q must be kafka:<topic> or kafka-batch:<topic>", r.Name, r.Source)
		}
		return validateOptionalMetamorphicFields(r)
	case KindFaultAbsorptionEquivalence:
		if err := validateOptionalMetamorphicFields(r); err != nil {
			return err
		}
		return validateNonEmptyEntries(r, "gateways", r.Gateways)
	case "":
		return fmt.Errorf("invariant %q is missing kind", r.Name)
	default:
		return fmt.Errorf("invariant %q has unsupported kind %q", r.Name, r.Kind)
	}
	return nil
}

func validateWithinBounds(r InvariantRule) error {
	if r.WithinSteps < 0 {
		return fmt.Errorf("invariant %q: within_steps must not be negative (%d)", r.Name, r.WithinSteps)
	}
	if r.WithinMS < 0 {
		return fmt.Errorf("invariant %q: within_ms must not be negative (%d)", r.Name, r.WithinMS)
	}
	return nil
}

func validateNonEmptyEntries(r InvariantRule, field string, items []string) error {
	for _, it := range items {
		if strings.TrimSpace(it) == "" {
			return fmt.Errorf("invariant %q: %s %s entry must not be empty", r.Name, r.Kind, field)
		}
	}
	return nil
}

func validateOptionalMetamorphicFields(r InvariantRule) error {
	if r.Sink != "" && strings.TrimSpace(r.Sink) == "" {
		return fmt.Errorf("invariant %q: %s sink must not be empty", r.Name, r.Kind)
	}
	if err := validateNonEmptyEntries(r, "sinks", r.Sinks); err != nil {
		return err
	}
	if err := validateNonEmptyEntries(r, "ignore_fields", r.IgnoreFields); err != nil {
		return err
	}
	if r.CommitSink != "" && strings.TrimSpace(r.CommitSink) == "" {
		return fmt.Errorf("invariant %q: %s commit_sink must not be empty", r.Name, r.Kind)
	}
	return nil
}

// TargetSinks returns the deduplicated list of sinks referenced by Sink and Sinks.
func (r InvariantRule) TargetSinks() []string {
	if r.Sink == "" && len(r.Sinks) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	if r.Sink != "" {
		seen[r.Sink] = true
		out = append(out, r.Sink)
	}
	for _, s := range r.Sinks {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// EffectiveScope returns r.Scope for causal_order rules, defaulting to ScopeStep ("step").
func (r InvariantRule) EffectiveScope() string {
	if r.Scope == "" {
		return ScopeStep
	}
	return r.Scope
}

// EffectiveRequireBeforePresent returns the effective require_before_present
// setting for causal_order rules, defaulting to true when omitted (nil).
func (r InvariantRule) EffectiveRequireBeforePresent() bool {
	if r.RequireBeforePresent == nil {
		return true
	}
	return *r.RequireBeforePresent
}

// EffectiveSeekSink returns r.SeekSink for offset_safety rules, defaulting to
// DefaultSeekSink ("kafka:seek").
func (r InvariantRule) EffectiveSeekSink() string {
	if r.SeekSink == "" {
		return DefaultSeekSink
	}
	return r.SeekSink
}

// EffectiveForbidCommitPastFailed returns the effective forbid_commit_past_failed
// setting for offset_safety rules, defaulting to true when omitted (nil).
func (r InvariantRule) EffectiveForbidCommitPastFailed() bool {
	if r.ForbidCommitPastFailed == nil {
		return true
	}
	return *r.ForbidCommitPastFailed
}

// EffectiveRetryContainment returns r.RetryContainment for offset_safety rules,
// defaulting to RetryContainmentRewindOrPause ("rewind_or_pause").
func (r InvariantRule) EffectiveRetryContainment() string {
	if r.RetryContainment == "" {
		return RetryContainmentRewindOrPause
	}
	return r.RetryContainment
}

// EffectiveRetryScope returns r.RetryScope for at_most_once_emit rules,
// defaulting to RetryScopeAll ("all").
func (r InvariantRule) EffectiveRetryScope() string {
	if r.RetryScope == "" {
		return RetryScopeAll
	}
	return r.RetryScope
}

// MatchesOffsetSource reports whether inputSource matches an offset_safety
// rule's Source. A "kafka:<topic>" source matches both "kafka:<topic>" and
// "kafka-batch:<topic>" (and vice versa).
func (r InvariantRule) MatchesOffsetSource(inputSource string) bool {
	if inputSource == "" {
		return false
	}
	if r.Source == "" {
		return strings.HasPrefix(inputSource, "kafka:") || strings.HasPrefix(inputSource, "kafka-batch:")
	}
	if inputSource == r.Source {
		return true
	}
	if topic, ok := strings.CutPrefix(r.Source, "kafka:"); ok {
		return topic != "" && inputSource == "kafka-batch:"+topic
	}
	if topic, ok := strings.CutPrefix(r.Source, "kafka-batch:"); ok {
		return topic != "" && inputSource == "kafka:"+topic
	}
	return false
}

// ParseInvariants parses YAML bytes into a validated InvariantsFile.
func ParseInvariants(data []byte) (*InvariantsFile, error) {
	root, err := parseRootMap(data, "invariants.yaml")
	if err != nil {
		return nil, err
	}
	out := &InvariantsFile{}
	for _, k := range root.Keys {
		v := root.Fields[k]
		switch k {
		case "service":
			if out.Service, err = v.AsString(); err != nil {
				return nil, fmt.Errorf("kconfig: service: %w", err)
			}
		case "sinks":
			if v.IsNull() {
				continue
			}
			if v.Kind != YAMLMap {
				return nil, fmt.Errorf("kconfig: sinks: line %d: expected mapping", v.Line)
			}
			if len(v.Keys) > 0 {
				out.Sinks = make(map[string]SinkSpec, len(v.Keys))
				for _, sinkName := range v.Keys {
					spec, err := decodeSinkSpec(v.Fields[sinkName])
					if err != nil {
						return nil, fmt.Errorf("kconfig: sinks[%q]: %w", sinkName, err)
					}
					out.Sinks[sinkName] = spec
				}
			}
		case "invariants":
			if v.IsNull() {
				continue
			}
			if v.Kind != YAMLSeq {
				return nil, fmt.Errorf("kconfig: invariants: line %d: expected list", v.Line)
			}
			for idx, item := range v.Items {
				rule, err := decodeInvariantRule(item)
				if err != nil {
					return nil, fmt.Errorf("kconfig: invariants[%d]: %w", idx, err)
				}
				out.Invariants = append(out.Invariants, rule)
			}
		}
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeSinkSpec(n *YAMLNode) (SinkSpec, error) {
	if err := requireMapping(n, "sink"); err != nil {
		return SinkSpec{}, err
	}
	var s SinkSpec
	var err error
	for _, k := range n.Keys {
		v := n.Fields[k]
		switch k {
		case "delivery":
			s.Delivery, err = v.AsString()
		case "idempotent":
			s.Idempotent, err = v.AsBool()
		case "dedup_key":
			s.DedupKey, err = v.AsString()
		case "downstream":
			s.Downstream, err = v.AsString()
		default:
			continue
		}
		if err != nil {
			return s, fmt.Errorf("%s: %w", k, err)
		}
	}
	return s, nil
}

func decodeInvariantRule(n *YAMLNode) (InvariantRule, error) {
	if err := requireMapping(n, "invariant"); err != nil {
		return InvariantRule{}, err
	}
	var r InvariantRule
	var err error
	for _, k := range n.Keys {
		v := n.Fields[k]
		switch k {
		case "name":
			r.Name, err = v.AsString()
		case "kind":
			r.Kind, err = v.AsString()
		case "sink":
			r.Sink, err = v.AsString()
		case "sinks":
			r.Sinks, err = v.AsStringSlice()
		case "key":
			r.Key, err = v.AsString()
		case "field":
			r.Field, err = v.AsString()
		case "on_error_emit_count":
			if !v.IsNull() {
				var val int
				if val, err = v.AsInt(); err == nil {
					r.OnErrorEmitCount = IntPtr(val)
				}
			}
		case "min_ratio_vs_baseline":
			r.MinRatioVsBaseline, err = v.AsFloat64()
		case "expr":
			r.Expr, err = v.AsString()
		case "anchor":
			r.Anchor, err = v.AsString()
		case "target":
			r.Target, err = v.AsString()
		case "within_steps":
			r.WithinSteps, err = v.AsInt()
		case "within_ms":
			r.WithinMS, err = v.AsInt64()
		case "match":
			r.Match, err = v.AsString()
		case "once_set":
			r.OnceSet, err = v.AsBool()
		case "value":
			r.Value, err = v.AsString()
		case "before":
			r.Before, err = v.AsString()
		case "after":
			r.After, err = v.AsStringSlice()
		case "scope":
			r.Scope, err = v.AsString()
		case "require_before_present":
			r.RequireBeforePresent, err = v.AsBoolPtr()
		case "source":
			r.Source, err = v.AsString()
		case "commit_sink":
			r.CommitSink, err = v.AsString()
		case "seek_sink":
			r.SeekSink, err = v.AsString()
		case "dlq_sink":
			r.DLQSink, err = v.AsString()
		case "forbid_commit_past_failed":
			r.ForbidCommitPastFailed, err = v.AsBoolPtr()
		case "retry_containment":
			r.RetryContainment, err = v.AsString()
		case "retry_scope":
			r.RetryScope, err = v.AsString()
		case "consistent_payload_on_retry":
			r.ConsistentPayloadOnRetry, err = v.AsBool()
		case "ignore_fields":
			r.IgnoreFields, err = v.AsStringSlice()
		case "gateways":
			r.Gateways, err = v.AsStringSlice()
		default:
			continue
		}
		if err != nil {
			return r, fmt.Errorf("%s: %w", k, err)
		}
	}
	return r, nil
}

// LoadInvariants reads and parses a .kavach/invariants.yaml file.
func LoadInvariants(path string) (*InvariantsFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseInvariants(b)
}

// MarshalInvariants renders inv as clean, deterministic YAML.
func MarshalInvariants(inv *InvariantsFile) ([]byte, error) {
	if err := inv.Validate(); err != nil {
		return nil, err
	}
	var w YAMLWriter
	w.KV(0, "service", inv.Service)
	if len(inv.Sinks) > 0 {
		w.Line("sinks:")
		for _, name := range sortedKeys(inv.Sinks) {
			s := inv.Sinks[name]
			w.Line("  " + FormatYAMLScalar(name) + ":")
			w.KVAlways(4, "delivery", s.Delivery)
			w.Bool(4, "idempotent", s.Idempotent)
			w.KV(4, "dedup_key", s.DedupKey)
			w.KV(4, "downstream", s.Downstream)
		}
	}
	if len(inv.Invariants) == 0 {
		w.Line("invariants: []")
		return w.Bytes(), nil
	}
	w.Line("invariants:")
	for i, r := range inv.Invariants {
		if i > 0 {
			w.WriteByte('\n')
		}
		w.Line("  - name: " + FormatYAMLScalar(r.Name))
		w.KVAlways(4, "kind", r.Kind)
		w.KV(4, "sink", r.Sink)
		w.List(4, "sinks", r.Sinks)
		w.KV(4, "key", r.Key)
		w.KV(4, "field", r.Field)
		w.IntPtr(4, "on_error_emit_count", r.OnErrorEmitCount)
		if r.MinRatioVsBaseline > 0 {
			w.Raw(4, "min_ratio_vs_baseline", formatFloat(r.MinRatioVsBaseline))
		}
		w.KV(4, "expr", r.Expr)
		w.KV(4, "anchor", r.Anchor)
		w.KV(4, "target", r.Target)
		w.Int(4, "within_steps", r.WithinSteps)
		if r.WithinMS > 0 {
			w.Raw(4, "within_ms", strconv.FormatInt(r.WithinMS, 10))
		}
		w.KV(4, "match", r.Match)
		w.Bool(4, "once_set", r.OnceSet)
		w.KV(4, "value", r.Value)
		w.KV(4, "before", r.Before)
		w.List(4, "after", r.After)
		w.KV(4, "scope", r.Scope)
		w.BoolPtr(4, "require_before_present", r.RequireBeforePresent)
		w.KV(4, "source", r.Source)
		w.KV(4, "commit_sink", r.CommitSink)
		w.KV(4, "seek_sink", r.SeekSink)
		w.KV(4, "dlq_sink", r.DLQSink)
		w.BoolPtr(4, "forbid_commit_past_failed", r.ForbidCommitPastFailed)
		w.KV(4, "retry_containment", r.RetryContainment)
		w.KV(4, "retry_scope", r.RetryScope)
		w.Bool(4, "consistent_payload_on_retry", r.ConsistentPayloadOnRetry)
		w.List(4, "ignore_fields", r.IgnoreFields)
		w.List(4, "gateways", r.Gateways)
	}
	return w.Bytes(), nil
}

func formatFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// WriteInvariants writes inv as YAML to path, creating parent directories as needed.
func WriteInvariants(path string, inv *InvariantsFile) error {
	b, err := MarshalInvariants(inv)
	if err != nil {
		return err
	}
	return writeYAMLFile(path, b)
}

// FindKnownFindingsFile returns filepath.Join(dir, DefaultKnownFindingsFile)
// if that file exists and is not a directory, or "" otherwise.
func FindKnownFindingsFile(dir string) string {
	return findConfigFile(dir, DefaultKnownFindingsFile)
}

// Validate checks a single KnownFinding for validity.
func (f KnownFinding) Validate() error {
	if strings.TrimSpace(f.Signature) == "" {
		return errors.New("known finding is missing signature")
	}
	return nil
}

// Validate checks KnownFindingsFile and all contained findings for validity.
func (kf *KnownFindingsFile) Validate() error {
	if kf == nil {
		return errors.New("kconfig: nil known findings file")
	}
	seen := make(map[string]bool, len(kf.Findings))
	for i, f := range kf.Findings {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("kconfig: finding[%d]: %w", i, err)
		}
		key := f.Signature + "\x00" + f.Fixture
		if seen[key] {
			return fmt.Errorf("kconfig: duplicate known finding signature %q", f.Signature)
		}
		seen[key] = true
	}
	return nil
}

// ParseKnownFindings parses YAML bytes into a validated KnownFindingsFile.
func ParseKnownFindings(data []byte) (*KnownFindingsFile, error) {
	root, err := parseRootMap(data, "known-findings.yaml")
	if err != nil {
		return nil, err
	}
	out := &KnownFindingsFile{}
	for _, k := range root.Keys {
		v := root.Fields[k]
		switch k {
		case "service":
			if out.Service, err = v.AsString(); err != nil {
				return nil, fmt.Errorf("kconfig: service: %w", err)
			}
		case "findings":
			if v.IsNull() {
				continue
			}
			if v.Kind != YAMLSeq {
				return nil, fmt.Errorf("kconfig: findings: line %d: expected list", v.Line)
			}
			for idx, item := range v.Items {
				f, err := decodeKnownFinding(item)
				if err != nil {
					return nil, fmt.Errorf("kconfig: findings[%d]: %w", idx, err)
				}
				out.Findings = append(out.Findings, f)
			}
		}
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

func decodeKnownFinding(n *YAMLNode) (KnownFinding, error) {
	if err := requireMapping(n, "finding"); err != nil {
		return KnownFinding{}, err
	}
	var f KnownFinding
	var err error
	for _, k := range n.Keys {
		v := n.Fields[k]
		switch k {
		case "signature":
			f.Signature, err = v.AsString()
		case "reason":
			f.Reason, err = v.AsString()
		case "added_at":
			f.AddedAt, err = v.AsString()
		case "fixture":
			f.Fixture, err = v.AsString()
		default:
			continue
		}
		if err != nil {
			return f, fmt.Errorf("%s: %w", k, err)
		}
	}
	return f, nil
}

// LoadKnownFindings reads and parses a .kavach/known-findings.yaml file.
func LoadKnownFindings(path string) (*KnownFindingsFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKnownFindings(b)
}

// MarshalKnownFindings renders kf as clean, deterministic YAML.
func MarshalKnownFindings(kf *KnownFindingsFile) ([]byte, error) {
	if err := kf.Validate(); err != nil {
		return nil, err
	}
	var w YAMLWriter
	w.KV(0, "service", kf.Service)
	if len(kf.Findings) == 0 {
		w.Line("findings: []")
		return w.Bytes(), nil
	}
	w.Line("findings:")
	for i, f := range kf.Findings {
		if i > 0 {
			w.WriteByte('\n')
		}
		w.Line("  - signature: " + FormatYAMLScalar(f.Signature))
		w.KV(4, "reason", f.Reason)
		w.KV(4, "added_at", f.AddedAt)
		w.KV(4, "fixture", f.Fixture)
	}
	return w.Bytes(), nil
}

// WriteKnownFindings writes kf as YAML to path, creating parent directories as needed.
func WriteKnownFindings(path string, kf *KnownFindingsFile) error {
	b, err := MarshalKnownFindings(kf)
	if err != nil {
		return err
	}
	return writeYAMLFile(path, b)
}
