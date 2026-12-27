// Package astfe implements Kavach's pure-Go, zero-CGo, zero-token multi-language
// AST / Tree-sitter frontend. It parses repositories over fs.FS into a normalized
// FileFacts IR, resolves cross-file & interface edges with explicit provenance
// (EXTRACTED / INFERRED / AMBIGUOUS), and emits three verification artifacts:
//
//  1. Multi-hop State-Effect Graph topology (feeding internal/kmap/core & atlas)
//  2. Per-entrypoint domain vocabulary (feeding replay/variants_fields & explore)
//  3. Cross-hop non-atomic transaction seam targets & reverse-BFS PR blast radius
package astfe

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Provenance classifies how a static graph edge was determined.
type Provenance string

const (
	ProvenanceExtracted Provenance = "EXTRACTED" // AST-exact within file or resolved explicit import
	ProvenanceInferred  Provenance = "INFERRED"  // Deterministic interface/trait/receiver dispatch
	ProvenanceAmbiguous Provenance = "AMBIGUOUS" // Multiple candidates collided; never guessed
)

// DeclKind classifies a top-level or member code declaration.
type DeclKind string

const (
	DeclFunction  DeclKind = "function"
	DeclMethod    DeclKind = "method"
	DeclClass     DeclKind = "class"
	DeclStruct    DeclKind = "struct"
	DeclInterface DeclKind = "interface"
	DeclTrait     DeclKind = "trait"
	DeclEnum      DeclKind = "enum"
	DeclTable     DeclKind = "table"
	DeclView      DeclKind = "view"
	DeclTypeAlias DeclKind = "type_alias"
	DeclModule    DeclKind = "module"
	DeclService   DeclKind = "service"
)

// EffectKind classifies stateful I/O or transport interactions observed inside a function.
type EffectKind string

const (
	EffectDBRead       EffectKind = "db_read"
	EffectDBWrite      EffectKind = "db_write"
	EffectRedis        EffectKind = "redis"
	EffectKafkaConsume EffectKind = "kafka_consume"
	EffectKafkaProduce EffectKind = "kafka_produce"
	EffectKafkaCommit  EffectKind = "kafka_commit"
	EffectKafkaRewind  EffectKind = "kafka_rewind"
	EffectQueueEnqueue EffectKind = "queue_enqueue"
	EffectHTTPOutbound EffectKind = "http_outbound"
	EffectRPCOutbound  EffectKind = "rpc_outbound"
	EffectClockWall    EffectKind = "clock_wall"
)

// Decl is one declared symbol in a source file.
type Decl struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`            // bare name or Type.Method
	BareName    string   `json:"bare_name"`       // method/fn bare name without receiver
	Owner       string   `json:"owner,omitempty"` // enclosing struct/class/interface/trait
	Kind        DeclKind `json:"kind"`
	Language    string   `json:"language"`
	File        string   `json:"file"`
	Package     string   `json:"package,omitempty"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	Arity       int      `json:"arity"` // -1 if unknown
	Exported    bool     `json:"exported"`
	Implements  []string `json:"implements,omitempty"` // explicit implements / extends / trait names
	Embeds      []string `json:"embeds,omitempty"`     // embedded structs / interfaces / mixins
	Annotations []string `json:"annotations,omitempty"`
	IsAsync     bool     `json:"is_async,omitempty"`
	HasTxAttr   bool     `json:"has_tx_attr,omitempty"` // e.g. @Transactional
}

// ImportFact records an explicit import statement in a file.
type ImportFact struct {
	File         string `json:"file"`
	Line         int    `json:"line"`
	RawPath      string `json:"raw_path"`                // e.g. "./repo/order", "github.com/jackc/pgx/v5"
	LocalName    string `json:"local_name,omitempty"`    // alias or bound identifier
	ImportedName string `json:"imported_name,omitempty"` // original exported name if named import
	IsDefault    bool   `json:"is_default,omitempty"`
	IsWildcard   bool   `json:"is_wildcard,omitempty"`
	TypeOnly     bool   `json:"type_only,omitempty"`
}

// ExportFact records an explicit export or re-export (JS/TS barrels, Rust pub use, etc.).
type ExportFact struct {
	File         string `json:"file"`
	Line         int    `json:"line"`
	ExportedName string `json:"exported_name"`
	LocalName    string `json:"local_name,omitempty"`
	TargetPath   string `json:"target_path,omitempty"` // non-empty for re-exports
	TargetName   string `json:"target_name,omitempty"`
	IsStar       bool   `json:"is_star,omitempty"`
	TypeOnly     bool   `json:"type_only,omitempty"`
}

