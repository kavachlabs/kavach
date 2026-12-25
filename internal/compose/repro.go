package compose

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ExportNativeRepro generates a standalone, zero-Kavach executable `repro.sh`
// in outDir that reproduces finding using plain `docker compose` / `docker` /
// `curl` / workload and check scripts. Returns the path to `repro.sh`.
func ExportNativeRepro(outDir string, cfg *ComposeConfig, finding Finding) (string, error) {
	if cfg == nil {
		return "", errors.New("compose: nil ComposeConfig")
	}
	if outDir == "" {
		outDir = filepath.Join(DefaultFindingsDir, finding.ID)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", fmt.Errorf("compose: create repro dir: %w", err)
	}

	sched := finding.MinimalSchedule
	if sched.Seed == 0 && len(sched.Actions) == 0 {
		sched = finding.OriginalSchedule
	}

	composeFile := cfg.ComposeFile
	if composeFile == "" {
		composeFile = "compose.yaml"
	}
	project := cfg.ProjectName
	if project == "" {
		project = "kavach-repro"
	}

	svcMap := make(map[string]*ServiceTarget, len(cfg.Services))
	for i := range cfg.Services {
		svcMap[cfg.Services[i].Name] = &cfg.Services[i]
	}

	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Standalone Kavach Compose Repro Script (zero Kavach dependencies)\n")
	fmt.Fprintf(&b, "# Finding:  %s\n", finding.ID)
	fmt.Fprintf(&b, "# Schedule: %s\n", sched.String())
	if finding.Confirmed {
		fmt.Fprintf(&b, "# Confirmed: %d/%d runs failed\n", finding.ConfirmSuccesses, finding.ConfirmAttempts)
	}
	if len(finding.MinimalResult.Failures) > 0 {
		f := finding.MinimalResult.Failures[0]
		fmt.Fprintf(&b, "# Failure:  [%s] %s: %s\n", f.Kind, f.Name, f.Message)
	}
	b.WriteString("set -euo pipefail\n\n")
	fmt.Fprintf(&b, "COMPOSE_FILE=%q\n", composeFile)
	fmt.Fprintf(&b, "PROJECT_NAME=%q\n", project)
	b.WriteString("DC=\"docker compose -f $COMPOSE_FILE -p $PROJECT_NAME\"\n\n")
	b.WriteString("TMP_OUTCOMES=$(mktemp -d)\n")
	b.WriteString("export KAVACH_ACKED=\"$TMP_OUTCOMES/acked.txt\"\n")
	b.WriteString("export KAVACH_FAILED=\"$TMP_OUTCOMES/failed.txt\"\n")
	b.WriteString("export KAVACH_UNKNOWN=\"$TMP_OUTCOMES/unknown.txt\"\n")
	b.WriteString(": > \"$KAVACH_ACKED\"\n: > \"$KAVACH_FAILED\"\n: > \"$KAVACH_UNKNOWN\"\n\n")
	if cfg.Workload.Events != "" {
		if err := writeBatches(filepath.Join(outDir, "batches"), cfg, sched); err != nil {
			return "", err
		}
		b.WriteString("export KAVACH_BATCH_DIR=\"$(cd \"$(dirname \"$0\")\" && pwd)/batches\"\n")
	}
	batchSize, order := effectiveVariation(cfg, sched)
	fmt.Fprintf(&b, "export KAVACH_SEED=%d KAVACH_BATCH_SIZE=%d KAVACH_ORDER=%s\n\n", sched.Seed, batchSize, order)
	b.WriteString("cleanup() {\n  $DC down -v --remove-orphans >/dev/null 2>&1 || true\n  rm -rf \"$TMP_OUTCOMES\"\n}\ntrap cleanup EXIT\n\n")
	b.WriteString("echo \"==> Starting compose stack\"\n")
	b.WriteString("$DC up -d --wait --remove-orphans\n\n")

	totalSteps := computeTotalSteps(cfg, sched)
	serialScripts, parallelScripts, _ := discoverWorkloadScripts(resolveComposePath(cfg.BaseDir, cfg.Workload.Dir))
	checks, _ := discoverChecks(resolveComposePath(cfg.BaseDir, cfg.Checks.Dir))

	if len(parallelScripts) > 0 {
		b.WriteString("echo \"==> Launching parallel workload scripts\"\n")
		b.WriteString("WL_PIDS=()\n")
		for _, sc := range parallelScripts {
			fmt.Fprintf(&b, "%q &\nWL_PIDS+=($!)\n", sc)
		}
		b.WriteByte('\n')
	}

	type pendingRec struct {
		act    FaultAction
		atStep int
	}
	var recs []pendingRec

	requests := orderedRequests(cfg, sched)
	b.WriteString("echo \"==> Replaying fault schedule\"\n")
	for step := 1; step <= totalSteps; step++ {
		fmt.Fprintf(&b, "# --- Step %d ---\n", step)
		for _, r := range recs {
			if r.atStep != step {
				continue
			}
			switch r.act.Kind {
			case KindKill, KindTerm:
				fmt.Fprintf(&b, "$DC start %s\n", shellQuote(r.act.Service))
			case KindPartition:
				netName := firstServiceNetworkStr(svcMap[r.act.Service], project)
				fmt.Fprintf(&b, "CID=$($DC ps -q %s | head -n1)\ndocker network connect %s \"$CID\"\n", shellQuote(r.act.Service), shellQuote(netName))
			}
		}
		for _, act := range sched.Actions {
			if act.Step != step {
				continue
			}
			switch act.Kind {
			case KindKill, KindTerm:
				sig := "SIGKILL"
				if act.Kind == KindTerm {
					sig = "SIGTERM"
				}
				fmt.Fprintf(&b, "$DC kill -s %s %s\n", sig, shellQuote(act.Service))
				if act.RecoverAfter > 0 {
					recs = append(recs, pendingRec{act: act, atStep: step + act.RecoverAfter})
				}
			case KindPause:
				fmt.Fprintf(&b, "$DC pause %s\nsleep %.3f\n$DC unpause %s\n",
					shellQuote(act.Service), act.Duration.Seconds(), shellQuote(act.Service))
			case KindPartition:
				netName := firstServiceNetworkStr(svcMap[act.Service], project)
				fmt.Fprintf(&b, "CID=$($DC ps -q %s | head -n1)\ndocker network disconnect -f %s \"$CID\"\n",
					shellQuote(act.Service), shellQuote(netName))
				if act.EndStep > 0 {
					recs = append(recs, pendingRec{act: act, atStep: act.EndStep})
				}
			case KindCorrupt:
				target := resolveCorruptPath(svcMap[act.Service], act.Target)
				if target == "" {
					target = "/var/lib/data"
				}
				shCmd, err := containerCorruptShellCmd(target, act.CorruptMode)
				if err != nil {
					shCmd, _ = containerCorruptShellCmd(target, CorruptFlip)
				}
				fmt.Fprintf(&b, "# Corrupt %s (%s) on %s\n", target, act.CorruptMode, act.Service)
				fmt.Fprintf(&b, "$DC exec -T %s sh -c %s\n", shellQuote(act.Service), shellQuote(shCmd))
			case KindProxy:
				fmt.Fprintf(&b, "# Proxy fault at step %d: %s:%s (emulate via reverse proxy or tc/netem)\n",
					step, act.Service, act.ProxyFault)
			}
		}
		if step <= len(requests) {
			st := requests[step-1]
			target := cfg.Workload.HTTPTarget
			if target == "" {
				target = "http://127.0.0.1:8080"
			}
			urlStr := strings.TrimRight(target, "/") + "/" + strings.TrimLeft(st.Path, "/")
			method := st.Method
			if method == "" {
				method = "GET"
			}
			if st.Body != "" {
				fmt.Fprintf(&b, "curl -sS -X %s %s -d %s >/dev/null || true\n", method, shellQuote(urlStr), shellQuote(st.Body))
			} else {
				fmt.Fprintf(&b, "curl -sS -X %s %s >/dev/null || true\n", method, shellQuote(urlStr))
			}
		} else {
			b.WriteString("sleep 0.1\n")
		}
	}

	if len(serialScripts) > 0 {
		b.WriteString("\necho \"==> Running serial workload scripts\"\n")
		for _, sc := range serialScripts {
			fmt.Fprintf(&b, "%q\n", sc)
		}
	}
	if len(parallelScripts) > 0 {
		b.WriteString("\nfor pid in \"${WL_PIDS[@]}\"; do wait \"$pid\"; done\n")
	}

	b.WriteString("\necho \"==> Running verification checks\"\n")
	b.WriteString("FAILED=0\n")
	for _, chk := range checks {
		switch chk.Kind {
		case "final":
			fmt.Fprintf(&b, "%q || FAILED=1\n", chk.Path)
		case "eventually":
			fmt.Fprintf(&b, "DEADLINE=$((SECONDS + %d))\nuntil %q; do\n  if [ $SECONDS -ge $DEADLINE ]; then FAILED=1; break; fi\n  sleep 1\ndone\n",
				int(chk.Within.Seconds()), chk.Path)
		case "sql":
			sqlBytes, _ := os.ReadFile(chk.Path)
			sqlSvc := cfg.Checks.SQLService
			if sqlSvc == "" {
				sqlSvc = "db"
			}
			fmt.Fprintf(&b, "OUT=$($DC exec -T %s psql -U postgres -Atq -c %s)\nif [ -n \"$OUT\" ]; then echo \"SQL violation in %s: $OUT\"; FAILED=1; fi\n",
				shellQuote(sqlSvc), shellQuote(strings.TrimSpace(string(sqlBytes))), chk.Name)
		}
	}

	b.WriteString("\necho \"==> Scanning container logs for panics/fatals\"\n")
	for _, svc := range cfg.Services {
		fmt.Fprintf(&b, "if $DC logs --no-color --tail 200 %s | grep -qE 'panic:|fatal error:|OOMKilled|Segmentation fault'; then\n  echo \"Fatal log detected in %s\"\n  FAILED=1\nfi\n",
			shellQuote(svc.Name), svc.Name)
	}
	b.WriteString("\nexit $FAILED\n")

	outPath := filepath.Join(outDir, "repro.sh")
	if err := os.WriteFile(outPath, []byte(b.String()), 0o755); err != nil {
		return "", fmt.Errorf("compose: write repro.sh: %w", err)
	}
	return outPath, nil
}

func firstServiceNetworkStr(svc *ServiceTarget, project string) string {
	if netName := firstServiceNetwork(svc); netName != "" {
		return netName
	}
	if project != "" {
		return project + "_default"
	}
	return "default"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}
