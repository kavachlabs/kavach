import fs from "node:fs";

export const KIND_AT_MOST_ONCE_EMIT = "at_most_once_emit";
export const KIND_ANTI_LOBOTOMY = "anti_lobotomy";
export const KIND_NON_NEGATIVE = "non_negative";
export const KIND_CONSERVATION = "conservation";
export const KIND_SOMETIMES = "sometimes";
export const KIND_EVENTUALLY = "eventually";
export const KIND_VALUE_KEEP = "value_keep";

export const INVARIANT_STATUS_HOLDS = "holds";
export const INVARIANT_STATUS_VACUOUS = "vacuous";
export const INVARIANT_STATUS_VIOLATED = "violated";
export const INVARIANT_STATUS_NOT_EXERCISED = "not_exercised";

export interface InvariantRule {
  name: string;
  kind: string;
  sink?: string;
  sinks?: string[];
  key?: string;
  field?: string;
  on_error_emit_count?: number;
  min_ratio_vs_baseline?: number;
  expr?: string;
  anchor?: string;
  target?: string;
  within_steps?: number;
  within_ms?: number;
  match?: string;
  once_set?: boolean;
  value?: string;
}

export interface InvariantsFile {
  service: string;
  invariants: InvariantRule[];
}

export interface InvariantOutput {
  sink: string;
  key?: string;
  data: Uint8Array;
}

export interface InvariantInput {
  source: string;
  position?: string;
  data: Uint8Array;
}

export interface StepSnapshot {
  seq: bigint;
  attempt: number;
  input?: InvariantInput;
  outputs: InvariantOutput[];
  baselineOutputs?: InvariantOutput[];
  err?: Error;
  panicked?: boolean;
  timeNanos?: bigint;
  hasClock?: boolean;
}

export interface Violation {
  name: string;
  kind: string;
  detail: string;
}

export interface InvariantStat {
  name: string;
  kind: string;
  cases: number;
  vacuous: boolean;
  status: string;
  detail?: string;
}

export type RuleStat = InvariantStat;

interface EventuallyAnchor {
  stepIdx: number;
  seq: bigint;
  timeNS: bigint;
  hasClock: boolean;
}

interface ValueKeepHop {
  seq: bigint;
  sink: string;
  present: boolean;
  value: string;
}

interface ValueKeepEntry {
  canonical: string;
  display: string;
  hops: ValueKeepHop[];
}

export function loadInvariantsFile(filePath: string): InvariantsFile {
  const data = fs.readFileSync(filePath, "utf8");
  return parseInvariantsYAML(data);
}

/**
 * Zero-dependency YAML subset parser for `.kavach/invariants.yaml`, matching
 * Go `sdk/kavach-go/invariants/yaml.go`: supports comments, quoted/unquoted
 * scalars, inline flow lists (`[a, b]`), and indented block sequences.
 */
export function parseInvariantsYAML(input: string | Uint8Array): InvariantsFile {
  const text = typeof input === "string" ? input : Buffer.from(input).toString("utf8");
  const lines = text.replace(/\r\n/g, "\n").split("\n");
  const out: InvariantsFile = { service: "", invariants: [] };

  let inInvariants = false;
  let inSinksList = false;
  let sinksIndent = 0;
  let cur: InvariantRule | null = null;

  const flushRule = () => {
    if (cur) {
      out.invariants.push(cur);
      cur = null;
    }
    inSinksList = false;
  };

  for (let i = 0; i < lines.length; i++) {
    const lineNo = i + 1;
    const line = stripYAMLComment(lines[i]);
    const trimmed = line.trim();
    if (!trimmed || trimmed === "---" || trimmed === "...") continue;
    const indent = countIndent(line);

    if (indent === 0) {
      inSinksList = false;
      if (trimmed.startsWith("invariants:")) {
        flushRule();
        inInvariants = true;
        const rest = trimmed.slice("invariants:".length).trim();
        if (rest === "[]") inInvariants = false;
        continue;
      }
      inInvariants = false;
      const kv = splitYAMLKV(trimmed);
      if (!kv) {
        throw new Error(`invariants.yaml:${lineNo}: expected key: value, got ${JSON.stringify(trimmed)}`);
      }
      if (kv.key === "service") {
        out.service = unquoteYAML(kv.val);
      }
      continue;
    }

    if (!inInvariants) continue;

    if (inSinksList && indent > sinksIndent && trimmed.startsWith("-")) {
      const item = trimmed.slice(1).trim();
      if (cur && item) {
        cur.sinks = cur.sinks ?? [];
        cur.sinks.push(unquoteYAML(item));
      }
      continue;
    }
    inSinksList = false;

    if (trimmed.startsWith("-") && (trimmed.length === 1 || trimmed[1] === " " || trimmed[1] === "\t")) {
      flushRule();
      cur = { name: "", kind: "" };
      const rest = trimmed.slice(1).trim();
      if (rest) {
        const st = applyRuleField(cur, rest, lineNo, indent);
        inSinksList = st.inSinks;
        sinksIndent = st.sinksIndent;
      }
      continue;
    }

    if (!cur) {
      throw new Error(`invariants.yaml:${lineNo}: unexpected field outside invariant entry: ${JSON.stringify(trimmed)}`);
    }
    const st = applyRuleField(cur, trimmed, lineNo, indent);
    inSinksList = st.inSinks;
    sinksIndent = st.sinksIndent;
  }
  flushRule();

  for (let i = 0; i < out.invariants.length; i++) {
    const r = out.invariants[i];
    if (!r.name) throw new Error(`invariants.yaml: invariant #${i + 1} missing required field "name"`);
    if (!r.kind) throw new Error(`invariants.yaml: invariant ${JSON.stringify(r.name)} missing required field "kind"`);
    if (r.within_steps !== undefined && r.within_steps < 0) {
      throw new Error(`invariants.yaml: invariant ${JSON.stringify(r.name)} within_steps must not be negative (${r.within_steps})`);
    }
    if (r.within_ms !== undefined && r.within_ms < 0) {
      throw new Error(`invariants.yaml: invariant ${JSON.stringify(r.name)} within_ms must not be negative (${r.within_ms})`);
    }
  }
  return out;
}

