package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
)

const metaHostMainGo = `package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type wireRec struct {
	Partition int32  ` + "`json:\"partition\"`" + `
	Offset    int64  ` + "`json:\"offset\"`" + `
	KeyB64    string ` + "`json:\"key_b64,omitempty\"`" + `
	ValueB64  string ` + "`json:\"value_b64,omitempty\"`" + `
}

type handler struct {
	mode string
}

func (h *handler) Handle(env kavach.Env, in kavach.Input) error {
	switch h.mode {
	case "batch_ok", "batch_bug":
		if strings.HasPrefix(in.Source, "kafka-batch:") {
			var recs []wireRec
			if err := json.Unmarshal(in.Data, &recs); err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, rec := range recs {
				raw, err := base64.StdEncoding.DecodeString(rec.ValueB64)
				if err != nil {
					return err
				}
				var msg struct {
					ID string ` + "`json:\"id\"`" + `
				}
				if err := json.Unmarshal(raw, &msg); err != nil {
					return err
				}
				if h.mode == "batch_bug" {
					if seen[msg.ID] {
						continue
					}
					seen[msg.ID] = true
				}
				env.Emit("kafka:processed", []byte(fmt.Sprintf(` + "`{\"id\":%q}`" + `, msg.ID)))
			}
			return nil
		}
		var msg struct {
			ID string ` + "`json:\"id\"`" + `
		}
		if err := json.Unmarshal(in.Data, &msg); err != nil {
			return err
		}
		env.Emit("kafka:processed", []byte(fmt.Sprintf(` + "`{\"id\":%q}`" + `, msg.ID)))
		return nil

	case "retry_ok":
		var err error
		for i := 0; i < 2; i++ {
			_, err = env.Query("http:POST /v1/charges", []byte(` + "`{\"method\":\"POST\",\"url\":\"/v1/charges\"}`" + `))
			if err == nil {
				env.Emit("kafka:charged", []byte(` + "`{\"ok\":true,\"status\":\"charged\"}`" + `))
				return nil
			}
		}
		return err

	case "retry_bug":
		for i := 0; i < 2; i++ {
			env.Emit("kafka:charged", []byte(` + "`{\"ok\":true,\"status\":\"charged\"}`" + `))
			if _, err := env.Query("http:POST /v1/charges", []byte(` + "`{\"method\":\"POST\",\"url\":\"/v1/charges\"}`" + `)); err == nil {
				return nil
			}
		}
		return errors.New("exhausted")

	case "no_retry":
		if _, err := env.Query("http:POST /v1/charges", []byte(` + "`{\"method\":\"POST\",\"url\":\"/v1/charges\"}`" + `)); err != nil {
			return err
		}
		env.Emit("kafka:charged", []byte(` + "`{\"ok\":true,\"status\":\"charged\"}`" + `))
		return nil

	default:
		return fmt.Errorf("unknown mode %q", h.mode)
	}
}

func main() {
	if len(os.Args) < 3 || os.Args[len(os.Args)-1] != kavach.HostCommand {
		os.Exit(2)
	}
	mode := os.Args[1]
	if err := kavach.ServeHost(func() kavach.Handler { return &handler{mode: mode} }, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`

