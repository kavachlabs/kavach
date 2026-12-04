package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/kavachlabs/kavach/internal/proxy"
)

type proxyListenInfo struct {
	Status    string `json:"status"`
	Service   string `json:"service"`
	PGAddr    string `json:"pg_addr,omitempty"`
	PGUDS     string `json:"pg_uds,omitempty"`
	RedisAddr string `json:"redis_addr,omitempty"`
	RedisUDS  string `json:"redis_uds,omitempty"`
	HTTPAddr  string `json:"http_addr,omitempty"`
	RingPath  string `json:"ring_path,omitempty"`
	OutPath   string `json:"out_path,omitempty"`
}

type proxyStopSummary struct {
	Status   string      `json:"status"`
	Service  string      `json:"service"`
	Stats    proxy.Stats `json:"stats"`
	Capsules []string    `json:"capsules,omitempty"`
}

func cmdProxy(u ui, args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return cmdProxyWithContext(ctx, u, args, stdout, stderr, nil)
}

func cmdProxyWithContext(ctx context.Context, u ui, args []string, stdout, stderr io.Writer, onReady func(*proxy.Proxy)) int {
	fs := newFlags("proxy", stderr)
	service := fs.String("service", "proxy", "service name recorded in KVRING02 and .kavach capsules")
	pgListen := fs.String("pg-listen", "", "Postgres v3 TCP listen address (e.g. 127.0.0.1:5432)")
	pgUDS := fs.String("pg-uds", "", "Postgres v3 Unix domain socket path or directory (.s.PGSQL.<port>)")
	pgUDSPort := fs.Int("pg-uds-port", 5432, "Postgres UDS .s.PGSQL.<port> suffix when --pg-uds is a directory")
	pgTarget := fs.String("pg-target", "", "upstream Postgres target (host:port, postgres://..., or unix:///...)")
	pgSSLPass := fs.Bool("pg-ssl-passthrough", false, "pass through Postgres SSLRequest instead of declining cleanly with 'N'")

	redisListen := fs.String("redis-listen", "", "Redis RESP2/3 TCP listen address (e.g. 127.0.0.1:6379)")
	redisUDS := fs.String("redis-uds", "", "Redis Unix domain socket path")
	redisTarget := fs.String("redis-target", "", "upstream Redis target (host:port, redis://..., or unix:///...)")

	httpListen := fs.String("http-listen", "", "HTTP/1.1 TCP listen address (e.g. 127.0.0.1:8080)")
	httpTarget := fs.String("http-target", "", "upstream HTTP target (empty enables forward HTTP_PROXY mode)")

	ringPath := fs.String("ring-path", "", "KVRING02 shared-memory ring file path")
	ringSize := fs.Uint64("ring-size", proxy.DefaultRingCapacity, "KVRING02 ring capacity in bytes (power of two >= 65536)")
	outPath := fs.String("out", "", "optional .kavach capsule output file or directory")

	faultPG := fs.String("fault-pg-sqlstate", "", "inject Postgres SQLSTATE error(s) (e.g. 40001 or 40001|25006)")
	faultRedis := fs.String("fault-redis", "", "inject Redis error(s) (e.g. LOADING or LOADING|READONLY)")
	faultDrop := fs.Bool("fault-drop", false, "drop connection on intercepted requests")
	faultAfter := fs.Int("fault-after", 0, "allow N normal operations before fault injection triggers")
	faultCount := fs.Int("fault-count", 0, "maximum number of faults to inject (0 = unlimited)")
	asJSON := fs.Bool("json", false, "print proxy status and summary as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return exitUsage
	}
	if len(pos) > 0 {
		fmt.Fprintf(stderr, "kavach proxy: unexpected positional argument %q\n", pos[0])
		return exitUsage
	}

	p, err := proxy.Start(proxy.Config{
		Service:          *service,
		PGListen:         *pgListen,
		PGUDS:            *pgUDS,
		PGUDSPort:        *pgUDSPort,
		PGTarget:         *pgTarget,
		PGSSLPassThrough: *pgSSLPass,
		RedisListen:      *redisListen,
		RedisUDS:         *redisUDS,
		RedisTarget:      *redisTarget,
		HTTPListen:       *httpListen,
		HTTPTarget:       *httpTarget,
		RingPath:         *ringPath,
		RingSize:         *ringSize,
		OutPath:          *outPath,
		FaultPGSQLState:  *faultPG,
		FaultRedis:       *faultRedis,
		FaultDrop:        *faultDrop,
		FaultAfter:       *faultAfter,
		FaultCount:       *faultCount,
	})
	if err != nil {
		fmt.Fprintf(stderr, "kavach proxy: %v\n", err)
		if *pgListen == "" && *pgUDS == "" && *redisListen == "" && *redisUDS == "" && *httpListen == "" {
			return exitUsage
		}
		return exitError
	}

	info := proxyListenInfo{
		Status:    "listening",
		Service:   *service,
		PGAddr:    p.PGAddr(),
		PGUDS:     p.PGUDSPath(),
		RedisAddr: p.RedisAddr(),
		RedisUDS:  p.RedisUDSPath(),
		HTTPAddr:  p.HTTPAddr(),
		RingPath:  *ringPath,
		OutPath:   *outPath,
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		_ = enc.Encode(info)
	} else {
		u.printBanner(stdout)
		u.header(stdout, "KAVACH WIRE PROXY")
		fmt.Fprintf(stdout, "%s%s\n", u.label("service", 12), *service)
		if info.PGAddr != "" {
			fmt.Fprintf(stdout, "%s%s -> %s\n", u.label("pg-tcp", 12), info.PGAddr, *pgTarget)
		}
		if info.PGUDS != "" {
			fmt.Fprintf(stdout, "%s%s -> %s\n", u.label("pg-uds", 12), info.PGUDS, *pgTarget)
		}
		if info.RedisAddr != "" {
			fmt.Fprintf(stdout, "%s%s -> %s\n", u.label("redis-tcp", 12), info.RedisAddr, *redisTarget)
		}
		if info.RedisUDS != "" {
			fmt.Fprintf(stdout, "%s%s -> %s\n", u.label("redis-uds", 12), info.RedisUDS, *redisTarget)
		}
		if info.HTTPAddr != "" {
			target := *httpTarget
			if target == "" {
				target = "(forward HTTP_PROXY)"
			}
			fmt.Fprintf(stdout, "%s%s -> %s\n", u.label("http", 12), info.HTTPAddr, target)
		}
		if *ringPath != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("ring", 12), *ringPath)
		}
		if *outPath != "" {
			fmt.Fprintf(stdout, "%s%s\n", u.label("out", 12), *outPath)
		}
	}

	if onReady != nil {
		onReady(p)
	}

	<-ctx.Done()

	if cerr := p.Close(); cerr != nil {
		fmt.Fprintf(stderr, "kavach proxy: close: %v\n", cerr)
		return exitError
	}

	summary := proxyStopSummary{
		Status:   "stopped",
		Service:  *service,
		Stats:    p.Stats(),
		Capsules: p.Capsules(),
	}
	if *asJSON {
		return writeJSON(stdout, stderr, summary)
	}

	fmt.Fprintf(stdout, "\n%s%d steps · %d records · %d faults\n",
		u.label("summary", 12), summary.Stats.Steps, summary.Stats.Records, summary.Stats.FaultsInjected)
	for _, c := range summary.Capsules {
		fmt.Fprintf(stdout, "%s%s\n", u.label("capsule", 12), u.paint(c, ansiGreen))
	}
	return exitPass
}