// CallFact records one call site inside a function or file scope.
type CallFact struct {
	CallerID   string     `json:"caller_id"`
	File       string     `json:"file"`
	Line       int        `json:"line"`
	Callee     string     `json:"callee"`             // bare method/func name
	Receiver   string     `json:"receiver,omitempty"` // receiver expr/ident if method call
	Arity      int        `json:"arity"`
	OrderIdx   int        `json:"order_idx"`       // sequential call index within caller
	InTx       bool       `json:"in_tx,omitempty"` // true if enclosed inside an active tx scope
	TxID       string     `json:"tx_id,omitempty"`
	AsyncSpawn bool       `json:"async_spawn,omitempty"` // go func / errgroup / spawn / create_task
	Effect     EffectKind `json:"effect,omitempty"`
	Gateway    string     `json:"gateway,omitempty"`     // e.g. "postgres", "redis", "kafka", "http", "grpc", "queue"
	TargetHint string     `json:"target_hint,omitempty"` // e.g. HTTP path, Kafka topic, SQL table
	ArgLits    []string   `json:"arg_lits,omitempty"`    // string literal args if relevant
}

// TxScope marks a lexical or imperative transaction envelope inside a function.
type TxScope struct {
	ID         string `json:"id"`
	CallerID   string `json:"caller_id"`
	File       string `json:"file"`
	BeginLine  int    `json:"begin_line"`
	CommitLine int    `json:"commit_line"` // 0 if lexical closure or @Transactional
	Kind       string `json:"kind"`        // "begin_commit" | "closure" | "decorator"
	Driver     string `json:"driver,omitempty"`
}

// BranchLiteral captures domain vocabulary values extracted from AST switches,
// matches, equality guards, enums, Zod/union types, Protobuf enums, or SQL CHECK constraints.
type BranchLiteral struct {
	CallerID   string   `json:"caller_id,omitempty"`
	File       string   `json:"file"`
	Line       int      `json:"line"`
	FieldHint  string   `json:"field_hint"`  // normalized JSON field name, e.g. "op", "status", "type"
	Values     []string `json:"values"`      // literal string/enum values
	ValueKind  string   `json:"value_kind"`  // "string" | "number" | "bool"
	SourceKind string   `json:"source_kind"` // "switch" | "match" | "eq_guard" | "enum" | "sql_check" | "zod" | "proto"
}

