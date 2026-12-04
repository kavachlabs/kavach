package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/journal"
	"github.com/kavachlabs/kavach/replay"
)

// storeContract builds the test host, writes traffic it recorded by hand and
// returns the host's path and a work directory holding traffic.kavach and
// SPEC.md.
func storeContract(t *testing.T) (host, work string) {
	t.Helper()
	work = t.TempDir()
	host = filepath.Join(work, "storehost")
	if out, err := exec.Command("go", "build", "-o", host, "./testdata/storehost").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	recs := []journal.Record{{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}}}
	seq := uint64(1)
	for _, s := range [][2]any{
		{[]string{"SET", "greeting", "hello"}, "OK"}, {[]string{"SET", "n", "41"}, "OK"},
		{[]string{"GET", "missing"}, "nil"}, {[]string{"INCR", "n"}, "ERR unknown command"},
		{[]string{"GET", "n"}, "41"},
	} {
		b, _ := json.Marshal(map[string]any{"argv": s[0]})
		recs = append(recs,
			journal.Record{Seq: seq, Type: journal.TypeInput, Source: "test", Data: b},
			journal.Record{Seq: seq + 1, Type: journal.TypeOutput, Sink: "reply", Data: []byte(s[1].(string))})
		seq += 2
	}
	meta := journal.Meta{Service: "store", Compression: journal.CompressionNone, Start: journal.StartGenesis}
	if err := journal.WriteFile(filepath.Join(work, "traffic.kavach"), meta, recs); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(work, "SPEC.md"), []byte("Add INCR.\n"), 0o644)
	return host, work
}

