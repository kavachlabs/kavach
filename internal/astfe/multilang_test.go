package astfe_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kavachlabs/kavach/internal/astfe"
	kmapcore "github.com/kavachlabs/kavach/internal/kmap/core"
)

func TestMultiHopGoStructuralInterfaceDispatch(t *testing.T) {
	fsys := fstest.MapFS{
		"handler/order.go": &fstest.MapFile{Data: []byte(`package handler

import "acme/svc"

func PostOrder(s *svc.OrderService) error {
	return s.CreateOrder()
}
`)},
		"svc/service.go": &fstest.MapFile{Data: []byte(`package svc

type Store interface {
	InsertOrder() error
}

type OrderService struct {
	store Store
}

func (s *OrderService) CreateOrder() error {
	return s.store.InsertOrder()
}
`)},
		"repo/pg.go": &fstest.MapFile{Data: []byte(`package repo

type PGStore struct{ db any }

func (p *PGStore) InsertOrder() error {
	tx, _ := p.db.BeginTx()
	tx.Exec("INSERT INTO orders VALUES (1)")
	tx.Commit()
	return nil
}
`)},
	}

	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS: %v", err)
	}
	if g.Stats.EdgesInferred == 0 {
		t.Fatalf("expected INFERRED Go interface dispatch edge, got stats=%+v edges=%+v", g.Stats, g.Edges)
	}
	// Verify PostOrder inherited WritesDB across 3 files + Go structural interface!
	he := g.HandlerEffects["handler/order.go::PostOrder"]
	if he == nil || !he.WritesDB {
		t.Fatalf("expected PostOrder to inherit WritesDB across 3 files + Go interface, got %+v", he)
	}
	if he.MaxHopDepth < 2 {
		t.Errorf("expected multi-hop depth >= 2, got %d", he.MaxHopDepth)
	}
}

func TestMultiHopTypeScriptBarrelInterfaceAndVocab(t *testing.T) {
	fsys := fstest.MapFS{
		"routes/order.ts": &fstest.MapFile{Data: []byte(`import { applyOrder } from '../svc';

export function handleOrder(app: any, ev: any) {
  app.post('/v1/orders', handleOrder);
  switch (ev.op) {
    case "restock":
    case "return":
      return applyOrder(ev);
  }
}
`)},
		"svc/index.ts": &fstest.MapFile{Data: []byte(`export * from './orderService';
`)},
		"svc/orderService.ts": &fstest.MapFile{Data: []byte(`import { PgRepo } from '../repo/pgRepo';

export type OrderStatus = "pending" | "paid" | "refunded";
export const OpSchema = z.object({ action: z.enum(["capture", "void"]) });

export interface OrderInput {
  id: string;
  coupon?: string;
}

export function applyOrder(ev: OrderInput) {
  const repo = new PgRepo();
  return repo.saveOrder(ev);
}
`)},
		"repo/pgRepo.ts": &fstest.MapFile{Data: []byte(`export interface IRepo {
  saveOrder(ev: any): Promise<void>;
}

export class PgRepo implements IRepo {
  async saveOrder(ev: any) {
    await prisma.$transaction(async (tx: any) => {
      await tx.create({ data: ev });
    });
  }
}
`)},
	}

	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS TS: %v", err)
	}
	he := g.HandlerEffects["routes/order.ts::handleOrder"]
	if he == nil || !he.WritesDB || !he.HasTx {
		t.Fatalf("expected handleOrder to inherit WritesDB+HasTx across barrel export & class method, got %+v", he)
	}
	// Check vocabulary from TS switch + union + Zod
	for field, want := range map[string]string{
		"op":           `"return"`,
		"order_status": `"refunded"`,
		"action":       `"void"`,
	} {
		found := false
		for _, r := range g.Vocab.Fields[field] {
			if string(r) == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing TS vocab %s=%s (got %v)", field, want, g.Vocab.Fields[field])
		}
	}

	// Verify kmapcore.AutoSpecFromFS wires multi-hop TS handler to gw_postgres + pg:exec!
	spec, err := kmapcore.AutoSpecFromFS(fsys, kmapcore.AutoOptions{Service: "ts-shop", ASTGraph: g})
	if err != nil {
		t.Fatalf("AutoSpecFromFS TS: %v", err)
	}
	hasPGWrite := false
	for _, e := range spec.Edges {
		if e.To == "gw_postgres" && e.Kind == "writes" {
			hasPGWrite = true
			break
		}
	}
	if !hasPGWrite {
		t.Errorf("expected kmap Spec to contain multi-hop writes edge to gw_postgres, edges=%+v", spec.Edges)
	}
}

