package astfe_test

import (
	"testing"
	"testing/fstest"

	"github.com/kavachlabs/kavach/internal/astfe"
)

func TestCrossHopSchrodingerSeamsGoAndTS(t *testing.T) {
	fsys := fstest.MapFS{
		"checkout/handler.go": &fstest.MapFile{Data: []byte(`package checkout

import "acme/stripe"

func HandleCheckout(db any, kafkaProducer any) error {
	tx, _ := db.BeginTx()
	tx.Exec("INSERT INTO orders VALUES (1)")
	stripe.ChargeCard()
	tx.Commit()
	kafkaProducer.Produce("orders")
	return nil
}
`)},
		"stripe/client.go": &fstest.MapFile{Data: []byte(`package stripe

import "net/http"

func ChargeCard() error {
	_, err := http.Post("https://api.stripe.com/v1/charges")
	return err
}
`)},
		"ts/billing.ts": &fstest.MapFile{Data: []byte(`export async function processPayment(prisma: any, producer: any, ev: any) {
  await prisma.$transaction(async (tx: any) => {
    await tx.create({ data: ev });
    await fetch("https://api.stripe.com/v1/charges", { method: "POST" });
  });
  await producer.send({ topic: "payments", messages: [] });
}
`)},
	}

	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS seams: %v", err)
	}
	var gotBeforeCommit, gotMultiSink, gotTSSeam bool
	for _, ft := range g.FaultTargets {
		if ft.File == "checkout/handler.go" && ft.SeamKind == "outbound_before_tx_commit" && ft.Gateway == "http" {
			gotBeforeCommit = true
		}
		if ft.File == "checkout/handler.go" && ft.SeamKind == "multi_sink_outside_tx" && ft.Gateway == "kafka" {
			gotMultiSink = true
		}
		if ft.File == "ts/billing.ts" && ft.SeamKind == "outbound_before_tx_commit" && ft.Gateway == "http" {
			gotTSSeam = true
		}
	}
	if !gotBeforeCommit {
		t.Errorf("expected cross-hop outbound_before_tx_commit seam in checkout/handler.go, got %+v", g.FaultTargets)
	}
	if !gotMultiSink {
		t.Errorf("expected multi_sink_outside_tx seam in checkout/handler.go, got %+v", g.FaultTargets)
	}
	if !gotTSSeam {
		t.Errorf("expected TS outbound_before_tx_commit seam in ts/billing.ts, got %+v", g.FaultTargets)
	}
}

func TestReverseBFSBlastRadiusAndEditedBranches(t *testing.T) {
	fsys := fstest.MapFS{
		"utils/time.go": &fstest.MapFile{Data: []byte(`package utils

func CheckDeadline(now, deadline int, grace bool) bool {
	if now > deadline {
		return true
	} else if grace {
		return false
	}
	return false
}
`)},
		"expiry/service.go": &fstest.MapFile{Data: []byte(`package expiry

import "acme/utils"

func ValidateEvent(now, dl int) bool {
	return utils.CheckDeadline(now, dl, false)
}
`)},
		"routes/events.go": &fstest.MapFile{Data: []byte(`package routes

import "acme/expiry"

func Register(mux any) {
	mux.POST("/v1/events", HandleEvent)
}

func HandleEvent() bool {
	return expiry.ValidateEvent(10, 5)
}
`)},
	}

	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS: %v", err)
	}

	unified := []byte(`diff --git a/utils/time.go b/utils/time.go
--- a/utils/time.go
+++ b/utils/time.go
@@ -6,2 +6,2 @@
+	} else if grace {
+		return false
`)
	hunks := astfe.ParseUnifiedDiff(unified)
	if len(hunks) != 1 || hunks[0].File != "utils/time.go" || hunks[0].StartLine != 6 || hunks[0].EndLine != 7 {
		t.Fatalf("unexpected parsed hunks: %+v", hunks)
	}

	rep := astfe.ComputeAffected(g, hunks)
	if len(rep.EditedBranches) == 0 {
		t.Fatalf("expected edited AST branches overlapping utils/time.go:6-7, got none")
	}
	foundEP := false
	for _, ep := range rep.AffectedEntrypoints {
		if ep.Source == "http:POST /v1/events" {
			foundEP = true
			break
		}
	}
	if !foundEP {
		t.Errorf("expected reverse BFS to reach http:POST /v1/events, got entrypoints=%+v symbols=%+v", rep.AffectedEntrypoints, rep.AffectedSymbols)
	}
}