func TestContractCLI(t *testing.T) {
	host, work := storeContract(t)
	dir := filepath.Join(work, "contract")
	code, out, errs := runCLI(t, "contract", "init", "--dir", dir, "--spec", filepath.Join(work, "SPEC.md"),
		"--traffic", filepath.Join(work, "traffic.kavach"), "--feature-match", `$.argv[0]=="INCR"`, "--feature-steps", "9",
		"--invariant", "counter-holds-integer")
	if code != exitPass {
		t.Fatalf("init: exit %d\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, "2 feature steps") {
		t.Errorf("init output:\n%s", out)
	}

	check := func(build string) (int, map[string]any) {
		t.Helper()
		code, out, errs := runCLI(t, "contract", "check", "--dir", dir, "--old", host+" base", "--new", host+" "+build, "--json")
		var r map[string]any
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("%s: %v\n%s%s", build, err, out, errs)
		}
		return code, r
	}
	for build, want := range map[string]string{"base": "unreached@7", "regressing": "regression@5", "sloppy": "variant_failed(", "good": "unapproved"} {
		code, r := check(build)
		if v := r["verdict"].(string); !strings.HasPrefix(v, want) || code != exitFail {
			t.Errorf("%s: exit %d, verdict %s, want %s", build, code, v, want)
		}
	}

	// --save-replays keeps each build's replay of the traffic, every step of
	// it, with the feature steps' changed outputs.
	saved := filepath.Join(work, "replays")
	if code, out, errs := runCLI(t, "contract", "check", "--dir", dir, "--old", host+" base", "--new", host+" good", "--save-replays", saved); code != exitFail {
		t.Fatalf("check --save-replays: exit %d\n%s%s", code, out, errs)
	}
	for name, changed := range map[string]bool{"replay-old.json": false, "replay-new.json": true} {
		b, err := os.ReadFile(filepath.Join(saved, name))
		if err != nil {
			t.Fatal(err)
		}
		var rep struct {
			Fixture string
			Verdict string
			Result  replay.Result
		}
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rep.Fixture != filepath.Join(dir, "traffic.kavach") || rep.Verdict != "ok" || len(rep.Result.Steps) == 0 || (len(rep.Result.Changed) > 0) != changed {
			t.Errorf("%s: fixture %s, verdict %s, %d steps, %d changed", name, rep.Fixture, rep.Verdict, len(rep.Result.Steps), len(rep.Result.Changed))
		}
	}

	// Without --yes, approval needs a person at a terminal: with stdin not a
	// terminal (or /dev/null, which reads as an empty answer) nothing is locked.
	if code, _, errs = runCLI(t, "contract", "approve", "--dir", dir); code == exitPass {
		t.Errorf("approve without a person: exit %d %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(dir, "lock.json")); err == nil {
		t.Error("approve without a person wrote a lock")
	}
	if code, out, errs = runCLI(t, "contract", "approve", "--dir", dir, "--yes"); code != exitPass {
		t.Fatalf("approve --yes: exit %d\n%s%s", code, out, errs)
	}
	code, r := check("good")
	if code != exitPass || r["verdict"] != "pass" {
		t.Errorf("good, approved: exit %d, %v", code, r["verdict"])
	}
	if code, out, _ = runCLI(t, "contract", "show", "--dir", dir); !strings.Contains(out, "approved (with --yes, not at a terminal)") {
		t.Errorf("show:\n%s", out)
	}
}

func buildLinkTestHosts(t *testing.T, work string) (producerBin, consumerBin string) {
	t.Helper()
	prodSrc := filepath.Join(work, "producer.go")
	consSrc := filepath.Join(work, "consumer.go")
	producerBin = filepath.Join(work, "producer-bin")
	consumerBin = filepath.Join(work, "consumer-bin")

	prodCode := `package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"os"
)

func writeMsg(v any) {
	b, _ := json.Marshal(v)
	os.Stdout.Write(append(b, '\n'))
}

func main() {
	if len(os.Args) != 3 || os.Args[2] != "kavach-host" {
		os.Exit(2)
	}
	mode := os.Args[1]
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var msg map[string]any
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		switch msg["t"] {
		case "hello", "reset":
			writeMsg(map[string]any{"t": "ready", "protocol": 1, "sdk": "test/0.1", "invariants": []string{}, "environment": map[string]any{}})
		case "step":
			raw, _ := base64.StdEncoding.DecodeString(msg["data"].(string))
			var req struct {
				InvoiceID   string ` + "`json:\"invoice_id\"`" + `
				AmountCents int64  ` + "`json:\"amount_cents\"`" + `
			}
			_ = json.Unmarshal(raw, &req)
			var payload []byte
			if mode == "v2-break" && req.InvoiceID == "inv-2" {
				payload, _ = json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": req.InvoiceID, "total_cents": req.AmountCents})
			} else {
				payload, _ = json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": req.InvoiceID, "amount_cents": req.AmountCents})
			}
			writeMsg(map[string]any{"t": "emit", "sink": "pg:exec", "data": base64.StdEncoding.EncodeToString([]byte("OK")), "scope": "local"})
			writeMsg(map[string]any{"t": "emit", "sink": "kafka:billing.events", "data": base64.StdEncoding.EncodeToString(payload), "scope": "remote"})
			writeMsg(map[string]any{"t": "done", "outcome": "ok"})
		case "end":
			writeMsg(map[string]any{"t": "ended", "invariants": []string{}})
			return
		}
	}
}
`
	consCode := `package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"os"
)

func writeMsg(v any) {
	b, _ := json.Marshal(v)
	os.Stdout.Write(append(b, '\n'))
}

func main() {
	if len(os.Args) != 2 || os.Args[1] != "kavach-host" {
		os.Exit(2)
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		var msg map[string]any
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		switch msg["t"] {
		case "hello", "reset":
			writeMsg(map[string]any{"t": "ready", "protocol": 1, "sdk": "test/0.1", "invariants": []string{}, "environment": map[string]any{}})
		case "step":
			raw, _ := base64.StdEncoding.DecodeString(msg["data"].(string))
			var evt struct {
				InvoiceID   string ` + "`json:\"invoice_id\"`" + `
				AmountCents *int64 ` + "`json:\"amount_cents\"`" + `
			}
			if err := json.Unmarshal(raw, &evt); err != nil {
				writeMsg(map[string]any{"t": "done", "outcome": "error", "message": "bad json: " + err.Error()})
				continue
			}
			if evt.AmountCents == nil {
				writeMsg(map[string]any{"t": "done", "outcome": "error", "message": "missing required field amount_cents"})
				continue
			}
			out, _ := json.Marshal(map[string]any{"invoice_id": evt.InvoiceID, "credited": *evt.AmountCents})
			writeMsg(map[string]any{"t": "emit", "sink": "ledger:credit", "data": base64.StdEncoding.EncodeToString(out), "scope": "remote"})
			writeMsg(map[string]any{"t": "done", "outcome": "ok"})
		case "end":
			writeMsg(map[string]any{"t": "ended", "invariants": []string{}})
			return
		}
	}
}
`
	if err := os.WriteFile(prodSrc, []byte(prodCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(consSrc, []byte(consCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", producerBin, prodSrc).CombinedOutput(); err != nil {
		t.Fatalf("build producer: %v\n%s", err, out)
	}
	if out, err := exec.Command("go", "build", "-o", consumerBin, consSrc).CombinedOutput(); err != nil {
		t.Fatalf("build consumer: %v\n%s", err, out)
	}
	return producerBin, consumerBin
}

func TestContractLinkCLI(t *testing.T) {
	work := t.TempDir()
	producerBin, consumerBin := buildLinkTestHosts(t, work)

	capPath := filepath.Join(work, "producer.kavach")
	in1, _ := json.Marshal(map[string]any{"invoice_id": "inv-1", "amount_cents": 1000})
	in2, _ := json.Marshal(map[string]any{"invoice_id": "inv-2", "amount_cents": 2000})
	out1, _ := json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": "inv-1", "amount_cents": 1000})
	out2, _ := json.Marshal(map[string]any{"event": "invoice.paid", "invoice_id": "inv-2", "amount_cents": 2000})
	recs := []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "http:POST /pay", Data: in1},
		{Seq: 2, Type: journal.TypeOutput, Sink: "kafka:billing.events", Data: out1},
		{Seq: 3, Type: journal.TypeInput, Source: "http:POST /pay", Data: in2},
		{Seq: 4, Type: journal.TypeOutput, Sink: "kafka:billing.events", Data: out2},
	}
	if err := journal.WriteFile(capPath, journal.Meta{
		Service: "billing-producer", Compression: journal.CompressionNone, Start: journal.StartGenesis,
	}, recs); err != nil {
		t.Fatal(err)
	}

	// Usage error when required flags are omitted.
	if code, _, _ := runCLI(t, "contract", "link", "--producer-capsule", capPath); code != exitUsage {
		t.Fatalf("missing flags exit %d, want %d", code, exitUsage)
	}

	// 1. Producer v1 passes against Consumer B and writes valid piped capsule.
	pipedPath := filepath.Join(work, "piped.kavach")
	code, out, errs := runCLI(t, "contract", "link",
		"--producer-capsule", capPath,
		"--producer-new", producerBin+" v1",
		"--producer-old", producerBin+" v1",
		"--consumer-bin", consumerBin,
		"--sink", "kafka:billing.events",
		"--consumer-source", "kafka:billing.events",
		"--out", pipedPath,
		"--json",
	)
	if code != exitPass {
		t.Fatalf("v1 contract link exit %d:\n%s\n%s", code, out, errs)
	}
	var rep1 map[string]any
	if err := json.Unmarshal([]byte(out), &rep1); err != nil {
		t.Fatalf("unmarshal v1 JSON: %v\n%s", err, out)
	}
	if rep1["verdict"] != "pass" || rep1["passed"] != true {
		t.Fatalf("v1 unexpected report: %v", rep1)
	}
	if int(rep1["matched_outputs"].(float64)) != 2 {
		t.Fatalf("v1 matched_outputs = %v, want 2", rep1["matched_outputs"])
	}
	pj, err := journal.ReadFile(pipedPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", pipedPath, err)
	}
	if len(pj.Records) != 3 {
		t.Fatalf("piped records count = %d, want 3", len(pj.Records))
	}

	// 2. Breaking v2 fails with cross_service_break@3.
	code, out, errs = runCLI(t, "contract", "link",
		"--producer-capsule", capPath,
		"--producer-new", producerBin+" v2-break",
		"--producer-old", producerBin+" v1",
		"--consumer-bin", consumerBin,
		"--sink", "kafka:*",
		"--json",
	)
	if code != exitFail {
		t.Fatalf("v2-break contract link exit %d, want %d:\n%s\n%s", code, exitFail, out, errs)
	}
	var rep2 map[string]any
	if err := json.Unmarshal([]byte(out), &rep2); err != nil {
		t.Fatalf("unmarshal v2 JSON: %v\n%s", err, out)
	}
	if rep2["verdict"] != "cross_service_break@3" || rep2["passed"] != false {
		t.Fatalf("v2 unexpected report: %v", rep2)
	}
	if !strings.Contains(rep2["detail"].(string), "amount_cents") {
		t.Fatalf("v2 detail missing consumer failure reason: %v", rep2["detail"])
	}

	// 3. Consumer invariants YAML also catches downstream violation.
	invPath := filepath.Join(work, "consumer-inv.yaml")
	if err := os.WriteFile(invPath, []byte("version: 1\ninvariants:\n  - name: credited_non_neg\n    kind: non_negative\n    sink: ledger:credit\n    field: $.credited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	negCap := filepath.Join(work, "neg.kavach")
	inNeg, _ := json.Marshal(map[string]any{"invoice_id": "inv-neg", "amount_cents": -10})
	if err := journal.WriteFile(negCap, journal.Meta{
		Service: "billing-producer", Compression: journal.CompressionNone, Start: journal.StartGenesis,
	}, []journal.Record{
		{Seq: 0, Type: journal.TypeEnvironment, Flags: journal.FlagCritical, Facts: []journal.Fact{}},
		{Seq: 1, Type: journal.TypeInput, Source: "http:POST /pay", Data: inNeg},
	}); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runCLI(t, "contract", "link",
		"--producer-capsule", negCap,
		"--producer-new", producerBin+" v1",
		"--consumer-bin", consumerBin,
		"--sink", "kafka:billing.events",
		"--consumer-invariants", invPath,
		"--json",
	)
	if code != exitFail {
		t.Fatalf("consumer invariants exit %d, want %d:\n%s\n%s", code, exitFail, out, errs)
	}
	var rep3 map[string]any
	if err := json.Unmarshal([]byte(out), &rep3); err != nil {
		t.Fatalf("unmarshal v3 JSON: %v\n%s", err, out)
	}
	if rep3["verdict"] != "cross_service_break@1" {
		t.Fatalf("v3 verdict = %v, want cross_service_break@1", rep3["verdict"])
	}
}