function applyRuleField(
  r: InvariantRule,
  text: string,
  lineNo: number,
  indent: number,
): { inSinks: boolean; sinksIndent: number } {
  const kv = splitYAMLKV(text);
  if (!kv) {
    throw new Error(`invariants.yaml:${lineNo}: expected key: value, got ${JSON.stringify(text)}`);
  }
  switch (kv.key) {
    case "name":
      r.name = unquoteYAML(kv.val);
      break;
    case "kind":
      r.kind = unquoteYAML(kv.val);
      break;
    case "sink":
      r.sink = unquoteYAML(kv.val);
      break;
    case "sinks": {
      const v = kv.val.trim();
      if (!v) {
        return { inSinks: true, sinksIndent: indent };
      }
      r.sinks = parseInlineList(v, lineNo);
      break;
    }
    case "key":
      r.key = unquoteYAML(kv.val);
      break;
    case "field":
      r.field = unquoteYAML(kv.val);
      break;
    case "expr":
      r.expr = unquoteYAML(kv.val);
      break;
    case "on_error_emit_count": {
      const raw = unquoteYAML(kv.val);
      const n = Number(raw);
      if (!Number.isInteger(n)) {
        throw new Error(`invariants.yaml:${lineNo}: invalid on_error_emit_count ${JSON.stringify(kv.val)}`);
      }
      r.on_error_emit_count = n;
      break;
    }
    case "min_ratio_vs_baseline": {
      const raw = unquoteYAML(kv.val);
      const f = Number(raw);
      if (!Number.isFinite(f)) {
        throw new Error(`invariants.yaml:${lineNo}: invalid min_ratio_vs_baseline ${JSON.stringify(kv.val)}`);
      }
      r.min_ratio_vs_baseline = f;
      break;
    }
    case "anchor":
      r.anchor = unquoteYAML(kv.val);
      break;
    case "target":
      r.target = unquoteYAML(kv.val);
      break;
    case "within_steps": {
      const raw = unquoteYAML(kv.val);
      const n = Number(raw);
      if (!Number.isInteger(n) || n < 0) {
        throw new Error(`invariants.yaml:${lineNo}: invalid within_steps ${JSON.stringify(kv.val)}`);
      }
      r.within_steps = n;
      break;
    }
    case "within_ms": {
      const raw = unquoteYAML(kv.val);
      const n = Number(raw);
      if (!Number.isInteger(n) || n < 0) {
        throw new Error(`invariants.yaml:${lineNo}: invalid within_ms ${JSON.stringify(kv.val)}`);
      }
      r.within_ms = n;
      break;
    }
    case "match":
      r.match = unquoteYAML(kv.val);
      break;
    case "once_set": {
      const raw = unquoteYAML(kv.val).trim().toLowerCase();
      if (raw === "true" || raw === "yes" || raw === "on" || raw === "1") {
        r.once_set = true;
      } else if (raw === "" || raw === "false" || raw === "no" || raw === "off" || raw === "0") {
        r.once_set = false;
      } else {
        throw new Error(`invariants.yaml:${lineNo}: invalid once_set ${JSON.stringify(kv.val)}`);
      }
      break;
    }
    case "value":
      r.value = unquoteYAML(kv.val);
      break;
  }
  return { inSinks: false, sinksIndent: 0 };
}

function parseInlineList(v: string, lineNo: number): string[] {
  if (!v.startsWith("[") || !v.endsWith("]")) {
    return [unquoteYAML(v)];
  }
  const inner = v.slice(1, -1).trim();
  if (!inner) return [];
  const out: string[] = [];
  let cur = "";
  let quote = "";
  for (let i = 0; i < inner.length; i++) {
    const c = inner[i];
    if (quote) {
      if (c === quote) {
        quote = "";
      } else if (c === "\\" && quote === '"' && i + 1 < inner.length) {
        i++;
        cur += inner[i];
      } else {
        cur += c;
      }
      continue;
    }
    if (c === "'" || c === '"') {
      quote = c;
      continue;
    }
    if (c === ",") {
      const item = cur.trim();
      if (item) out.push(item);
      cur = "";
      continue;
    }
    cur += c;
  }
  if (quote) {
    throw new Error(`invariants.yaml:${lineNo}: unterminated quote in ${JSON.stringify(v)}`);
  }
  const last = cur.trim();
  if (last) out.push(last);
  return out;
}

function splitYAMLKV(s: string): { key: string; val: string } | null {
  let quote = "";
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (c === quote) quote = "";
      continue;
    }
    if (c === "'" || c === '"') {
      quote = c;
      continue;
    }
    if (c === ":" && (i + 1 === s.length || s[i + 1] === " " || s[i + 1] === "\t")) {
      return { key: s.slice(0, i).trim(), val: s.slice(i + 1).trim() };
    }
  }
  return null;
}

function stripYAMLComment(line: string): string {
  let quote = "";
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote) {
      if (c === quote) quote = "";
      else if (c === "\\" && quote === '"' && i + 1 < line.length) i++;
      continue;
    }
    if (c === "'" || c === '"') {
      quote = c;
      continue;
    }
    if (c === "#" && (i === 0 || line[i - 1] === " " || line[i - 1] === "\t")) {
      return line.slice(0, i);
    }
  }
  return line;
}

function countIndent(line: string): number {
  let n = 0;
  for (let i = 0; i < line.length; i++) {
    if (line[i] === " ") n++;
    else if (line[i] === "\t") n += 2;
    else break;
  }
  return n;
}

function unquoteYAML(s: string): string {
  const t = s.trim();
  if (t.length >= 2) {
    if (t[0] === '"' && t[t.length - 1] === '"') {
      try {
        const parsed: unknown = JSON.parse(t);
        if (typeof parsed === "string") return parsed;
      } catch {
        // fall through
      }
      return t.slice(1, -1);
    }
    if (t[0] === "'" && t[t.length - 1] === "'") {
      return t.slice(1, -1);
    }
  }
  return t;
}

interface PathToken {
  kind: "field" | "index" | "wildcard";
  field?: string;
  index?: number;
}

