package astfe_test

import (
	"testing"
	"testing/fstest"

	"github.com/kavachlabs/kavach/internal/astfe"
)

func TestGoVocabExtractionWarehouseAndOrders(t *testing.T) {
	fsys := fstest.MapFS{
		"bugs.go": &fstest.MapFile{
			Data: []byte(`package bench

func (s *inventory) Handle() error {
	var ev struct {
		ID, Op, WH, SKU string
		Qty             int
	}
	if s.stock[ev.WH] == nil && ev.Op == "restock" {
		s.stock[ev.WH] = map[string]int{}
	}
	switch ev.Op {
	case "restock", "return":
		s.stock[ev.WH][ev.SKU] += ev.Qty
	case "ship":
		s.stock[ev.WH][ev.SKU] -= ev.Qty
	}
	return nil
}

func (o *orders) Handle() error {
	var ev struct {
		ID     string
		Items  []string
		Coupon string
	}
	if len(ev.Items) == 0 && ev.Coupon == "" {
		return nil
	}
	return nil
}
`),
		},
	}

	v, err := astfe.ExtractVocabFromFS(fsys, astfe.BuildOptions{})
	if err != nil {
		t.Fatalf("ExtractVocabFromFS: %v", err)
	}
	ops := v.Fields["op"]
	got := map[string]bool{}
	for _, r := range ops {
		got[string(r)] = true
	}
	for _, want := range []string{`"restock"`, `"return"`, `"ship"`} {
		if !got[want] {
			t.Errorf("missing %s in vocab[op], got %v", want, ops)
		}
	}
	if _, ok := v.OptionalFields["coupon"]; !ok {
		t.Errorf("expected optional field 'coupon' from presence check, got %v", v.OptionalFields)
	}
}
