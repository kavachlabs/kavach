package livehost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

// Serve speaks the host protocol (SPEC.md §9) on in and out, driving cfg's
// stack. Anything that keeps the stack from being driven is sent as `fatal`,
// which stops the replay instead of counting as the service's failure.
func Serve(cfg *Config, in io.Reader, out io.Writer) error {
	send := func(msg map[string]any) error {
		b, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		_, err = out.Write(append(b, '\n'))
		return err
	}
	err := serve(cfg, bufio.NewReader(in), send)
	if err != nil {
		_ = send(map[string]any{"t": "fatal", "message": err.Error()})
	}
	return err
}

func serve(cfg *Config, in *bufio.Reader, send func(map[string]any) error) error {
	if err := checkStepTimeout(cfg); err != nil {
		return err
	}
	if err := cfg.checkEnv(); err != nil {
		return err
	}
	unlock, err := lockStack(cfg.path)
	if err != nil {
		return err
	}
	defer unlock()

	ctx := context.Background()
	stack := NewStack(cfg)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return errors.New("the driver closed the session without end")
		}
		var m struct {
			T        string `json:"t"`
			Protocol int    `json:"protocol"`
			Start    string `json:"start"`
			Seq      string `json:"seq"`
			Source   string `json:"source"`
			Position string `json:"position"`
			Data     []byte `json:"data"`
		}
		if err := json.Unmarshal(line, &m); err != nil {
			return fmt.Errorf("malformed message from the driver: %w", err)
		}
		switch m.T {
		case "end":
			return nil
		case "abort": // sent for a step that is already done
		case "hello", "reset":
			if m.Protocol > 1 {
				return fmt.Errorf("want protocol 1, got %d", m.Protocol)
			}
			if m.Start == "snapshot" {
				return errors.New("a live stack cannot start from a snapshot")
			}
			if err := stack.Reset(ctx); err != nil {
				return err
			}
			if err := send(map[string]any{"t": "ready", "protocol": 1, "sdk": "kavach-live/" + kavach.Version, "invariants": []string{}}); err != nil {
				return err
			}
		case "step":
			outs, rejected, err := stack.Step(ctx, Input{Seq: m.Seq, Source: m.Source, Position: m.Position, Data: m.Data})
			if err != nil {
				return err
			}
			for _, o := range outs {
				if err := send(map[string]any{"t": "emit", "sink": o.Sink, "data": o.Data, "scope": "remote"}); err != nil {
					return err
				}
			}
			done := map[string]any{"t": "done", "outcome": "ok"}
			if rejected != "" {
				done["outcome"], done["message"] = "error", rejected
			}
			if err := send(done); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected %q from the driver", m.T)
		}
	}
}

// checkStepTimeout makes sure the driver waits longer than the stack may take.
// Otherwise a slow step would be reported as the service hanging.
func checkStepTimeout(cfg *Config) error {
	limit := 10 * time.Second
	if s := os.Getenv(StepTimeoutEnv); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("%s: %w", StepTimeoutEnv, err)
		}
		limit = d
	}
	if cfg.Timeout >= limit {
		return fmt.Errorf("timeout %s does not fit in the %s kavach allows a step; set %s=%s", cfg.Timeout, limit, StepTimeoutEnv, cfg.Timeout+5*time.Second)
	}
	return nil
}
