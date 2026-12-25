// Package livehost is a replay host for services that cannot run a handler
// under Kavach. It drives a stack that is really running: each input is handed
// to a command that delivers it, and the rows that appear in the stack's real
// databases become the step's outputs.
package livehost

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
)

// DefaultConfig is where `kavach live init` writes the configuration.
const DefaultConfig = ".kavach/live.yaml"

const (
	defaultSettle  = 500 * time.Millisecond
	defaultTimeout = 8 * time.Second
	// StepTimeoutEnv raises the driver's limit on one step (SPEC.md §9.5).
	StepTimeoutEnv = "KAVACH_STEP_TIMEOUT"
)

// Observer is a command that prints the rows of one sink, one per line.
type Observer struct {
	Sink    string
	Command string
}

// Config describes a live stack. Commands run with sh in the config's directory.
type Config struct {
	Service string
	Reset   string
	Sources map[string]string // input source -> delivery command
	Observe []Observer
	Env     []string      // variables the commands need from the caller's environment
	Settle  time.Duration // rows must stay unchanged this long for a step to be over
	Timeout time.Duration // limit on one step or reset

	path string // absolute
}

// Load reads and validates a configuration.
func Load(path string) (*Config, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	root, err := kconfig.ParseYAML(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c := &Config{
		Service: root.Field("service").StringValue(),
		Reset:   root.Field("reset").StringValue(),
		Sources: map[string]string{},
		Settle:  defaultSettle,
		Timeout: defaultTimeout,
		path:    abs,
	}
	if c.Service == "" {
		c.Service = "live"
	}
	if n := root.Field("sources"); n != nil {
		for _, k := range n.Keys {
			c.Sources[k] = n.Fields[k].StringValue()
		}
	}
	if n := root.Field("observe"); n != nil {
		for _, k := range n.Keys {
			c.Observe = append(c.Observe, Observer{Sink: k, Command: n.Fields[k].StringValue()})
		}
	}
	if n := root.Field("env"); n != nil {
		if c.Env, err = n.AsStringSlice(); err != nil {
			return nil, fmt.Errorf("%s: env: %w", path, err)
		}
	}
	for key, dst := range map[string]*time.Duration{"settle": &c.Settle, "timeout": &c.Timeout} {
		if s := root.Field(key).StringValue(); s != "" {
			if *dst, err = time.ParseDuration(s); err != nil {
				return nil, fmt.Errorf("%s: %s: %w", path, key, err)
			}
		}
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// envFacts records the variables the commands need by hash, so that a capsule
// holds no secret and a replay takes each value from its own caller (SPEC.md
// §9.1).
func (c *Config) envFacts() ([]journal.Fact, error) {
	var facts []journal.Fact
	for _, name := range slices.Compact(slices.Sorted(slices.Values(c.Env))) {
		v, ok := os.LookupEnv(name)
		if !ok {
			return nil, fmt.Errorf("%s is listed under env but not set", name)
		}
		sum := sha256.Sum256([]byte(v))
		facts = append(facts, journal.Fact{Key: "env." + name, Form: journal.FactSHA256, Value: sum[:]})
	}
	return facts, nil
}

// checkEnv makes sure a host was given what its commands need: a driver passes
// only the variables the capsule names.
func (c *Config) checkEnv() error {
	for _, name := range c.Env {
		if _, ok := os.LookupEnv(name); !ok {
			return fmt.Errorf("%s is listed under env but did not reach the host: set it, and use a capsule that kavach live record made with it", name)
		}
	}
	return nil
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Reset) == "" {
		return errors.New("reset is required: without it, one replay's rows leak into the next")
	}
	if len(c.Sources) == 0 {
		return errors.New("sources is required: a command to deliver each input source")
	}
	if len(c.Observe) == 0 {
		return errors.New("observe is required: a command to print each sink's rows")
	}
	for src, cmd := range c.Sources {
		if strings.TrimSpace(cmd) == "" {
			return fmt.Errorf("sources: %s has no command", src)
		}
	}
	for _, o := range c.Observe {
		if strings.TrimSpace(o.Command) == "" {
			return fmt.Errorf("observe: %s has no command", o.Sink)
		}
	}
	if c.Settle <= 0 || c.Timeout <= c.Settle {
		return fmt.Errorf("want 0 < settle < timeout, got settle %s and timeout %s", c.Settle, c.Timeout)
	}
	return nil
}
