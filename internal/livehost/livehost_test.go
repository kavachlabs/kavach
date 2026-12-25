//go:build unix

package livehost

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "live.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

// The stack writes one more row each time it is looked at, up to three.
func TestStepWaitsForRowsToSettle(t *testing.T) {
	cfg, err := load(t, `
reset: "echo 3 > n"
sources: {"http": "echo 0 > n"}
observe:
  rows: 'n=$(cat n); if [ $n -lt 3 ]; then n=$((n+1)); echo $n > n; fi; i=0; while [ $i -lt $n ]; do i=$((i+1)); echo same; done; echo "last $n"'
settle: 50ms
`)
	if err != nil {
		t.Fatal(err)
	}
	s := NewStack(cfg)
	if err := s.Reset(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.seen = rows{count: map[string]int{"rows\x00same": 1}} // as if one of the equal rows was there before
	outs, rejected, err := s.Step(context.Background(), Input{Seq: "1", Source: "http"})
	if err != nil || rejected != "" {
		t.Fatal(rejected, err)
	}
	var got []string
	for _, o := range outs {
		got = append(got, string(o.Data))
	}
	if g := strings.Join(got, ","); g != "same,same,last 3" {
		t.Fatalf("got %s, want the two new equal rows and the last state", g)
	}
}

func TestStepThatNeverSettlesIsNotTheServicesFailure(t *testing.T) {
	cfg, err := load(t, "reset: 'true'\nsources: {http: 'true'}\nobserve: {rows: 'echo x >> n; wc -l < n'}\nsettle: 50ms\ntimeout: 400ms\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := NewStack(cfg).Reset(context.Background()); err == nil {
		t.Fatal("want an error")
	}
}

func TestRecordsReachTheCommandOnePerLine(t *testing.T) {
	poll := `[{"offset":1,"value_b64":"YQ=="},{"offset":2,"value_b64":"ewogICJiIjogMQp9"}]` // "a", and JSON over three lines
	for _, tc := range []struct {
		in   Input
		want string
	}{
		{Input{Source: "kafka-batch:usage", Data: []byte(poll)}, `a|{"b":1}`},
		{Input{Source: "http", Data: []byte(poll + "\n")}, poll},
	} {
		recs, err := recordsOf(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range recs {
			got = append(got, string(r))
		}
		if g := strings.Join(got, "|"); g != tc.want {
			t.Errorf("%s: got %s, want %s", tc.in.Source, g, tc.want)
		}
	}
	for _, bad := range []Input{{Source: "http", Data: []byte("two\nlines")}, {Source: "kafka-batch:usage", Data: []byte("{}")}} {
		if _, err := recordsOf(bad); err == nil {
			t.Errorf("%q was accepted", bad.Data)
		}
	}
}

func TestLoadRefusesIncompleteConfigs(t *testing.T) {
	const ok = "reset: r\nsources: {a: b}\nobserve: {c: d}\n"
	if _, err := load(t, ok); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"sources: {a: b}\nobserve: {c: d}\n",
		"reset: r\nobserve: {c: d}\n",
		"reset: r\nsources: {a: b}\n",
		"reset: r\nsources: {a: b}\nobserve: {c: ''}\n",
		ok + "settle: 9s\n",
		ok + "timeout: soon\n",
	} {
		if _, err := load(t, bad); err == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
	dir := t.TempDir()
	if _, err := Scaffold(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, DefaultConfig)); err != nil {
		t.Errorf("the template does not load: %v", err)
	}
}
