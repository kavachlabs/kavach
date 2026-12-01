// Command v05host is a minimal Kavach host used by v05 CLI/MCP tests to
// exercise reordered_effects, clock_rot_warning / --rebase-timestamps, and
// --repeat effect-order volatility.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type handler struct {
	mode      string
	stateFile string
}

func (h *handler) Handle(env kavach.Env, in kavach.Input) error {
	var ev struct {
		Op         string `json:"op"`
		Ver        string `json:"ver"`
		IngestedAt string `json:"ingested_at"`
	}
	_ = json.Unmarshal(in.Data, &ev)
	switch h.mode {
	case "normal", "normal_v2":
		ver := "v1"
		if h.mode == "normal_v2" {
			ver = "v2"
		}
		env.Emit("kafka:events_enriched", []byte(`{"ver":"`+ver+`"}`))
		_, _ = env.Query("redis:zadd", []byte(`{"key":"refresh"}`))
	case "swapped", "swapped_v2":
		ver := "v1"
		if h.mode == "swapped_v2" {
			ver = "v2"
		}
		_, _ = env.Query("redis:zadd", []byte(`{"key":"refresh"}`))
		env.Emit("kafka:events_enriched", []byte(`{"ver":"`+ver+`"}`))
	case "ttlrot", "ttlrot_v2":
		ts, err := time.Parse(time.RFC3339, ev.IngestedAt)
		if err != nil {
			return err
		}
		if time.Since(ts) > 12*time.Hour {
			env.Emit("kafka:events_dead_letter", []byte(`{"failed_at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`))
			return nil
		}
		ver := "v1"
		if h.mode == "ttlrot_v2" {
			ver = "v2"
		}
		env.Emit("kafka:events_enriched", []byte(`{"ver":"`+ver+`"}`))
	case "volatile":
		n := 0
		if b, err := os.ReadFile(h.stateFile); err == nil {
			n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		_ = os.WriteFile(h.stateFile, []byte(strconv.Itoa(n+1)), 0o644)
		if n%2 == 0 {
			env.Emit("kafka:a", []byte("a"))
			env.Emit("kafka:b", []byte("b"))
		} else {
			env.Emit("kafka:b", []byte("b"))
			env.Emit("kafka:a", []byte("a"))
		}
	default:
		return fmt.Errorf("unknown mode %q", h.mode)
	}
	return nil
}

func main() {
	if len(os.Args) < 3 || os.Args[len(os.Args)-1] != kavach.HostCommand {
		os.Exit(2)
	}
	mode := os.Args[1]
	stateFile := ""
	if len(os.Args) >= 4 {
		stateFile = os.Args[2]
	}
	if err := kavach.ServeHost(func() kavach.Handler {
		return &handler{mode: mode, stateFile: stateFile}
	}, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
