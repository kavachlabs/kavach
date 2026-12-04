package replay_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

func TestPromoteJournalStripsInternalSQLAndCacheRetainsBoundary(t *testing.T) {
	raw := &journal.Journal{
		Header: journal.Header{
			Major: journal.Major,
			Minor: journal.Minor,
			Meta: journal.Meta{
				Service:     "billing",
				Start:       journal.StartSnapshot,
				Compression: journal.CompressionNone,
				RecordedAt:  "2026-12-01T00:00:00Z",
				Run:         "run-42",
			},
		},
		Records: []journal.Record{
			{Seq: 0, Type: journal.TypeSnapshot, Data: []byte(`{"version":1,"schema_hash":"abc","tables":[]}`)},
			{Seq: 1, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{
				{Key: "env.REGION", Form: journal.FactValue, Value: []byte("us-east-1")},
			}},
			{Seq: 2, Type: journal.TypeInput, Source: "http:POST /charge", Position: "1", Data: []byte(`{"order_id":"ord-1","amount":1000}`)},
			{Seq: 3, Type: journal.TypeConfig, Flags: journal.FlagCritical, Key: "tax_bps", Present: true, Value: []byte("825"), Source: "env"},
			{Seq: 4, Type: journal.TypeClock, UnixNanos: 1_700_000_000_000_000_000},
			{Seq: 5, Type: journal.TypeRand, Data: []byte{1, 2, 3, 4}},
			{Seq: 6, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:seed", Request: []byte(`seed`), Response: []byte(`{"version":1,"tables":[]}`)},
			// Internal SQL + cache gateways that MUST be stripped:
			{Seq: 7, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`{"sql":"SELECT * FROM users"}`), Response: []byte(`{}`)},
			{Seq: 8, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pgx:query", Request: []byte(`SELECT 1`), Response: []byte(`1`)},
			{Seq: 9, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "postgres:exec", Request: []byte(`UPDATE a`), Response: []byte(`1`)},
			{Seq: 10, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "sql:query", Request: []byte(`SELECT 2`), Response: []byte(`2`)},
			{Seq: 11, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "mysql:select", Request: []byte(`SELECT 3`), Response: []byte(`3`)},
			{Seq: 12, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "sqlite:query", Request: []byte(`SELECT 4`), Response: []byte(`4`)},
			{Seq: 13, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`{"cmd":"GET","key":"k"}`), Response: []byte(`"v"`)},
			{Seq: 14, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "memcached:get", Request: []byte(`k`), Response: []byte(`v`)},
			// External HTTP & RPC stubs that MUST be retained:
			{Seq: 15, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:POST", Request: []byte(`{"url":"https://stripe.test/charge"}`), Response: []byte(`{"id":"ch_1"}`)},
			{Seq: 16, Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "grpc:risk.Score", Request: []byte(`{"order_id":"ord-1"}`), Response: []byte(`{"ok":true}`)},
			// Internal outputs that MUST be stripped:
			{Seq: 17, Type: journal.TypeOutput, Sink: "pg:exec", Data: []byte(`{"sql":"UPDATE orders SET paid = true"}`)},
			{Seq: 18, Type: journal.TypeOutput, Sink: "redis:set", Data: []byte(`SET ord-1 paid`)},
			// External output & marker that MUST be retained:
			{Seq: 19, Type: journal.TypeOutput, Sink: "kafka:billing.charged", Data: []byte(`{"order_id":"ord-1","charge_id":"ch_1"}`)},
			{Seq: 20, Type: journal.TypeMarker, Kind: journal.MarkerError, Message: "sample trailing marker"},
		},
	}

	res, err := replay.PromoteJournal(raw, replay.PromoteOptions{
		PromotedFrom: "billing/run-42.kavach",
		Invariants: []kconfig.InvariantRule{
			{Name: "billing_anti_lobotomy", Kind: kconfig.KindAntiLobotomy, Sink: "kafka:billing.charged", MinRatioVsBaseline: 1.0},
		},
	})
	if err != nil {
		t.Fatalf("PromoteJournal: %v", err)
	}
	if res.Tier != journal.TierAntibody || !replay.IsAntibodyJournal(res.Antibody) {
		t.Fatalf("expected Tier=antibody, got %q", res.Tier)
	}
	if res.PromotedFrom != "billing/run-42.kavach" {
		t.Fatalf("PromotedFrom = %q, want billing/run-42.kavach", res.PromotedFrom)
	}
	if res.StrippedGateways != 8 {
		t.Fatalf("StrippedGateways = %d, want 8", res.StrippedGateways)
	}
	if res.StrippedOutputs != 2 {
		t.Fatalf("StrippedOutputs = %d, want 2", res.StrippedOutputs)
	}
	if res.RetainedSeedRecords != 2 {
		t.Fatalf("RetainedSeedRecords = %d, want 2 (snapshot + pg:seed)", res.RetainedSeedRecords)
	}
	if res.RetainedGateways != 2 || res.RetainedOutputs != 1 {
		t.Fatalf("retained gateways=%d outputs=%d, want 2 and 1", res.RetainedGateways, res.RetainedOutputs)
	}
	if len(res.InvariantStats) != 1 || res.InvariantStats[0].Status != replay.InvariantStatusHolds {
		t.Fatalf("unexpected invariant stats: %+v", res.InvariantStats)
	}

	// Verify roundtrip through journal.Encode / journal.Decode and contiguous seqs.
	var buf bytes.Buffer
	if err := journal.Encode(&buf, res.Antibody.Header.Meta, res.Antibody.Records); err != nil {
		t.Fatalf("journal.Encode antibody: %v", err)
	}
	decoded, err := journal.Decode(&buf)
	if err != nil {
		t.Fatalf("journal.Decode antibody: %v", err)
	}
	if decoded.Header.Meta.Tier != journal.TierAntibody || decoded.Header.Meta.PromotedFrom != "billing/run-42.kavach" {
		t.Fatalf("decoded meta mismatch: %+v", decoded.Header.Meta)
	}
	if len(decoded.Records) != 11 {
		t.Fatalf("decoded records = %d, want 11", len(decoded.Records))
	}
	for i, r := range decoded.Records {
		if r.Seq != uint64(i) {
			t.Fatalf("record %d has seq %d, want contiguous %d", i, r.Seq, i)
		}
		if r.Type == journal.TypeGateway && replay.IsInternalBoundaryGateway(r.Gateway) {
			t.Fatalf("unexpected internal gateway left in antibody: %s", r.Gateway)
		}
		if r.Type == journal.TypeOutput && replay.IsInternalBoundaryOutput(r.Sink) {
			t.Fatalf("unexpected internal output left in antibody: %s", r.Sink)
		}
	}
}

func TestPromoteFileSupportsKARBundles(t *testing.T) {
	dir := t.TempDir()
	j1 := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"id":1}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "pg:select", Request: []byte(`SELECT 1`), Response: []byte(`1`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "http:GET", Request: []byte(`https://ext/1`), Response: []byte(`ok`)},
		journal.Record{Type: journal.TypeOutput, Sink: "pg:exec", Data: []byte(`UPDATE x`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events", Data: []byte(`{"id":1}`)},
	)
	j2 := hostJournal(nil,
		journal.Record{Type: journal.TypeInput, Source: "http", Data: []byte(`{"id":2}`)},
		journal.Record{Type: journal.TypeGateway, Flags: journal.FlagCritical, Gateway: "redis:get", Request: []byte(`GET k`), Response: []byte(`v`)},
		journal.Record{Type: journal.TypeOutput, Sink: "kafka:events", Data: []byte(`{"id":2}`)},
	)

	var b1, b2 bytes.Buffer
	if err := journal.Encode(&b1, j1.Header.Meta, j1.Records); err != nil {
		t.Fatal(err)
	}
	if err := journal.Encode(&b2, j2.Header.Meta, j2.Records); err != nil {
		t.Fatal(err)
	}
	karBytes, err := replay.EncodeKAR([]replay.KAREntry{
		{Cell: "cell-a", CellEpoch: 1, TxID: 10, Bytes: b1.Bytes()},
		{Cell: "cell-b", CellEpoch: 2, TxID: 20, Bytes: b2.Bytes()},
	})
	if err != nil {
		t.Fatalf("EncodeKAR: %v", err)
	}
	if !replay.IsKARData(karBytes) {
		t.Fatal("IsKARData returned false for valid KAR1 bundle")
	}

	karPath := filepath.Join(dir, "bundle.kar")
	if err := os.WriteFile(karPath, karBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	results, err := replay.PromoteFile(karPath, replay.PromoteOptions{})
	if err != nil {
		t.Fatalf("PromoteFile(.kar): %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Cell != "cell-a" || results[0].StrippedGateways != 1 || results[0].StrippedOutputs != 1 || results[0].RetainedGateways != 1 || results[0].RetainedOutputs != 1 {
		t.Fatalf("unexpected result[0]: %+v", results[0])
	}
	if !strings.Contains(results[0].PromotedFrom, "bundle.kar#cell-a") {
		t.Fatalf("unexpected PromotedFrom[0]: %q", results[0].PromotedFrom)
	}
	if results[1].Cell != "cell-b" || results[1].StrippedGateways != 1 || results[1].RetainedOutputs != 1 {
		t.Fatalf("unexpected result[1]: %+v", results[1])
	}
}

const ormSwapMainGo = `package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	kavach "github.com/kavachlabs/kavach/sdk/go"
)

type orderInput struct {
	UserID  string ` + "`json:\"user_id\"`" + `
	OrderID string ` + "`json:\"order_id\"`" + `
	Amount  int64  ` + "`json:\"amount\"`" + `
}

type seedState struct {
	Balances map[string]int64  ` + "`json:\"balances\"`" + `
	Tiers    map[string]string ` + "`json:\"tiers\"`" + `
	Discounts map[string]int64 ` + "`json:\"discounts\"`" + `
}

type orderHandler struct {
	mode  string // "gorm" | "sqlc" | "bad-http" | "bad-sink" | "bad-inv"
	state seedState
}

func newHandler(mode string) *orderHandler {
	return &orderHandler{
		mode: mode,
		state: seedState{
			Balances:  map[string]int64{"u1": 1000},
			Tiers:     map[string]string{"u1": "gold"},
			Discounts: map[string]int64{"gold": 10}, // 10%
		},
	}
}

func (h *orderHandler) Snapshot() ([]byte, error) { return json.Marshal(h.state) }
func (h *orderHandler) Restore(b []byte) error    { return json.Unmarshal(b, &h.state) }

func (h *orderHandler) Invariants() []kavach.Invariant {
	return []kavach.Invariant{
		{
			Name: "balance_non_negative",
			Check: func() error {
				for u, bal := range h.state.Balances {
					if bal < 0 {
						return fmt.Errorf("user %s balance %d < 0", u, bal)
					}
				}
				return nil
			},
		},
	}
}

func (h *orderHandler) Handle(env kavach.Env, in kavach.Input) error {
	var req orderInput
	if err := json.Unmarshal(in.Data, &req); err != nil {
		return err
	}
	ts := env.Now().UTC().Format(time.RFC3339)

	// Both GORM and sqlc read logical seed state via pg:seed (retained in antibody).
	if _, err := env.Query("pg:seed", []byte(` + "`{\"table\":\"users\"}`" + `)); err != nil {
		return err
	}

	var bal int64
	var discPct int64
	if h.mode == "gorm" {
		// GORM-style: Redis cache check + multi-query SQL + Redis cache fill.
		_, _ = env.Query("redis:get", []byte(fmt.Sprintf(` + "`{\"cmd\":\"GET\",\"key\":\"user:%s\"}`" + `, req.UserID)))
		uResp, err := env.Query("pg:select", []byte(fmt.Sprintf(` + "`{\"sql\":\"SELECT id, tier, balance FROM users WHERE id = $1 LIMIT 1\",\"args\":[%q]}`" + `, req.UserID)))
		if err != nil {
			return err
		}
		var uRow struct {
			Tier    string ` + "`json:\"tier\"`" + `
			Balance int64  ` + "`json:\"balance\"`" + `
		}
		_ = json.Unmarshal(uResp, &uRow)
		dResp, err := env.Query("pg:select", []byte(fmt.Sprintf(` + "`{\"sql\":\"SELECT pct FROM discounts WHERE tier = $1 LIMIT 1\",\"args\":[%q]}`" + `, uRow.Tier)))
		if err != nil {
			return err
		}
		var dRow struct {
			Pct int64 ` + "`json:\"pct\"`" + `
		}
		_ = json.Unmarshal(dResp, &dRow)
		_, _ = env.Query("redis:set", []byte(fmt.Sprintf(` + "`{\"cmd\":\"SET\",\"key\":\"user:%s\",\"args\":[%q,%q]}`" + `, req.UserID, req.UserID, uRow.Tier)))
		bal = uRow.Balance
		discPct = dRow.Pct
	} else {
		// sqlc-style: single joined query via pgx:query, zero Redis, reading logical seed state.
		_, _ = env.Query("pgx:query", []byte(fmt.Sprintf(` + "`{\"sql\":\"SELECT u.id, u.balance, d.pct FROM users u JOIN discounts d ON d.tier = u.tier WHERE u.id = $1\",\"args\":[%q]}`" + `, req.UserID)))
		bal = h.state.Balances[req.UserID]
		tier := h.state.Tiers[req.UserID]
		discPct = h.state.Discounts[tier]
	}

	if bal == 0 {
		bal = h.state.Balances[req.UserID]
	}
	if discPct == 0 {
		discPct = h.state.Discounts[h.state.Tiers[req.UserID]]
	}
	charged := req.Amount - (req.Amount*discPct)/100

	// External HTTP payment stub (MUST match across both GORM and sqlc).
	httpURL := "https://psp.example/v1/charges"
	if h.mode == "bad-http" {
		httpURL = "https://psp.example/v2/WRONG"
	}
	pspReq, _ := json.Marshal(map[string]any{
		"method": "POST",
		"url":    httpURL,
		"body": map[string]any{
			"order_id": req.OrderID,
			"cents":    charged,
		},
	})
	pspResp, err := env.Query("http:POST", pspReq)
	if err != nil {
		return err
	}
	var psp struct {
		ChargeID string ` + "`json:\"charge_id\"`" + `
	}
	_ = json.Unmarshal(pspResp, &psp)

	if h.mode == "bad-inv" {
		h.state.Balances[req.UserID] = -50
	} else {
		h.state.Balances[req.UserID] = bal - charged
	}

	if h.mode == "gorm" {
		_, _ = env.Query("pg:exec", []byte(fmt.Sprintf(` + "`{\"sql\":\"UPDATE users SET balance = $1 WHERE id = $2\",\"args\":[%d,%q]}`" + `, h.state.Balances[req.UserID], req.UserID)))
		env.Emit("pg:exec", []byte(fmt.Sprintf(` + "`{\"sql\":\"INSERT INTO ledger_entries ...\",\"order\":%q}`" + `, req.OrderID)))
		env.Emit("redis:del", []byte(fmt.Sprintf(` + "`DEL user:%s`" + `, req.UserID)))
	} else {
		env.Emit("pg:exec", []byte(fmt.Sprintf(` + "`{\"sql\":\"UPDATE users SET balance = balance - $1 WHERE id = $2 RETURNING balance\",\"args\":[%d,%q]}`" + `, charged, req.UserID)))
	}

	sinkPayload := map[string]any{
		"order_id":  req.OrderID,
		"user_id":   req.UserID,
		"charged":   charged,
		"charge_id": psp.ChargeID,
		"ts":        ts,
	}
	if h.mode == "bad-sink" {
		sinkPayload["charged"] = charged + 999
	}
	outBytes, _ := json.Marshal(sinkPayload)
	env.Emit("kafka:orders.paid", outBytes)
	return nil
}

func recordGateway(gw string, req []byte) ([]byte, error) {
	switch {
	case gw == "pg:select" && strings.Contains(string(req), "FROM users"):
		return []byte(` + "`{\"tier\":\"gold\",\"balance\":1000}`" + `), nil
	case gw == "pg:select" && strings.Contains(string(req), "FROM discounts"):
		return []byte(` + "`{\"pct\":10}`" + `), nil
	case gw == "redis:get":
		return []byte(` + "`null`" + `), nil
	case gw == "redis:set":
		return []byte(` + "`\"OK\"`" + `), nil
	case gw == "pg:exec":
		return []byte(` + "`{\"rows_affected\":1}`" + `), nil
	case gw == "http:POST":
		return []byte(` + "`{\"charge_id\":\"ch_99\"}`" + `), nil
	case gw == "pg:seed":
		return []byte(` + "`{\"version\":1,\"tables\":[{\"table\":\"users\"}]}`" + `), nil
	}
	return nil, fmt.Errorf("unexpected gateway %s", gw)
}

func main() {
	if len(os.Args) >= 3 && os.Args[len(os.Args)-1] == kavach.HostCommand {
		mode := os.Args[1]
		if err := kavach.ServeHost(func() kavach.Handler { return newHandler(mode) }, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "record" {
		dir := os.Args[2]
		fixedTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		rec := kavach.NewRecorder(newHandler("gorm"), kavach.Options{
			Service: "orders",
			Dir:     dir,
			Clock:   func() time.Time { return fixedTime },
			Gateway: recordGateway,
		})
		if err := rec.Step(kavach.Input{
			Source:   "http:POST /orders",
			Position: "1",
			Data:     []byte(` + "`{\"user_id\":\"u1\",\"order_id\":\"ord-1\",\"amount\":250}`" + `),
		}); err != nil {
			fmt.Fprintln(os.Stderr, "step:", err)
			os.Exit(1)
		}
		if err := rec.Flush(true); err != nil {
			fmt.Fprintln(os.Stderr, "flush:", err)
			os.Exit(1)
		}
		filePath := rec.File()
		rec.Close()
		fmt.Print(filePath)
		return
	}
	os.Exit(2)
}
`

func buildORMSwapBinary(t *testing.T) string {
	t.Helper()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	modDir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/ormswap\n\ngo 1.23\n\nrequire (\n\tgithub.com/kavachlabs/kavach v0.0.0\n\tgithub.com/klauspost/compress v1.18.0 // indirect\n)\n\nreplace github.com/kavachlabs/kavach => %s\n", repoRoot)
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	goSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.sum"), goSum, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(ormSwapMainGo), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(modDir, "ormswap-svc")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ormswap-svc: %v\n%s", err, out)
	}
	return bin
}

func TestAntibodyReplayORMSwapGORMToSQLC(t *testing.T) {
	bin := buildORMSwapBinary(t)
	recDir := t.TempDir()
	recCmd := exec.Command(bin, "record", recDir)
	recOut, err := recCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("record gorm trace: %v\n%s", err, recOut)
	}
	rawPath := strings.TrimSpace(string(recOut))
	if rawPath == "" {
		t.Fatalf("expected recorded fixture path from recorder, got empty output")
	}
	raw, err := journal.ReadFile(rawPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Raw fixture replays cleanly on GORM binary, but fails on sqlc binary.
	resGORM, err := replay.RunHost(raw, bin+" gorm")
	if err != nil {
		t.Fatalf("RunHost raw on gorm: %v", err)
	}
	if resGORM.Status != replay.StatusOK {
		t.Fatalf("raw on gorm: got %s (%s), want ok", resGORM, resGORM.Detail)
	}
	resRawOnSQLC, err := replay.RunHost(raw, bin+" sqlc")
	if err != nil {
		t.Fatalf("RunHost raw on sqlc: %v", err)
	}
	if resRawOnSQLC.Passed() {
		t.Fatalf("expected raw fixture to fail on sqlc binary, got %s", resRawOnSQLC)
	}

	// 2. Promote the GORM recording to a Tier-2 Boundary-Only Semantic Antibody.
	invs := []kconfig.InvariantRule{
		{Name: "orders_paid_anti_lobotomy", Kind: kconfig.KindAntiLobotomy, Sink: "kafka:orders.paid", MinRatioVsBaseline: 1.0},
	}
	promoted, err := replay.PromoteJournal(raw, replay.PromoteOptions{
		PromotedFrom: filepath.Base(rawPath),
		Invariants:   invs,
	})
	if err != nil {
		t.Fatalf("PromoteJournal: %v", err)
	}
	if promoted.StrippedGateways != 5 || promoted.StrippedOutputs != 2 {
		t.Fatalf("expected 5 stripped gateways (redis+pg) and 2 stripped outputs (pg:exec, redis:del), got gw=%d out=%d",
			promoted.StrippedGateways, promoted.StrippedOutputs)
	}
	if promoted.RetainedSeedRecords != 1 || promoted.RetainedGateways != 1 || promoted.RetainedOutputs != 1 {
		t.Fatalf("expected 1 pg:seed, 1 http:POST stub, 1 kafka:orders.paid sink, got seed=%d gw=%d out=%d",
			promoted.RetainedSeedRecords, promoted.RetainedGateways, promoted.RetainedOutputs)
	}

	// 3. Persist antibody capsule to disk and reload it, then replay on sqlc-style binary.
	abPath := filepath.Join(t.TempDir(), "orders.antibody.kavach")
	if err := journal.WriteFile(abPath, promoted.Antibody.Header.Meta, promoted.Antibody.Records); err != nil {
		t.Fatal(err)
	}
	ab, err := journal.ReadFile(abPath)
	if err != nil {
		t.Fatal(err)
	}

	resSQLC, err := replay.RunHostWith(ab, bin+" sqlc", replay.Options{Invariants: invs})
	if err != nil {
		t.Fatalf("RunHost antibody on sqlc: %v", err)
	}
	if resSQLC.Status != replay.StatusOK || !resSQLC.Passed() {
		t.Fatalf("antibody on sqlc: got %s (%s), want ok", resSQLC, resSQLC.Detail)
	}
	if resSQLC.Tier != journal.TierAntibody {
		t.Fatalf("resSQLC.Tier = %q, want antibody", resSQLC.Tier)
	}
	if len(resSQLC.InvariantStats) != 1 || resSQLC.InvariantStats[0].Status != replay.InvariantStatusHolds {
		t.Fatalf("expected declarative invariant to hold on sqlc replay, got %+v", resSQLC.InvariantStats)
	}

	// 4. Antibody replay MUST still catch broken external HTTP stubs, external sinks, and invariants.
	badHTTP, err := replay.RunHost(ab, bin+" bad-http")
	if err != nil {
		t.Fatal(err)
	}
	if badHTTP.Status != replay.StatusNondeterministic {
		t.Fatalf("bad-http: got %s (%s), want nondeterministic", badHTTP, badHTTP.Detail)
	}

	badSink, err := replay.RunHost(ab, bin+" bad-sink")
	if err != nil {
		t.Fatal(err)
	}
	if badSink.Status != replay.StatusDiverged {
		t.Fatalf("bad-sink: got %s (%s), want diverged", badSink, badSink.Detail)
	}

	badInv, err := replay.RunHost(ab, bin+" bad-inv")
	if err != nil {
		t.Fatal(err)
	}
	if badInv.Status != replay.StatusInvariantViolated {
		t.Fatalf("bad-inv: got %s (%s), want invariant_violated", badInv, badInv.Detail)
	}
}