// StructField captures a payload/request field name discovered from struct JSON
// tags, TS interfaces/types, Rust serde structs, Python Pydantic/dataclasses, etc.
type StructField struct {
	Owner     string `json:"owner,omitempty"`
	CallerID  string `json:"caller_id,omitempty"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	JSONName  string `json:"json_name"`
	FieldType string `json:"field_type"` // "string" | "number" | "bool" | "array" | "object"
	Optional  bool   `json:"optional,omitempty"`
}

// EntrypointFact records an inbound HTTP route, Kafka consumer, gRPC method, queue worker, or cron handler.
type EntrypointFact struct {
	Kind        string `json:"kind"`             // "http" | "kafka" | "grpc" | "queue" | "cron" | "handler"
	Method      string `json:"method,omitempty"` // HTTP verb or "KAFKA"/"GRPC"
	Path        string `json:"path"`             // "/v1/orders" or topic name
	HandlerName string `json:"handler_name,omitempty"`
	HandlerID   string `json:"handler_id,omitempty"`
	File        string `json:"file"`
	Line        int    `json:"line"`
}

// SinkFact records an outbound durable side effect discovered statically.
type SinkFact struct {
	Sink     string `json:"sink"` // e.g. "pg:exec", "kafka:orders", "queue:enqueue", "http:response"
	Title    string `json:"title"`
	Plain    string `json:"plain"`
	CallerID string `json:"caller_id,omitempty"`
	File     string `json:"file"`
	Line     int    `json:"line"`
}

// BranchBlock records an executable conditional/switch branch line span for
// PR patch-branch coverage verification (uncovered_patch_branch).
type BranchBlock struct {
	CallerID  string `json:"caller_id"`
	FuncName  string `json:"func_name"`
	File      string `json:"file"`
	Kind      string `json:"kind"` // "if" | "else" | "case" | "match_arm" | "catch"
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// FileFacts is the single-walk structural and verification summary for one source file.
type FileFacts struct {
	Path           string           `json:"path"`
	Language       string           `json:"language"`
	Package        string           `json:"package,omitempty"`
	SHA256         string           `json:"sha256,omitempty"`
	SkippedReason  string           `json:"skipped_reason,omitempty"`
	Decls          []Decl           `json:"decls,omitempty"`
	Imports        []ImportFact     `json:"imports,omitempty"`
	Exports        []ExportFact     `json:"exports,omitempty"`
	Calls          []CallFact       `json:"calls,omitempty"`
	TxScopes       []TxScope        `json:"tx_scopes,omitempty"`
	BranchLiterals []BranchLiteral  `json:"branch_literals,omitempty"`
	StructFields   []StructField    `json:"struct_fields,omitempty"`
	Entrypoints    []EntrypointFact `json:"entrypoints,omitempty"`
	Sinks          []SinkFact       `json:"sinks,omitempty"`
	Branches       []BranchBlock    `json:"branches,omitempty"`
}

// Edge is a resolved directed edge in the repository code graph.
type Edge struct {
	From       string     `json:"from"`
	To         string     `json:"to"`
	Relation   string     `json:"relation"` // "calls" | "imports" | "implements" | "embeds" | "dispatches_to"
	Provenance Provenance `json:"provenance"`
	Confidence float64    `json:"confidence"`
	File       string     `json:"file,omitempty"`
	Line       int        `json:"line,omitempty"`
}

// HandlerEffects aggregates transitive multi-hop I/O effects reachable from one declaration.
type HandlerEffects struct {
	DeclID      string   `json:"decl_id"`
	Name        string   `json:"name"`
	File        string   `json:"file"`
	StartLine   int      `json:"start_line"`
	EndLine     int      `json:"end_line"`
	Language    string   `json:"language"`
	ReadsDB     bool     `json:"reads_db"`
	WritesDB    bool     `json:"writes_db"`
	UsesRedis   bool     `json:"uses_redis"`
	UsesKafkaP  bool     `json:"uses_kafka_produce"`
	UsesKafkaC  bool     `json:"uses_kafka_consume"`
	UsesQueue   bool     `json:"uses_queue"`
	UsesHTTP    bool     `json:"uses_http"`
	UsesRPC     bool     `json:"uses_rpc"`
	UsesWallClk bool     `json:"uses_wall_clock"`
	HasTx       bool     `json:"has_tx"`
	Topics      []string `json:"topics,omitempty"`
	MaxHopDepth int      `json:"max_hop_depth"`
	ViaInferred bool     `json:"via_inferred,omitempty"`
	CalleeChain []string `json:"callee_chain,omitempty"`
}

// FaultTarget identifies a non-atomic side-effect seam suitable for targeted
// Schrödinger or gateway fault injection during kavach explore.
type FaultTarget struct {
	ID              string     `json:"id"`
	Entrypoint      string     `json:"entrypoint,omitempty"`
	CallerID        string     `json:"caller_id"`
	CallerName      string     `json:"caller_name"`
	File            string     `json:"file"`
	Line            int        `json:"line"`
	Gateway         string     `json:"gateway"`
	GatewayOpIndex  int        `json:"gateway_op_index"`
	Effect          EffectKind `json:"effect"`
	SeamKind        string     `json:"seam_kind"` // "outbound_before_tx_commit" | "multi_sink_outside_tx" | "async_emit_before_fallible" | "commit_without_rewind"
	Summary         string     `json:"summary"`
	FaultHypothesis string     `json:"fault_hypothesis"`
	Provenance      Provenance `json:"provenance"`
}

// VocabDict stores deterministically extracted domain vocabulary for seeding
// kavach diff and explore field mutations at $0 LLM tokens.
type VocabDict struct {
	Version        int                          `json:"version"`
	Fields         map[string][]json.RawMessage `json:"fields"`
	OptionalFields map[string]json.RawMessage   `json:"optional_fields,omitempty"`
	// FieldSiblings maps a JSON field name present in a struct to optional fields
	// declared on that same struct (e.g. "items" -> ["coupon"]), preventing
	// cross-handler noise when adding absent optional fields during mutation.
	FieldSiblings map[string][]string                     `json:"field_siblings,omitempty"`
	ByEntrypoint  map[string]map[string][]json.RawMessage `json:"by_entrypoint,omitempty"`
}

// SaveVocabFile writes a VocabDict as formatted JSON (typically .kavach/vocab.json).
func SaveVocabFile(path string, v *VocabDict) error {
	if v == nil {
		v = &VocabDict{Version: 1, Fields: map[string][]json.RawMessage{}}
	}
	if v.Version == 0 {
		v.Version = 1
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}

// LoadVocabFile loads a VocabDict from disk.
func LoadVocabFile(path string) (*VocabDict, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var v VocabDict
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, err
	}
	if v.Fields == nil {
		v.Fields = map[string][]json.RawMessage{}
	}
	if v.OptionalFields == nil {
		v.OptionalFields = map[string]json.RawMessage{}
	}
	return &v, nil
}

// Graph is the complete resolved single-pass AST representation of a repository.
type Graph struct {
	Files          []*FileFacts               `json:"files"`
	DeclsByID      map[string]*Decl           `json:"-"`
	Edges          []Edge                     `json:"edges,omitempty"`
	Entrypoints    []EntrypointFact           `json:"entrypoints,omitempty"`
	Sinks          []SinkFact                 `json:"sinks,omitempty"`
	HandlerEffects map[string]*HandlerEffects `json:"handler_effects,omitempty"`
	Vocab          *VocabDict                 `json:"vocab,omitempty"`
	FaultTargets   []FaultTarget              `json:"fault_targets,omitempty"`
	Stats          GraphStats                 `json:"stats"`
}

// GraphStats summarizes parsing and provenance counts.
type GraphStats struct {
	FilesScanned    int            `json:"files_scanned"`
	FilesSkipped    int            `json:"files_skipped"`
	DeclsCount      int            `json:"decls_count"`
	EdgesExtracted  int            `json:"edges_extracted"`
	EdgesInferred   int            `json:"edges_inferred"`
	EdgesAmbiguous  int            `json:"edges_ambiguous"`
	VocabFieldCount int            `json:"vocab_field_count"`
	FaultTargetCnt  int            `json:"fault_target_count"`
	ByLanguage      map[string]int `json:"by_language,omitempty"`
	DurationMS      float64        `json:"duration_ms"`
}