func buildMetamorphicCLITestHost(t *testing.T, work string) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs(filepath.Join(wd, "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	hostDir := filepath.Join(work, "metahost")
	if err := os.MkdirAll(hostDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module metahost\n\ngo 1.23\n\nrequire github.com/kavachlabs/kavach v0.0.0\n\nreplace github.com/kavachlabs/kavach => %s\n", repoRoot)
	if err := os.WriteFile(filepath.Join(hostDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostDir, "main.go"), []byte(metaHostMainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(work, "metahost-bin")
	cmd := exec.Command("go", "build", "-mod=mod", "-o", binPath, ".")
	cmd.Dir = hostDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build metahost: %v\n%s", err, out)
	}
	return binPath
}

func writeCLIBatchCapsule(t *testing.T, path string) {
	t.Helper()
	type wireRec struct {
		Partition int32  `json:"partition"`
		Offset    int64  `json:"offset"`
		KeyB64    string `json:"key_b64,omitempty"`
		ValueB64  string `json:"value_b64,omitempty"`
	}
	recsPayload := []wireRec{
		{
			Partition: 0,
			Offset:    10,
			KeyB64:    base64.StdEncoding.EncodeToString([]byte("dup")),
			ValueB64:  base64.StdEncoding.EncodeToString([]byte(`{"id":"dup"}`)),
		},
		{
			Partition: 0,
			Offset:    11,
			KeyB64:    base64.StdEncoding.EncodeToString([]byte("dup")),
			ValueB64:  base64.StdEncoding.EncodeToString([]byte(`{"id":"dup"}`)),
		},
	}
	data, _ := json.Marshal(recsPayload)
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka-batch:events", Position: "batch:0:10-11", Data: data},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:processed", Data: []byte(`{"id":"dup"}`)},
		{Seq: 3, Type: journal.TypeOutput, Sink: "kafka:processed", Data: []byte(`{"id":"dup"}`)},
	}
	meta := journal.Meta{Service: "events", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func writeCLIGatewayCapsule(t *testing.T, path string) {
	t.Helper()
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical},
		{Seq: 1, Type: journal.TypeInput, Source: "kafka:orders", Position: "0:1", Data: []byte(`{"order_id":"o1"}`)},
		{Seq: 2, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST /v1/charges", Request: []byte(`{"method":"POST","url":"/v1/charges"}`), Response: []byte(`{"id":"ch1"}`)},
		{Seq: 3, Type: journal.TypeOutput, Sink: "kafka:charged", Data: []byte(`{"ok":true,"status":"charged"}`)},
	}
	meta := journal.Meta{Service: "orders", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(path, meta, recs); err != nil {
		t.Fatal(err)
	}
}

func TestRulesCheckMetamorphicCLI(t *testing.T) {
	work := t.TempDir()
	host := buildMetamorphicCLITestHost(t, work)
	batchFx := filepath.Join(work, "batch.kavach")
	writeCLIBatchCapsule(t, batchFx)
	gwFx := filepath.Join(work, "gw.kavach")
	writeCLIGatewayCapsule(t, gwFx)

	// 1. batch_framing_equivalence holds + standard never rule holds + --mutate reports skipped on metamorphic.
	invHold := filepath.Join(work, "inv_hold.yaml")
	if err := os.WriteFile(invHold, []byte(`version: 1
invariants:
  - name: batch_ok
    kind: batch_framing_equivalence
    source: kafka:events
    sinks:
      - kafka:processed
  - name: emit_processed
    kind: at_least_once_emit
    sink: kafka:processed
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI(t, "rules", "check", batchFx, "--bin", host+" batch_ok", "--invariants", invHold, "--mutate", "--json")
	if code != exitPass {
		t.Fatalf("rules check hold failed exit=%d:\n%s%s", code, out, errs)
	}
	var parsedHold struct {
		Passed bool `json:"passed"`
		Rules  []struct {
			Name           string `json:"name"`
			Kind           string `json:"kind"`
			Status         string `json:"status"`
			MutationStatus string `json:"mutation_status"`
			Passed         bool   `json:"passed"`
		} `json:"rules"`
	}
	if err := json.Unmarshal([]byte(out), &parsedHold); err != nil {
		t.Fatalf("unmarshal hold JSON: %v\n%s", err, out)
	}
	if !parsedHold.Passed || len(parsedHold.Rules) != 2 {
		t.Fatalf("unexpected hold report: %+v", parsedHold)
	}
	if parsedHold.Rules[0].Status != "holds" || parsedHold.Rules[0].MutationStatus != "skipped" {
		t.Fatalf("expected holds + mutation skipped on metamorphic rule, got %+v", parsedHold.Rules[0])
	}
	if parsedHold.Rules[1].Status != "holds" || parsedHold.Rules[1].MutationStatus != "caught" {
		t.Fatalf("expected holds + caught on mixed standard rule, got %+v", parsedHold.Rules[1])
	}

	// Determinism across repeated runs.
	_, out2, _ := runCLI(t, "rules", "check", batchFx, "--bin", host+" batch_ok", "--invariants", invHold, "--mutate", "--json")
	if out != out2 {
		t.Fatalf("non-deterministic rules check JSON:\n%s\nvs\n%s", out, out2)
	}

	// 2. buggy batch handler reports violated and exits non-zero.
	code, outBug, errs := runCLI(t, "rules", "check", batchFx, "--bin", host+" batch_bug", "--invariants", invHold, "--json")
	if code != exitFail {
		t.Fatalf("expected exitFail on violated batch rule, got %d\n%s%s", code, outBug, errs)
	}
	if !strings.Contains(outBug, `"status": "violated"`) {
		t.Fatalf("expected violated status in JSON:\n%s", outBug)
	}

	// 3. vacuous when no matching source (passes without --strict-vacuous, fails with --strict-vacuous).
	invVac := filepath.Join(work, "inv_vac.yaml")
	if err := os.WriteFile(invVac, []byte(`version: 1
invariants:
  - name: batch_other
    kind: batch_framing_equivalence
    source: kafka:other_topic
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, outVac, errs := runCLI(t, "rules", "check", batchFx, "--bin", host+" batch_ok", "--invariants", invVac, "--json")
	if code != exitPass {
		t.Fatalf("expected exitPass on non-strict vacuous, got %d\n%s%s", code, outVac, errs)
	}
	if !strings.Contains(outVac, `"status": "vacuous"`) {
		t.Fatalf("expected vacuous status in JSON:\n%s", outVac)
	}
	code, _, _ = runCLI(t, "rules", "check", batchFx, "--bin", host+" batch_ok", "--invariants", invVac, "--strict-vacuous", "--json")
	if code != exitFail {
		t.Fatalf("expected exitFail with --strict-vacuous, got %d", code)
	}

	// 4. fault_absorption_equivalence: retry_ok -> holds, no_retry -> holds with inconclusive (not violated!), retry_bug -> violated.
	invFault := filepath.Join(work, "inv_fault.yaml")
	if err := os.WriteFile(invFault, []byte(`version: 1
invariants:
  - name: fault_abs
    kind: fault_absorption_equivalence
    sinks:
      - kafka:charged
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, outRetryOK, errs := runCLI(t, "rules", "check", gwFx, "--bin", host+" retry_ok", "--invariants", invFault, "--json")
	if code != exitPass || !strings.Contains(outRetryOK, `"status": "holds"`) {
		t.Fatalf("expected retry_ok holds, got code=%d\n%s%s", code, outRetryOK, errs)
	}

	code, outNoRetry, errs := runCLI(t, "rules", "check", gwFx, "--bin", host+" no_retry", "--invariants", invFault, "--json")
	if code != exitPass {
		t.Fatalf("expected no_retry to exit 0 (inconclusive is NOT violation), got code=%d\n%s%s", code, outNoRetry, errs)
	}
	if !strings.Contains(outNoRetry, `"fault_not_absorbed"`) || strings.Contains(outNoRetry, `"status": "violated"`) {
		t.Fatalf("expected inconclusive fault_not_absorbed and not violated:\n%s", outNoRetry)
	}

	code, outRetryBug, _ := runCLI(t, "rules", "check", gwFx, "--bin", host+" retry_bug", "--invariants", invFault)
	if code != exitFail || !strings.Contains(outRetryBug, "violated") {
		t.Fatalf("expected retry_bug to exit fail with violated in text output, got code=%d\n%s", code, outRetryBug)
	}
}