function parsePathTokens(expr: string): PathToken[] {
  let s = expr.trim();
  if (s.startsWith("$")) s = s.slice(1);
  if (s.startsWith(".")) s = s.slice(1);
  if (!s) return [];
  const tokens: PathToken[] = [];
  for (let i = 0; i < s.length; ) {
    if (s[i] === ".") {
      i++;
      continue;
    }
    if (s[i] === "[") {
      const end = s.indexOf("]", i);
      if (end < 0) break;
      const inside = s.slice(i + 1, end).trim();
      if (inside === "*") {
        tokens.push({ kind: "wildcard" });
      } else if (/^-?\d+$/.test(inside)) {
        tokens.push({ kind: "index", index: Number(inside) });
      } else {
        tokens.push({ kind: "field", field: inside.replace(/^["']|["']$/g, "") });
      }
      i = end + 1;
      continue;
    }
    let j = i;
    while (j < s.length && s[j] !== "." && s[j] !== "[") j++;
    if (j > i) {
      const field = s.slice(i, j);
      if (field === "*") tokens.push({ kind: "wildcard" });
      else tokens.push({ kind: "field", field });
    }
    i = j;
  }
  return tokens;
}

/**
 * Extracts values addressed by a JSONPath expression (`$.transaction_id`, `transaction_id`,
 * `$.nested.amount`, `$.items[0].id`, `$.entries[*].delta`).
 */
export function extractJSONPath(data: Uint8Array, expr: string): { values: unknown[]; ok: boolean } {
  if (data.length === 0) return { values: [], ok: false };
  let root: unknown;
  try {
    root = JSON.parse(Buffer.from(data).toString("utf8"));
  } catch {
    return { values: [], ok: false };
  }
  const tokens = parsePathTokens(expr);
  if (tokens.length === 0) return { values: [root], ok: true };
  let cur: unknown[] = [root];
  for (const tok of tokens) {
    const next: unknown[] = [];
    for (const node of cur) {
      if (tok.kind === "field" && node && typeof node === "object" && !Array.isArray(node)) {
        const rec = node as Record<string, unknown>;
        if (tok.field !== undefined && Object.prototype.hasOwnProperty.call(rec, tok.field)) {
          next.push(rec[tok.field]);
        }
      } else if (tok.kind === "index" && Array.isArray(node) && tok.index !== undefined) {
        if (tok.index >= 0 && tok.index < node.length) {
          next.push(node[tok.index]);
        }
      } else if (tok.kind === "wildcard") {
        if (Array.isArray(node)) {
          next.push(...node);
        } else if (node && typeof node === "object") {
          next.push(...Object.values(node as Record<string, unknown>));
        }
      }
    }
    if (next.length === 0) return { values: [], ok: false };
    cur = next;
  }
  return { values: cur, ok: true };
}

export function extractJSONPathString(data: Uint8Array, expr: string): { value: string; ok: boolean } {
  const res = extractJSONPath(data, expr);
  if (!res.ok || res.values.length === 0) return { value: "", ok: false };
  const v = res.values[0];
  if (v === null || v === undefined) return { value: "", ok: false };
  if (typeof v === "string") return { value: v, ok: true };
  if (typeof v === "number" || typeof v === "boolean") return { value: String(v), ok: true };
  try {
    return { value: JSON.stringify(v), ok: true };
  } catch {
    return { value: String(v), ok: true };
  }
}

export function extractJSONPathNumbers(data: Uint8Array, expr: string): { values: number[]; ok: boolean } {
  const res = extractJSONPath(data, expr);
  if (!res.ok || res.values.length === 0) return { values: [], ok: false };
  const out: number[] = [];
  for (const v of res.values) {
    if (typeof v === "number" && Number.isFinite(v)) {
      out.push(v);
    } else if (typeof v === "string") {
      const f = Number(v.trim());
      if (v.trim() !== "" && Number.isFinite(f)) out.push(f);
    } else if (Array.isArray(v)) {
      for (const elem of v) {
        if (typeof elem === "number" && Number.isFinite(elem)) out.push(elem);
      }
    }
  }
  return out.length > 0 ? { values: out, ok: true } : { values: [], ok: false };
}

export function sinkMatches(outSink: string, ruleSink?: string): boolean {
  if (!ruleSink || ruleSink === "*") return true;
  if (outSink === ruleSink) return true;
  if (!ruleSink.includes(":")) {
    const idx = outSink.indexOf(":");
    if (idx >= 0 && outSink.slice(idx + 1) === ruleSink) return true;
  }
  return false;
}

function targetSinks(r: InvariantRule): string[] {
  const out: string[] = [];
  const seen = new Set<string>();
  if (r.sink) {
    seen.add(r.sink);
    out.push(r.sink);
  }
  if (r.sinks) {
    for (const s of r.sinks) {
      if (s && !seen.has(s)) {
        seen.add(s);
        out.push(s);
      }
    }
  }
  return out;
}

function ruleMatchesSink(r: InvariantRule, sink: string): boolean {
  const targets = targetSinks(r);
  if (targets.length === 0) return true;
  return targets.some((t) => sinkMatches(sink, t));
}

function sinkLabel(r: InvariantRule): string {
  const targets = targetSinks(r);
  if (targets.length === 0) return "any sink";
  if (targets.length === 1) return `sink ${JSON.stringify(targets[0])}`;
  return `sinks ${JSON.stringify(targets)}`;
}

/**
 * Evaluates declarative `.kavach/invariants.yaml` rules and session-wide
 * assertions across all steps of a run. Mirrors Go `invariants.Evaluator`.
 */
export class InvariantEvaluator {
  private readonly _rules: InvariantRule[];
  private seenByRule = new Map<string, Map<string, bigint>>();
  private emittedBySink = new Map<string, number>();
  private baselineBySink = new Map<string, number>();

  private groupSums: Array<Map<string, number>> = [];
  private groupSeqs: Array<Map<string, bigint>> = [];
  private groupCount: Array<Map<string, number>> = [];
  private pendingAnchors: EventuallyAnchor[][] = [];
  private valueKeep: Array<Map<string, ValueKeepEntry>> = [];
  private ruleCases: number[] = [];
  private ruleStatus: string[] = [];
  private ruleDetail: string[] = [];
  private stepsSeen = 0;
  private lastTimeNS = 0n;
  private seenClock = false;

  constructor(rules: InvariantRule[] = []) {
    this._rules = rules.map((r) => ({ ...r, sinks: r.sinks ? [...r.sinks] : undefined }));
    this.initRuleState();
  }

  private initRuleState(): void {
    const n = this._rules.length;
    this.groupSums = Array.from({ length: n }, () => new Map<string, number>());
    this.groupSeqs = Array.from({ length: n }, () => new Map<string, bigint>());
    this.groupCount = Array.from({ length: n }, () => new Map<string, number>());
    this.pendingAnchors = Array.from({ length: n }, () => []);
    this.valueKeep = Array.from({ length: n }, () => new Map<string, ValueKeepEntry>());
    this.ruleCases = new Array<number>(n).fill(0);
    this.ruleStatus = new Array<string>(n).fill("");
    this.ruleDetail = new Array<string>(n).fill("");
    this.stepsSeen = 0;
    this.lastTimeNS = 0n;
    this.seenClock = false;
  }

  reset(): void {
    this.seenByRule.clear();
    this.emittedBySink.clear();
    this.initRuleState();
  }

  rules(): InvariantRule[] {
    return this._rules.map((r) => ({ ...r, sinks: r.sinks ? [...r.sinks] : undefined }));
  }

  ruleNames(): string[] {
    return this._rules.map((r) => r.name);
  }

  stats(): InvariantStat[] {
    return this._rules.map((r, i) => {
      const cases = this.ruleCases[i];
      if (this.ruleStatus[i] === INVARIANT_STATUS_VIOLATED) {
        return {
          name: r.name,
          kind: r.kind,
          cases,
          vacuous: false,
          status: INVARIANT_STATUS_VIOLATED,
          detail: this.ruleDetail[i],
        };
      }
      if (r.kind === KIND_SOMETIMES) {
        if (cases > 0) {
          return { name: r.name, kind: r.kind, cases, vacuous: false, status: INVARIANT_STATUS_HOLDS };
        }
        return {
          name: r.name,
          kind: r.kind,
          cases,
          vacuous: true,
          status: INVARIANT_STATUS_NOT_EXERCISED,
          detail: `sometimes condition never matched across ${this.stepsSeen} step(s)`,
        };
      }
      if (cases > 0) {
        return { name: r.name, kind: r.kind, cases, vacuous: false, status: INVARIANT_STATUS_HOLDS };
      }
      return {
        name: r.name,
        kind: r.kind,
        cases,
        vacuous: true,
        status: INVARIANT_STATUS_VACUOUS,
        detail: `rule evaluated 0 cases across ${this.stepsSeen} step(s)`,
      };
    });
  }

  setBaselineCounts(counts: Record<string, number>): void {
    this.baselineBySink.clear();
    for (const [k, v] of Object.entries(counts)) {
      this.baselineBySink.set(k, v);
    }
  }

  assertAtMostOnceEmit(sink: string, jsonPathKey: string, s: StepSnapshot): Error | null {
    const sinks = sink ? [sink] : [];
    return this.checkAtMostOnce(`code:${sink}:${jsonPathKey}`, sinks, jsonPathKey, undefined, s).err;
  }

  private markViolated(idx: number, v: Violation): Violation {
    this.ruleStatus[idx] = INVARIANT_STATUS_VIOLATED;
    this.ruleDetail[idx] = v.detail;
    return v;
  }

  checkStep(s: StepSnapshot): Violation | null {
    const stepIdx = this.stepsSeen;
    this.stepsSeen++;

    let curTimeNS = s.timeNanos ?? 0n;
    let curHasClock = Boolean(s.hasClock);
    if (curHasClock) {
      this.lastTimeNS = curTimeNS;
      this.seenClock = true;
    } else if (this.seenClock) {
      curTimeNS = this.lastTimeNS;
      curHasClock = true;
    }

    for (const out of s.outputs) {
      this.emittedBySink.set(out.sink, (this.emittedBySink.get(out.sink) ?? 0) + 1);
    }
    const failed = Boolean(s.err || s.panicked);

    for (let i = 0; i < this._rules.length; i++) {
      const r = this._rules[i];
      switch (r.kind) {
        case KIND_AT_MOST_ONCE_EMIT: {
          const res = this.checkAtMostOnce(`rule:${r.name}`, targetSinks(r), r.key ?? "", r.on_error_emit_count, s);
          this.ruleCases[i] += res.cases;
          if (res.err) {
            return this.markViolated(i, { name: r.name, kind: r.kind, detail: res.err.message });
          }
          break;
        }
        case KIND_ANTI_LOBOTOMY: {
          if (failed) continue;
          const v = this.checkAntiLobotomyStep(i, r, s);
          if (v) return this.markViolated(i, v);
          break;
        }
        case KIND_NON_NEGATIVE: {
          const v = this.checkNonNegative(i, r, s);
          if (v) return this.markViolated(i, v);
          break;
        }
        case KIND_CONSERVATION: {
          const v = this.checkConservationStep(i, r, s, failed);
          if (v) return this.markViolated(i, v);
          break;
        }
        case KIND_SOMETIMES: {
          if (matchSometimesStep(r, s)) {
            this.ruleCases[i]++;
          }
          break;
        }
        case KIND_EVENTUALLY: {
          const v = this.checkEventuallyStep(i, r, s, stepIdx, curTimeNS, curHasClock);
          if (v) return this.markViolated(i, v);
          break;
        }
        case KIND_VALUE_KEEP: {
          const v = this.checkValueKeepStep(i, r, s);
          if (v) return this.markViolated(i, v);
          break;
        }
      }
    }
    return null;
  }

  checkSession(): Violation | null {
    for (let i = 0; i < this._rules.length; i++) {
      const r = this._rules[i];
      switch (r.kind) {
        case KIND_ANTI_LOBOTOMY: {
          const v = this.checkAntiLobotomySession(i, r);
          if (v) return this.markViolated(i, v);
          break;
        }
        case KIND_CONSERVATION: {
          if (r.key) {
            const v = this.checkConservationEnd(i, r);
            if (v) return this.markViolated(i, v);
          }
          break;
        }
        case KIND_EVENTUALLY: {
          const v = this.checkEventuallyEnd(i, r);
          if (v) return this.markViolated(i, v);
          break;
        }
      }
    }
    return null;
  }

  private checkAtMostOnce(
    bucketKey: string,
    sinks: string[],
    keyExpr: string,
    onErrorLimit: number | undefined,
    s: StepSnapshot,
  ): { err: Error | null; cases: number } {
    let seen = this.seenByRule.get(bucketKey);
    if (!seen) {
      seen = new Map<string, bigint>();
      this.seenByRule.set(bucketKey, seen);
    }

    const matches = (outSink: string): boolean => {
      if (sinks.length === 0) return true;
      return sinks.some((want) => sinkMatches(outSink, want));
    };

    let matchingCount = 0;
    let cases = 0;
    let dupErr: Error | null = null;
    for (const out of s.outputs) {
      if (!matches(out.sink)) continue;
      matchingCount++;
      if (keyExpr) {
        const extracted = extractJSONPath(out.data, keyExpr);
        if (extracted.ok && extracted.values.length > 0) {
          for (const val of extracted.values) {
            const ks = formatJSONKey(val);
            if (!ks) continue;
            cases++;
            const ck = `${out.sink}\x00${ks}`;
            const prevSeq = seen.get(ck);
            if (prevSeq !== undefined) {
              if (!dupErr) {
                dupErr = new Error(
                  `duplicate emit to sink ${JSON.stringify(out.sink)} for key ${JSON.stringify(keyExpr)}=${JSON.stringify(ks)} (already emitted at step ${prevSeq})`,
                );
              }
            } else {
              seen.set(ck, s.seq);
            }
          }
          continue;
        }
        if (!out.key) continue;
      }
      const ks = out.key || Buffer.from(out.data).toString("utf8");
      cases++;
      const ck = `${out.sink}\x00${ks}`;
      const prevSeq = seen.get(ck);
      if (prevSeq !== undefined) {
        if (!dupErr) {
          dupErr = new Error(
            `duplicate emit to sink ${JSON.stringify(out.sink)} (already emitted at step ${prevSeq})`,
          );
        }
      } else {
        seen.set(ck, s.seq);
      }
    }

    if ((s.err || s.panicked) && onErrorLimit !== undefined) {
      cases++;
      if (matchingCount > onErrorLimit) {
        const label =
          sinks.length === 0 ? "any sink" : sinks.length === 1 ? JSON.stringify(sinks[0]) : JSON.stringify(sinks);
        return {
          err: new Error(
            `emitted ${matchingCount} output(s) to sink ${label} during failing step ${s.seq} (on_error_emit_count limit is ${onErrorLimit})`,
          ),
          cases,
        };
      }
    }
    return { err: dupErr, cases };
  }

  private checkAntiLobotomyStep(idx: number, r: InvariantRule, s: StepSnapshot): Violation | null {
    if (!s.baselineOutputs || s.baselineOutputs.length === 0) return null;
    const minRatio = r.min_ratio_vs_baseline ?? 1.0;
    const sinks = targetSinks(r);
    if (sinks.length === 0) {
      const base = s.baselineOutputs.length;
      const got = s.outputs.length;
      this.ruleCases[idx]++;
      const ratio = got / base;
      if (ratio + 1e-9 < minRatio) {
        return {
          name: r.name,
          kind: r.kind,
          detail: `step ${s.seq} emitted ${got} total output(s) vs baseline ${base} (ratio ${ratio.toFixed(2)} < min ${minRatio.toFixed(2)})`,
        };
      }
      return null;
    }
    for (const wantSink of sinks) {
      let base = 0;
      for (const o of s.baselineOutputs) {
        if (sinkMatches(o.sink, wantSink)) base++;
      }
      if (base === 0) continue;
      this.ruleCases[idx]++;
      let got = 0;
      for (const o of s.outputs) {
        if (sinkMatches(o.sink, wantSink)) got++;
      }
      const ratio = got / base;
      if (ratio + 1e-9 < minRatio) {
        return {
          name: r.name,
          kind: r.kind,
          detail: `step ${s.seq} sink ${JSON.stringify(wantSink)} emitted ${got} output(s) vs baseline ${base} (ratio ${ratio.toFixed(2)} < min ${minRatio.toFixed(2)})`,
        };
      }
    }
    return null;
  }

  private checkAntiLobotomySession(idx: number, r: InvariantRule): Violation | null {
    if (this.baselineBySink.size === 0) return null;
    const minRatio = r.min_ratio_vs_baseline ?? 1.0;
    const sinks = targetSinks(r);
    if (sinks.length > 0) {
      for (const wantSink of sinks) {
        const baseCount = countMatchingSinks(this.baselineBySink, wantSink);
        if (baseCount <= 0) continue;
        this.ruleCases[idx]++;
        const gotCount = countMatchingSinks(this.emittedBySink, wantSink);
        const ratio = gotCount / baseCount;
        if (ratio + 1e-9 < minRatio) {
          return {
            name: r.name,
            kind: r.kind,
            detail: `sink ${JSON.stringify(wantSink)} emitted ${gotCount} output(s) vs baseline ${baseCount} (ratio ${ratio.toFixed(2)} < min ${minRatio.toFixed(2)})`,
          };
        }
      }
      return null;
    }
    let totalBase = 0;
    let totalGot = 0;
    for (const c of this.baselineBySink.values()) totalBase += c;
    for (const c of this.emittedBySink.values()) totalGot += c;
    if (totalBase > 0) {
      if (this.ruleCases[idx] === 0) this.ruleCases[idx] = 1;
      const ratio = totalGot / totalBase;
      if (ratio + 1e-9 < minRatio) {
        return {
          name: r.name,
          kind: r.kind,
          detail: `emitted ${totalGot} total output(s) vs baseline ${totalBase} (ratio ${ratio.toFixed(2)} < min ${minRatio.toFixed(2)})`,
        };
      }
    }
    return null;
  }

  private checkNonNegative(idx: number, r: InvariantRule, s: StepSnapshot): Violation | null {
    const field = r.field || r.expr || r.key || "";
    if (!field) return null;
    for (const out of s.outputs) {
      if (!ruleMatchesSink(r, out.sink)) continue;
      const res = extractJSONPath(out.data, field);
      if (!res.ok) continue;
      for (const val of res.values) {
        const num = toFiniteNumber(val);
        if (num === undefined) continue;
        this.ruleCases[idx]++;
        if (num < 0) {
          return {
            name: r.name,
            kind: r.kind,
            detail: `sink ${JSON.stringify(out.sink)} field ${JSON.stringify(field)} = ${num} < 0`,
          };
        }
      }
    }
    return null;
  }

  private checkConservationStep(idx: number, r: InvariantRule, s: StepSnapshot, failed: boolean): Violation | null {
    const field = r.field || r.expr || "";
    if (!field) return null;
    if (r.key) {
      const sums = this.groupSums[idx];
      const seqs = this.groupSeqs[idx];
      const counts = this.groupCount[idx];
      for (const out of s.outputs) {
        if (!ruleMatchesSink(r, out.sink)) continue;
        const keyRes = extractJSONPath(out.data, r.key);
        if (!keyRes.ok || keyRes.values.length === 0) continue;
        const groupKey = formatJSONKey(keyRes.values[0]);
        if (!groupKey) continue;
        const valRes = extractJSONPath(out.data, field);
        if (!valRes.ok) continue;
        for (const dv of valRes.values) {
          const num = toFiniteNumber(dv);
          if (num === undefined) continue;
          sums.set(groupKey, (sums.get(groupKey) ?? 0) + num);
          seqs.set(groupKey, s.seq);
          counts.set(groupKey, (counts.get(groupKey) ?? 0) + 1);
          this.ruleCases[idx]++;
        }
      }
      return null;
    }
    if (failed) return null;
    let sum = 0;
    let count = 0;
    for (const out of s.outputs) {
      if (!ruleMatchesSink(r, out.sink)) continue;
      const res = extractJSONPath(out.data, field);
      if (!res.ok) continue;
      for (const dv of res.values) {
        const num = toFiniteNumber(dv);
        if (num === undefined) continue;
        sum += num;
        count++;
      }
    }
    this.ruleCases[idx] += count;
    if (count > 0 && Math.abs(sum) > 1e-9) {
      return {
        name: r.name,
        kind: r.kind,
        detail: `step ${s.seq} ${sinkLabel(r)} field ${JSON.stringify(field)} sum = ${sum} != 0`,
      };
    }
    return null;
  }

  private checkConservationEnd(idx: number, r: InvariantRule): Violation | null {
    const sums = this.groupSums[idx];
    const seqs = this.groupSeqs[idx];
    const counts = this.groupCount[idx];
    let best: Violation | null = null;
    let bestSeq = 0n;
    for (const [gk, sum] of sums.entries()) {
      const cnt = counts.get(gk) ?? 0;
      if (cnt === 0) continue;
      if (Math.abs(sum) > 1e-9) {
        const seq = seqs.get(gk) ?? 0n;
        const v: Violation = {
          name: r.name,
          kind: r.kind,
          detail: `conservation violated on ${sinkLabel(r)} for ${r.key}=${gk} field ${r.field ?? ""}: sum of ${cnt} delta(s) = ${sum} (want 0)`,
        };
        if (!best || seq < bestSeq || (seq === bestSeq && v.detail < best.detail)) {
          best = v;
          bestSeq = seq;
        }
      }
    }
    return best;
  }

  private checkEventuallyStep(
    idx: number,
    r: InvariantRule,
    s: StepSnapshot,
    stepIdx: number,
    curTimeNS: bigint,
    curHasClock: boolean,
  ): Violation | null {
    const pending = this.pendingAnchors[idx];
    for (const a of pending) {
      const reason = eventuallyExpiredReason(r, a, stepIdx, curTimeNS, curHasClock);
      if (reason) {
        this.ruleCases[idx]++;
        return {
          name: r.name,
          kind: r.kind,
          detail: `eventually ${JSON.stringify(r.anchor ?? "")} triggered at step seq ${a.seq} did not reach target ${JSON.stringify(r.target ?? "")} (${reason} at step seq ${s.seq})`,
        };
      }
    }
    if (r.anchor && matchRulePatternStep(r, r.anchor, s)) {
      pending.push({
        stepIdx,
        seq: s.seq,
        timeNS: curTimeNS,
        hasClock: curHasClock,
      });
    }
    if (pending.length > 0 && r.target && matchRulePatternStep(r, r.target, s)) {
      this.ruleCases[idx] += pending.length;
      this.pendingAnchors[idx] = [];
    }
    return null;
  }

  private checkEventuallyEnd(idx: number, r: InvariantRule): Violation | null {
    const pending = this.pendingAnchors[idx];
    if (pending.length === 0) return null;
    const first = pending[0];
    this.ruleCases[idx] += pending.length;
    return {
      name: r.name,
      kind: r.kind,
      detail: `eventually ${JSON.stringify(r.anchor ?? "")} triggered at step seq ${first.seq} never reached target ${JSON.stringify(r.target ?? "")} before end of trace (${pending.length} unresolved)`,
    };
  }

  private checkValueKeepStep(idx: number, r: InvariantRule, s: StepSnapshot): Violation | null {
    const field = r.field || r.expr || "";
    if (!field) return null;
    const state = this.valueKeep[idx];
    for (const out of s.outputs) {
      if (!ruleMatchesSink(r, out.sink)) continue;
      let groupKey = "";
      if (r.key) {
        const kvs = extractJSONPath(out.data, r.key);
        if (!kvs.ok || kvs.values.length === 0) continue;
        groupKey = formatJSONKey(kvs.values[0]);
        if (!groupKey) continue;
      } else {
        if (!isValidJSON(out.data)) continue;
        groupKey = "<global>";
      }
      const fvs = extractJSONPath(out.data, field);
      if (!fvs.ok || fvs.values.length === 0) {
        const entry = state.get(groupKey);
        if (entry && r.once_set) {
          this.ruleCases[idx]++;
          entry.hops.push({ seq: s.seq, sink: out.sink, present: false, value: "<absent>" });
          return {
            name: r.name,
            kind: r.kind,
            detail: `value_keep violated on ${formatValueKeepKeyLabel(r.key, groupKey)} field ${field}: became absent after being set to ${entry.display} (lineage: ${formatValueKeepLineage(entry.hops)})`,
          };
        }
        continue;
      }
      this.ruleCases[idx]++;
      const { canonical, display } = canonicalJSONValue(fvs.values[0]);
      let entry = state.get(groupKey);
      if (!entry) {
        entry = {
          canonical,
          display,
          hops: [{ seq: s.seq, sink: out.sink, present: true, value: display }],
        };
        state.set(groupKey, entry);
        if (r.value && !valueMatchesExpected(fvs.values[0], display, r.value)) {
          return {
            name: r.name,
            kind: r.kind,
            detail: `value_keep violated on ${formatValueKeepKeyLabel(r.key, groupKey)} field ${field}: expected ${JSON.stringify(r.value)}, got ${display} (lineage: ${formatValueKeepLineage(entry.hops)})`,
          };
        }
        continue;
      }
      entry.hops.push({ seq: s.seq, sink: out.sink, present: true, value: display });
      if (canonical !== entry.canonical) {
        return {
          name: r.name,
          kind: r.kind,
          detail: `value_keep violated on ${formatValueKeepKeyLabel(r.key, groupKey)} field ${field}: silently mutated from ${entry.display} to ${display} (lineage: ${formatValueKeepLineage(entry.hops)})`,
        };
      }
      if (r.value && !valueMatchesExpected(fvs.values[0], display, r.value)) {
        return {
          name: r.name,
          kind: r.kind,
          detail: `value_keep violated on ${formatValueKeepKeyLabel(r.key, groupKey)} field ${field}: expected ${JSON.stringify(r.value)}, got ${display} (lineage: ${formatValueKeepLineage(entry.hops)})`,
        };
      }
    }
    return null;
  }
}

function eventuallyExpiredReason(
  r: InvariantRule,
  a: EventuallyAnchor,
  stepIdx: number,
  curTimeNS: bigint,
  curHasClock: boolean,
): string {
  if (r.within_steps !== undefined && r.within_steps > 0 && stepIdx - a.stepIdx > r.within_steps) {
    return `exceeded within_steps=${r.within_steps} after ${stepIdx - a.stepIdx} steps`;
  }
  if (r.within_ms !== undefined && r.within_ms > 0 && a.hasClock && curHasClock) {
    const elapsedNS = curTimeNS - a.timeNS;
    const limitNS = BigInt(r.within_ms) * 1_000_000n;
    if (elapsedNS > limitNS) {
      return `exceeded within_ms=${r.within_ms} (${elapsedNS / 1_000_000n}ms elapsed)`;
    }
  }
  return "";
}

function formatValueKeepKeyLabel(keyPath: string | undefined, groupKey: string): string {
  if (!keyPath) return "output";
  return `key ${keyPath}=${groupKey}`;
}

function formatValueKeepLineage(hops: ValueKeepHop[]): string {
  return hops.map((h) => `step seq ${h.seq} [${h.sink}]=${h.value}`).join(" -> ");
}

function isValidJSON(data: Uint8Array): boolean {
  if (data.length === 0) return false;
  try {
    JSON.parse(Buffer.from(data).toString("utf8"));
    return true;
  } catch {
    return false;
  }
}

function countMatchingSinks(counts: Map<string, number>, wantSink: string): number {
  let total = 0;
  for (const [s, n] of counts.entries()) {
    if (sinkMatches(s, wantSink)) total += n;
  }
  return total;
}

// --- Pattern matching for sometimes and eventually (matching replay/invariants.go) ---

function matchSometimesStep(r: InvariantRule, s: StepSnapshot): boolean {
  if (r.match) return matchRulePatternStep(r, r.match, s);
  if (r.expr) return matchRulePatternStep(r, r.expr, s);
  if (r.field) {
    for (const o of s.outputs) {
      if (!ruleMatchesSink(r, o.sink)) continue;
      if (matchFieldAndValue(o.data, r.field, r.value ?? "")) return true;
    }
    if (targetSinks(r).length === 0 && s.input && matchFieldAndValue(s.input.data, r.field, r.value ?? "")) {
      return true;
    }
    return false;
  }
  if (r.target) return matchRulePatternStep(r, r.target, s);
  if (targetSinks(r).length > 0) {
    for (const o of s.outputs) {
      if (ruleMatchesSink(r, o.sink)) return true;
    }
  }
  return false;
}

function matchFieldAndValue(data: Uint8Array, field: string, expected: string): boolean {
  const res = extractJSONPath(data, field);
  if (!res.ok || res.values.length === 0) return false;
  for (const v of res.values) {
    if (!expected) {
      if (v !== null && v !== undefined) return true;
      continue;
    }
    const { display } = canonicalJSONValue(v);
    if (valueMatchesExpected(v, display, expected)) return true;
  }
  return false;
}

function matchRulePatternStep(r: InvariantRule, pattern: string, s: StepSnapshot): boolean {
  const p = pattern.trim();
  if (!p) return false;
  const hasInputPrefix = p.startsWith("input:");
  const hasOutputPrefix = p.startsWith("output:");

  if (!hasInputPrefix) {
    for (const o of s.outputs) {
      if (!ruleMatchesSink(r, o.sink)) continue;
      if (matchExpr(p, o.sink, o.data, false)) return true;
    }
  }
  if (!hasOutputPrefix && s.input) {
    if (matchExpr(p, s.input.source, s.input.data, true)) return true;
  }
  return false;
}

function matchExpr(rawExpr: string, sink: string, data: Uint8Array, isInput: boolean): boolean {
  let expr = rawExpr.trim();
  if (!expr) return false;
  if (expr.startsWith("input:")) {
    if (!isInput) return false;
    expr = expr.slice("input:".length).trim();
  } else if (expr.startsWith("output:")) {
    if (isInput) return false;
    expr = expr.slice("output:".length).trim();
  }

  const orClauses = splitLogicalExpr(expr, "||");
  if (orClauses) {
    return orClauses.some((cl) => matchExpr(cl, sink, data, isInput));
  }
  const andClauses = splitLogicalExpr(expr, "&&");
  if (andClauses) {
    return andClauses.every((cl) => matchExpr(cl, sink, data, isInput));
  }

  if (!isInput && expr.startsWith("sink:") && !/[ \t=<>!]/.test(expr)) {
    return sinkMatches(sink, expr.slice("sink:".length));
  }

  const cmp = splitComparisonExpr(expr);
  if (cmp) {
    const res = extractJSONPath(data, cmp.lhs);
    if (!res.ok || res.values.length === 0) return false;
    return res.values.some((v) => evalComparison(v, cmp.op, cmp.rhs));
  }

  if (expr.startsWith("$.") || expr.startsWith("$[")) {
    const res = extractJSONPath(data, expr);
    if (!res.ok) return false;
    for (const v of res.values) {
      if (v === null || v === undefined) continue;
      if (typeof v === "boolean") {
        if (v) return true;
        continue;
      }
      return true;
    }
    return false;
  }

  if (!isInput && !/[ \t=<>!$]/.test(expr) && sinkMatches(sink, expr)) {
    return true;
  }
  if (!/[ \t=<>!]/.test(expr)) {
    const res = extractJSONPath(data, expr);
    if (res.ok) {
      for (const v of res.values) {
        if (v === null || v === undefined) continue;
        if (typeof v === "boolean") {
          if (v) return true;
          continue;
        }
        return true;
      }
    }
  }
  return Buffer.from(data).includes(Buffer.from(expr, "utf8"));
}

function splitLogicalExpr(s: string, sep: string): string[] | null {
  const parts: string[] = [];
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  let start = 0;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (escaped) {
      escaped = false;
      continue;
    }
    if (inDouble) {
      if (c === "\\") escaped = true;
      else if (c === '"') inDouble = false;
      continue;
    }
    if (inSingle) {
      if (c === "'") inSingle = false;
      continue;
    }
    if (c === '"') {
      inDouble = true;
      continue;
    }
    if (c === "'") {
      inSingle = true;
      continue;
    }
    if (s.startsWith(sep, i)) {
      parts.push(s.slice(start, i).trim());
      i += sep.length - 1;
      start = i + 1;
    }
  }
  if (parts.length === 0) return null;
  parts.push(s.slice(start).trim());
  return parts;
}

function splitComparisonExpr(s: string): { lhs: string; op: string; rhs: string } | null {
  const ops = ["==", "!=", ">=", "<=", ">", "<"];
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  for (let i = 0; i < s.length; i++) {
    const c = s[i];
    if (escaped) {
      escaped = false;
      continue;
    }
    if (inDouble) {
      if (c === "\\") escaped = true;
      else if (c === '"') inDouble = false;
      continue;
    }
    if (inSingle) {
      if (c === "'") inSingle = false;
      continue;
    }
    if (c === '"') {
      inDouble = true;
      continue;
    }
    if (c === "'") {
      inSingle = true;
      continue;
    }
    for (const candidateOp of ops) {
      if (s.startsWith(candidateOp, i)) {
        const lhs = s.slice(0, i).trim();
        const rhs = s.slice(i + candidateOp.length).trim();
        if (lhs && rhs) {
          return { lhs, op: candidateOp, rhs };
        }
      }
    }
  }
  return null;
}

function evalComparison(val: unknown, op: string, rawRHS: string): boolean {
  const rhs = unquoteExprLiteral(rawRHS);
  if (op === "==" || op === "!=") {
    let eq = false;
    if (val === null || val === undefined) {
      eq = rhs.toLowerCase() === "null";
    } else if (typeof val === "boolean") {
      eq = rhs.toLowerCase() === String(val);
    } else {
      const lf = toFiniteNumber(val);
      const rf = rhs.trim() !== "" ? Number(rhs) : Number.NaN;
      if (lf !== undefined && Number.isFinite(rf)) {
        eq = Math.abs(lf - rf) <= 1e-9;
      } else {
        eq = formatJSONKey(val) === rhs;
      }
    }
    return op === "==" ? eq : !eq;
  }
  const lf = toFiniteNumber(val);
  const rf = rhs.trim() !== "" ? Number(rhs) : Number.NaN;
  if (lf === undefined || !Number.isFinite(rf)) return false;
  switch (op) {
    case ">":
      return lf > rf;
    case ">=":
      return lf >= rf;
    case "<":
      return lf < rf;
    case "<=":
      return lf <= rf;
    default:
      return false;
  }
}

function unquoteExprLiteral(s: string): string {
  const t = s.trim();
  if (t.length >= 2) {
    if (t[0] === '"' && t[t.length - 1] === '"') {
      try {
        const parsed: unknown = JSON.parse(t);
        if (typeof parsed === "string") return parsed;
      } catch {
        // fall through
      }
      return t.slice(1, -1);
    }
    if (t[0] === "'" && t[t.length - 1] === "'") {
      return t.slice(1, -1);
    }
  }
  return t;
}

function toFiniteNumber(v: unknown): number | undefined {
  if (typeof v === "number" && Number.isFinite(v)) return v;
  if (typeof v === "string") {
    const trimmed = v.trim();
    if (!trimmed) return undefined;
    const f = Number(trimmed);
    if (Number.isFinite(f)) return f;
  }
  return undefined;
}

function formatJSONKey(v: unknown): string {
  if (v === null || v === undefined) return "";
  if (typeof v === "string") return v;
  if (typeof v === "number" || typeof v === "boolean") return String(v);
  try {
    return JSON.stringify(v);
  } catch {
    return String(v);
  }
}

function canonicalJSONValue(v: unknown): { canonical: string; display: string } {
  if (v === null || v === undefined) return { canonical: "null", display: "null" };
  if (typeof v === "string") return { canonical: `s:${v}`, display: JSON.stringify(v) };
  if (typeof v === "number") {
    const s = Number.isFinite(v) ? String(v) : String(v);
    return { canonical: `n:${s}`, display: s };
  }
  if (typeof v === "boolean") {
    const b = String(v);
    return { canonical: `b:${b}`, display: b };
  }
  try {
    const raw = JSON.stringify(v);
    return { canonical: `j:${raw}`, display: raw };
  } catch {
    const s = String(v);
    return { canonical: `o:${s}`, display: s };
  }
}

function valueMatchesExpected(raw: unknown, display: string, expected: string): boolean {
  if (typeof raw === "string" && raw === expected) return true;
  if (display === expected) return true;
  if (formatJSONKey(raw) === expected) return true;
  return false;
}
