package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/proxy"
	"github.com/kavachlabs/kavach/journal"
)

func TestProxyCommandUsage(t *testing.T) {
	code, _, errb := runCLI(t, "proxy")
	if code != exitUsage || !strings.Contains(errb, "required") {
		t.Fatalf("expected usage error when no listeners set, got code=%d err=%q", code, errb)
	}
	code, _, _ = runCLI(t, "proxy", "--bogus")
	if code != exitUsage {
		t.Fatalf("expected usage error on unknown flag, got %d", code)
	}
}

func TestProxyCommandEndToEndHTTPAndRedis(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"ok":true,"path":%q}`, r.URL.Path)
	}))
	defer upstream.Close()

	redLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redLn.Close()
	go func() {
		for {
			c, aerr := redLn.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					v, rerr := proxy.ReadRESPValue(br)
					if rerr != nil {
						return
					}
					if len(v.Elems) > 0 && strings.EqualFold(v.Elems[0].Str, "PING") {
						_, _ = conn.Write([]byte("+PONG\r\n"))
					} else {
						_, _ = conn.Write([]byte("+OK\r\n"))
					}
				}
			}(c)
		}
	}()

	dir := t.TempDir()
	ringPath := filepath.Join(dir, "cli.shm")
	outPath := filepath.Join(dir, "cli.kavach")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out, errb bytes.Buffer
	ready := make(chan *proxy.Proxy, 1)
	done := make(chan int, 1)

	go func() {
		done <- cmdProxyWithContext(ctx, newUI(&out, true), []string{
			"--service", "cli-proxy",
			"--http-listen", "127.0.0.1:0",
			"--http-target", upstream.URL,
			"--redis-listen", "127.0.0.1:0",
			"--redis-target", redLn.Addr().String(),
			"--ring-path", ringPath,
			"--ring-size", "65536",
			"--out", outPath,
			"--json",
		}, &out, &errb, func(p *proxy.Proxy) {
			ready <- p
		})
	}()

	p := <-ready

	resp, err := http.Get("http://" + p.HTTPAddr() + "/health")
	if err != nil {
		t.Fatalf("HTTP Get: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "/health") {
		t.Fatalf("unexpected HTTP response %d: %s", resp.StatusCode, body)
	}

	rc, err := net.Dial("tcp", p.RedisAddr())
	if err != nil {
		t.Fatalf("Redis Dial: %v", err)
	}
	_, _ = rc.Write([]byte("*1\r\n$4\r\nPING\r\n"))
	rv, err := proxy.ReadRESPValue(bufio.NewReader(rc))
	_ = rc.Close()
	if err != nil || rv.Type != '+' || rv.Str != "PONG" {
		t.Fatalf("unexpected Redis reply: %+v err=%v", rv, err)
	}

	cancel()
	code := <-done
	if code != exitPass {
		t.Fatalf("cmdProxy exit %d, stderr=%s", code, errb.String())
	}

	// Verify both JSON objects (listening + stopped) and .kavach capsule.
	dec := json.NewDecoder(strings.NewReader(out.String()))
	var listenObj, stopObj map[string]any
	if err := dec.Decode(&listenObj); err != nil || listenObj["status"] != "listening" {
		t.Fatalf("bad listen JSON: %v (%s)", err, out.String())
	}
	if err := dec.Decode(&stopObj); err != nil || stopObj["status"] != "stopped" {
		t.Fatalf("bad stop JSON: %v (%s)", err, out.String())
	}

	j, err := journal.ReadFile(outPath)
	if err != nil {
		t.Fatalf("journal.ReadFile: %v", err)
	}
	if j.Header.Meta.Service != "cli-proxy" || len(j.Records) < 5 {
		t.Fatalf("unexpected capsule: meta=%+v records=%d", j.Header.Meta, len(j.Records))
	}
}