func TestAllTier1AndTier2LanguagesParseAndExtract(t *testing.T) {
	fsys := fstest.MapFS{
		"src/lib.rs": &fstest.MapFile{Data: []byte(`
pub enum PaymentOp { Charge, Refund }
pub trait Repo { fn persist(&self); }
pub struct PgRepo;
impl Repo for PgRepo {
    fn persist(&self) {
        let tx = pool.begin();
        tx.execute("INSERT INTO payments VALUES (1)");
        tx.commit();
    }
}
#[post("/v1/pay")]
pub fn handle_pay(repo: &PgRepo, op: &str) {
    match op {
        "charge" => repo.persist(),
        "refund" => repo.persist(),
        _ => {}
    }
}
`)},
		"app/orders.py": &fstest.MapFile{Data: []byte(`
from typing import Literal, Optional

status: Literal["open", "settled", "cancelled"]
coupon: Optional[str] = None

@app.post("/py/orders")
def create_order(session, ev):
    if ev.kind == "refund":
        pass
    with session.begin():
        session.execute("INSERT INTO orders VALUES (1)")
`)},
		"app/worker.rb": &fstest.MapFile{Data: []byte(`
class OrderWorker
  def process!(order)
    case order.state
    when "queued"
      ActiveRecord::Base.transaction do
        order.save!
      end
    when "retried"
      Sidekiq.perform_async(order.id)
    end
  end
end
`)},
		"schema/001.sql": &fstest.MapFile{Data: []byte(`
CREATE TYPE ledger_kind AS ENUM ('debit', 'credit', 'reversal');
CREATE TABLE orders (
    id BIGSERIAL PRIMARY KEY,
    tier TEXT CHECK (tier IN ('free', 'pro', 'enterprise'))
);
`)},
		"src/OrderController.java": &fstest.MapFile{Data: []byte(`
public enum OrderAction { CREATE, CANCEL }
public interface OrderStore { void saveOrder(String id); }
public class JpaOrderStore implements OrderStore {
    public void saveOrder(String id) {
        entityManager.persist(id);
    }
}
public class OrderController {
    @PostMapping("/java/orders")
    @Transactional
    public void submit(OrderStore orderStore, String id) {
        orderStore.saveOrder(id);
    }
}
`)},
		"src/Billing.kt": &fstest.MapFile{Data: []byte(`
enum class PlanTier { STARTER, SCALE }
class BillingHandler {
    fun charge(db: Db, op: String) {
        when (op) {
            "invoice" -> db.execute("INSERT INTO invoices VALUES (1)")
            "credit_note" -> db.execute("INSERT INTO invoices VALUES (-1)")
        }
    }
}
`)},
		"src/Checkout.cs": &fstest.MapFile{Data: []byte(`
public enum PaymentState { Authorized, Captured, Voided }
public interface IPaymentRepo { void Save(); }
public class PaymentRepo : IPaymentRepo {
    public void Save() { db.Execute("INSERT INTO pay VALUES (1)"); }
}
public class CheckoutController {
    [HttpPost("/cs/checkout")]
    public void Checkout(IPaymentRepo paymentRepo) {
        paymentRepo.Save();
    }
}
`)},
		"src/Invoice.php": &fstest.MapFile{Data: []byte(`<?php
enum InvoiceMode { case Draft; case Issued; }
class InvoiceService {
    public function emit($db, $mode) {
        switch ($mode) {
            case "draft": $db->execute("INSERT INTO inv VALUES (1)"); break;
            case "issued": $db->execute("INSERT INTO inv VALUES (2)"); break;
        }
    }
}
`)},
		"lib/ledger.ex": &fstest.MapFile{Data: []byte(`
defmodule Ledger.Handler do
  def apply_event(ev) do
    case ev.action do
      :deposit -> Repo.insert(ev)
      :withdraw -> Repo.insert(ev)
    end
  end
end
`)},
		"native/engine.cpp": &fstest.MapFile{Data: []byte(`
enum EngineMode { MODE_FAST, MODE_SAFE };
void apply_tx(Db* db) {
    db->begin();
    db->execute("INSERT INTO t VALUES (1)");
    db->commit();
}
`)},
		"proto/events.proto": &fstest.MapFile{Data: []byte(`
syntax = "proto3";
enum EventKind {
  EVENT_KIND_UNSPECIFIED = 0;
  EVENT_KIND_DEPOSIT = 1;
  EVENT_KIND_CHARGEBACK = 2;
}
service LedgerService {
  rpc PostEntry (EntryReq) returns (EntryResp);
}
`)},
	}

	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS multi-lang: %v", err)
	}
	wantLangs := []string{"rust", "python", "ruby", "sql", "java", "kotlin", "csharp", "php", "elixir", "cpp", "proto"}
	for _, l := range wantLangs {
		if g.Stats.ByLanguage[l] == 0 {
			t.Errorf("expected language %q to be parsed, stats=%+v", l, g.Stats.ByLanguage)
		}
	}
	// Verify cross-language vocab extraction (SQL, Proto, Python, Kotlin, Rust)
	wantVocab := map[string]string{
		"ledger_kind": `"reversal"`,
		"tier":        `"enterprise"`,
		"event_kind":  `"event_kind_chargeback"`,
		"status":      `"cancelled"`,
		"op":          `"credit_note"`,
	}
	for field, want := range wantVocab {
		found := false
		for _, r := range g.Vocab.Fields[field] {
			if string(r) == want {
				found = true
			}
		}
		if !found {
			t.Errorf("missing multi-lang vocab %s=%s (got %v)", field, want, g.Vocab.Fields[field])
		}
	}
	// Verify Java interface dispatch connected OrderController.submit -> JpaOrderStore.saveOrder (WritesDB)!
	if he := g.HandlerEffects["src/OrderController.java::OrderController.submit"]; he == nil || !he.WritesDB {
		t.Errorf("expected Java OrderController.submit to inherit WritesDB via OrderStore interface, got %+v", he)
	}
	// Verify C# interface dispatch connected CheckoutController.Checkout -> PaymentRepo.Save (WritesDB)!
	if he := g.HandlerEffects["src/Checkout.cs::CheckoutController.Checkout"]; he == nil || !he.WritesDB {
		t.Errorf("expected C# CheckoutController.Checkout to inherit WritesDB via IPaymentRepo interface, got %+v", he)
	}
}

func TestUntrustedInputSafetyLimits(t *testing.T) {
	minified := strings.Repeat("var a=1;", 800) // > 4096 chars on single line
	binary := []byte{0x00, 0x01, 0x02, 0x03, 'f', 'u', 'n', 'c'}
	fsys := fstest.MapFS{
		"dist/app.min.js": &fstest.MapFile{Data: []byte("function x(){}")},
		"bundle.js":       &fstest.MapFile{Data: []byte(minified)},
		"corrupt.ts":      &fstest.MapFile{Data: binary},
		"ok.ts":           &fstest.MapFile{Data: []byte(`export function clean() { return 1; }`)},
	}
	g, err := astfe.BuildFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("BuildFS safety: %v", err)
	}
	if g.Stats.FilesScanned != 1 || g.Stats.FilesSkipped < 2 {
		t.Fatalf("expected 1 scanned and >=2 skipped unsafe files, got stats=%+v", g.Stats)
	}
}
