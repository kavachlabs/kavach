package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/internal/astfe"
	"github.com/kavachlabs/kavach/internal/kconfig"
	"github.com/kavachlabs/kavach/internal/scanutil"
)

// AutoOptions configures static AST map synthesis via AutoSpecFromFS or AutoSpecFromDir.
type AutoOptions struct {
	Service        string
	Title          string
	CodeBase       string
	InvariantsPath string
	Invariants     []AutoInvariant
	Findings       []ExtractedFinding
	Drivers        []ExtractedDriver
	ASTGraph       *astfe.Graph
	MaxHandlers    int
	MaxInvariants  int
}

// AutoInvariant describes a declarative invariant rule to include as a map node.
type AutoInvariant struct {
	Name       string
	Kind       string
	Sink       string
	Sinks      []string
	Key        string
	Field      string
	ProofState string
}

type autoScanData struct {
	service          string
	language         string
	files            int
	routes           []autoRoute
	handlers         []autoHandler
	fallbackHandlers []autoHandler
	gateways         map[string]*autoGateway
	sinks            map[string]*autoSink
	invariants       []AutoInvariant
}

type autoRoute struct {
	method  string
	path    string
	handler string
	code    string
}

type autoHandler struct {
	id          string
	name        string
	kind        string // http, kafka, grpc, queue, handler
	file        string
	code        string
	readsDB     bool
	writesDB    bool
	usesRedis   bool
	usesKafkaP  bool
	usesQueue   bool
	usesHTTP    bool
	exported    bool
	directIO    bool
	txOverload  bool
	maxHopDepth int
	viaInferred bool
	topics      []string
}

type autoGateway struct {
	id       string
	kind     string // state | external
	title    string
	plain    string
	codeRefs []string
}

type autoSink struct {
	id       string
	sink     string
	title    string
	plain    string
	codeRefs []string
}

// AutoSpecFromDir statically scans a directory checkout to synthesize a valid kmap.Spec on Day 0.
func AutoSpecFromDir(dir string, opts AutoOptions) (*Spec, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if len(opts.Invariants) == 0 && opts.InvariantsPath != "" {
		if parsed, err := parseAutoInvariantsYAML(opts.InvariantsPath); err == nil {
			opts.Invariants = append(opts.Invariants, parsed...)
		}
	}
	return autoSpecFromFS(os.DirFS(absDir), opts, scanutil.SanitizeServiceName(filepath.Base(absDir)))
}

// AutoSpecFromFS statically scans an fs.FS repository (manifests, Go/TS/Rust/Python/Ruby
// sources, .kavach/invariants.yaml, and optional ExtractedFindings/Drivers) to synthesize
// a connected 5-column kmap.Spec with visual invariants and guided flows.
func AutoSpecFromFS(fsys fs.FS, opts AutoOptions) (*Spec, error) {
	return autoSpecFromFS(fsys, opts, "service")
}

func autoSpecFromFS(fsys fs.FS, opts AutoOptions, fallbackService string) (*Spec, error) {
	if fsys == nil {
		return nil, errors.New("fsys must not be nil")
	}

	sd := &autoScanData{
		service:  opts.Service,
		gateways: map[string]*autoGateway{},
		sinks:    map[string]*autoSink{},
	}

	detectAutoManifestsFS(fsys, sd)
	applyExtractedDrivers(sd, opts.Drivers)
	if sd.service == "" {
		sd.service = fallbackService
		if sd.service == "" {
			sd.service = "service"
		}
	}

	buckets, err := collectAutoSourceBucketsFS(fsys)
	if err != nil {
		return nil, err
	}
	scanAutoGoFilesFS(fsys, buckets.goFiles, sd)
	scanAutoTSFilesFS(fsys, buckets.tsFiles, sd)
	scanAutoRustFilesFS(fsys, buckets.rustFiles, sd)
	scanAutoPythonFilesFS(fsys, buckets.pyFiles, sd)
	scanAutoRubyFilesFS(fsys, buckets.rbFiles, sd)
	mergeASTFEIntoAutoScan(fsys, sd, opts.ASTGraph)

	sd.invariants = append(sd.invariants, opts.Invariants...)
	if len(sd.invariants) == 0 {
		invRel := ".kavach/invariants.yaml"
		if opts.InvariantsPath != "" && !filepath.IsAbs(opts.InvariantsPath) {
			invRel = filepath.ToSlash(opts.InvariantsPath)
		}
		if data, err := fs.ReadFile(fsys, invRel); err == nil {
			if parsed, err := parseAutoInvariantsBytes(data); err == nil {
				sd.invariants = append(sd.invariants, parsed...)
			}
		}
	}

	return buildAutoSpec(sd, opts), nil
}

// WriteSpecFile serializes a Spec as clean formatted map.json.
func WriteSpecFile(path string, spec *Spec) error {
	cp := CloneSpec(spec)
	if err := cp.NormalizeAndValidate(); err != nil {
		return err
	}
	for i := range cp.Nodes {
		cp.Nodes[i].Links = nil
	}
	data, err := json.MarshalIndent(cp, "", "  ")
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

func addAutoGateway(sd *autoScanData, id, kind, title, plain, codeRef string) {
	gw, ok := sd.gateways[id]
	if !ok {
		gw = &autoGateway{id: id, kind: kind, title: title, plain: plain}
		sd.gateways[id] = gw
	}
	if codeRef != "" && !scanutil.ContainsString(gw.codeRefs, codeRef) {
		gw.codeRefs = append(gw.codeRefs, codeRef)
	}
}

func addAutoSink(sd *autoScanData, sink, title, plain, codeRef string) {
	sk, ok := sd.sinks[sink]
	if !ok {
		sk = &autoSink{id: makeAutoID("sink", sink), sink: sink, title: title, plain: plain}
		sd.sinks[sink] = sk
	}
	if codeRef != "" && !scanutil.ContainsString(sk.codeRefs, codeRef) {
		sk.codeRefs = append(sk.codeRefs, codeRef)
	}
}

type autoGatewayDef struct {
	id        string
	kind      string
	title     string
	plain     string
	sinkName  string
	sinkPlain string
}

func (d autoGatewayDef) apply(sd *autoScanData, ref string) {
	if d.id != "" {
		addAutoGateway(sd, d.id, d.kind, d.title, d.plain, ref)
	}
	if d.sinkName != "" {
		addAutoSink(sd, d.sinkName, d.sinkName, d.sinkPlain, ref)
	}
}

var (
	gwPostgresDef = autoGatewayDef{"gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", "", ""}
	gwRedisDef    = autoGatewayDef{"gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", "", ""}
	gwKafkaDef    = autoGatewayDef{"gw_kafka", "external", "Kafka Broker", "Kafka event stream", "", ""}
	gwHTTPDef     = autoGatewayDef{"gw_http", "external", "Outbound HTTP", "External HTTP API calls", "", ""}
	gwGRPCDef     = autoGatewayDef{"gw_grpc", "external", "gRPC / Connect", "RPC transport", "", ""}
	gwNATSDef     = autoGatewayDef{"gw_nats", "external", "Message Queue (NATS)", "NATS / JetStream messaging", "queue:enqueue", "Queue / message publish output"}
	gwRabbitDef   = autoGatewayDef{"gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "AMQP message broker", "queue:enqueue", "Queue / message publish output"}
	gwRiverDef    = autoGatewayDef{"gw_queue", "state", "Job Queue (River)", "PostgreSQL-backed transactional job queue", "queue:enqueue", "Transactional job enqueue (River)"}
	gwBullMQDef   = autoGatewayDef{"gw_queue", "external", "Job Queue (BullMQ)", "Redis-backed job queue", "queue:enqueue", "Job queue enqueue (BullMQ)"}
	gwTemporalDef = autoGatewayDef{"gw_queue", "external", "Workflow Queue (Temporal)", "Temporal workflow & activity task queue", "queue:enqueue", "Workflow task enqueue (Temporal)"}
	gwSidekiqDef  = autoGatewayDef{"gw_queue", "external", "Job Queue (Sidekiq)", "Redis-backed background job queue", "queue:enqueue", "Background job enqueue (Sidekiq)"}
	gwCeleryDef   = autoGatewayDef{"gw_queue", "external", "Job Queue (Celery)", "Distributed background task queue", "queue:enqueue", "Background task enqueue (Celery)"}
)

type queueDriverProfile struct {
	needles []string
	def     autoGatewayDef
}

var queueDriverProfiles = []queueDriverProfile{
	{[]string{"kafka", "franz-go", "sarama", "kavachkgo"}, autoGatewayDef{id: "gw_kafka", kind: "external", title: "Kafka Broker", plain: "Event stream consumer & producer"}},
	{[]string{"nats"}, gwNATSDef},
	{[]string{"amqp", "rabbit", "lapin"}, gwRabbitDef},
	{[]string{"river"}, gwRiverDef},
	{[]string{"bullmq"}, gwBullMQDef},
	{[]string{"temporal"}, gwTemporalDef},
	{[]string{"sidekiq"}, gwSidekiqDef},
	{[]string{"celery"}, gwCeleryDef},
}

func applyExtractedDrivers(sd *autoScanData, drivers []ExtractedDriver) {
	for _, d := range drivers {
		if sd.language == "" && d.Language != "" {
			sd.language = strings.ToLower(d.Language)
		}
		nameLower := strings.ToLower(d.Name + " " + d.Adapter)
		switch strings.ToLower(d.Category) {
		case "database":
			gwPostgresDef.apply(sd, "")
		case "cache":
			gwRedisDef.apply(sd, "")
		case "queue":
			matched := false
			for _, p := range queueDriverProfiles {
				if scanutil.ContainsAny(nameLower, p.needles...) {
					p.def.apply(sd, "")
					matched = true
					break
				}
			}
			if !matched {
				title := "Job / Message Queue"
				if d.Name != "" {
					title = fmt.Sprintf("Job / Message Queue (%s)", d.Name)
				}
				addAutoGateway(sd, "gw_queue", "external", title, "Queue / worker driver", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue enqueue / publish output", "")
			}
		case "rpc":
			addAutoGateway(sd, "gw_grpc", "external", "gRPC", "RPC transport", "")
		case "http":
			if scanutil.ContainsAny(nameLower, "reqwest", "httpx", "fetch") {
				gwHTTPDef.apply(sd, "")
			}
		}
	}
}

type depGatewayRule struct {
	names []string
	def   autoGatewayDef
}

func applyDepSetRules(sd *autoScanData, deps map[string]bool, rules []depGatewayRule) {
	for _, r := range rules {
		for _, n := range r.names {
			if deps[n] {
				r.def.apply(sd, "")
				break
			}
		}
	}
}

func matchGoModuleGateway(sd *autoScanData, pkgPath string, addQueueSink bool) (isKafka, isRiver bool) {
	switch {
	case pkgPath == "database/sql" ||
		scanutil.MatchAnyPrefix(pkgPath, []string{"github.com/jackc/pgx", "gorm.io", "entgo.io/ent", "github.com/jmoiron/sqlx", "github.com/ClickHouse/clickhouse-go"}):
		gwPostgresDef.apply(sd, "")
	case scanutil.MatchAnyPrefix(pkgPath, []string{"github.com/redis/go-redis", "github.com/go-redis/redis"}):
		gwRedisDef.apply(sd, "")
	case scanutil.IsGoKafkaImportPath(pkgPath):
		gwKafkaDef.apply(sd, "")
		return true, false
	case strings.HasPrefix(pkgPath, "github.com/nats-io/nats.go"):
		applyQueueGW(sd, gwNATSDef, addQueueSink)
	case strings.HasPrefix(pkgPath, "github.com/rabbitmq/amqp091-go"):
		applyQueueGW(sd, gwRabbitDef, addQueueSink)
	case strings.HasPrefix(pkgPath, "github.com/riverqueue/river"):
		applyQueueGW(sd, gwRiverDef, addQueueSink)
		return false, true
	case strings.HasPrefix(pkgPath, "go.temporal.io/sdk"):
		applyQueueGW(sd, gwTemporalDef, addQueueSink)
	case scanutil.MatchAnyPrefix(pkgPath, []string{"google.golang.org/grpc", "connectrpc.com/connect"}):
		gwGRPCDef.apply(sd, "")
	}
	return false, false
}

func applyQueueGW(sd *autoScanData, def autoGatewayDef, withSink bool) {
	addAutoGateway(sd, def.id, def.kind, def.title, def.plain, "")
	if withSink && def.sinkName != "" {
		addAutoSink(sd, def.sinkName, def.sinkName, def.sinkPlain, "")
	}
}

var (
	httpRespSinkDef = autoGatewayDef{sinkName: "http:response", sinkPlain: "HTTP response emitted to caller"}

	tsManifestRules = []depGatewayRule{
		{[]string{"pg", "@kavachlabs/pg", "prisma", "@prisma/client", "drizzle-orm", "typeorm", "sequelize", "knex", "@mikro-orm/core"}, gwPostgresDef},
		{[]string{"ioredis", "@kavachlabs/ioredis", "redis", "bullmq"}, gwRedisDef},
		{[]string{"bullmq"}, gwBullMQDef},
		{[]string{"@temporalio/worker", "@temporalio/client"}, gwTemporalDef},
		{[]string{"kafkajs", "@kavachlabs/kafkajs"}, gwKafkaDef},
		{[]string{"nats"}, gwNATSDef},
		{[]string{"amqplib"}, gwRabbitDef},
		{[]string{"express", "fastify", "hono", "@nestjs/core", "@kavachlabs/http"}, httpRespSinkDef},
	}
	rustManifestRules = []depGatewayRule{
		{[]string{"sqlx", "diesel", "sea-orm", "tokio-postgres"}, gwPostgresDef},
		{[]string{"redis", "deadpool-redis"}, gwRedisDef},
		{[]string{"rdkafka"}, gwKafkaDef},
		{[]string{"async-nats"}, gwNATSDef},
		{[]string{"lapin"}, gwRabbitDef},
		{[]string{"tonic"}, autoGatewayDef{id: "gw_grpc", kind: "external", title: "gRPC", plain: "tonic RPC transport"}},
		{[]string{"axum", "actix-web"}, autoGatewayDef{sinkName: "http:response", sinkPlain: "HTTP response emitted by Rust server"}},
	}
	pyManifestRules = []depGatewayRule{
		{[]string{"sqlalchemy", "asyncpg", "psycopg", "psycopg-binary", "psycopg2", "psycopg2-binary", "django"}, gwPostgresDef},
		{[]string{"redis", "celery"}, gwRedisDef},
		{[]string{"celery"}, gwCeleryDef},
		{[]string{"aiokafka", "kafka-python", "confluent-kafka"}, gwKafkaDef},
		{[]string{"fastapi", "flask", "django"}, httpRespSinkDef},
	}
	rubyManifestRules = []depGatewayRule{
		{[]string{"activerecord", "pg"}, gwPostgresDef},
		{[]string{"redis", "sidekiq"}, gwRedisDef},
		{[]string{"sidekiq"}, gwSidekiqDef},
		{[]string{"karafka", "rdkafka"}, gwKafkaDef},
		{[]string{"rails", "sinatra"}, httpRespSinkDef},
	}
)

func depSet(deps []scanutil.ManifestDep) map[string]bool {
	m := make(map[string]bool, len(deps))
	for _, d := range deps {
		m[d.Name] = true
	}
	return m
}

func detectAutoManifestsFS(fsys fs.FS, sd *autoScanData) {
	if res, err := scanutil.ParseGoModFS(fsys, "go.mod"); err == nil {
		sd.language = "go"
		if res.Module != "" {
			if sd.service == "" {
				sd.service = scanutil.ServiceNameFromModule(res.Module)
			}
			if res.Module == "github.com/riverqueue/river" {
				gwRiverDef.apply(sd, "")
			}
		}
		for _, dep := range res.Deps {
			matchGoModuleGateway(sd, dep.Name, true)
		}
		return
	}
	if res, err := scanutil.ParsePackageJSONFS(fsys, "package.json"); err == nil {
		sd.language = "typescript"
		if sd.service == "" && res.Name != "" {
			sd.service = scanutil.SanitizeServiceName(res.Name)
		}
		applyDepSetRules(sd, depSet(res.Deps), tsManifestRules)
		return
	}
	if res, err := scanutil.ParseCargoTomlFS(fsys, "Cargo.toml"); err == nil {
		sd.language = "rust"
		applyDepSetRules(sd, depSet(res.Deps), rustManifestRules)
		return
	}
	if res, err := scanutil.ParsePyprojectTomlFS(fsys, "pyproject.toml"); err == nil {
		sd.language = "python"
		applyDepSetRules(sd, depSet(res.Deps), pyManifestRules)
		return
	}
	if res, err := scanutil.ParseRequirementsTxtFS(fsys, "requirements.txt"); err == nil {
		sd.language = "python"
		applyDepSetRules(sd, depSet(res.Deps), pyManifestRules)
		return
	}
	if res, err := scanutil.ParseGemfileFS(fsys, "Gemfile"); err == nil {
		sd.language = "ruby"
		applyDepSetRules(sd, depSet(res.Deps), rubyManifestRules)
	}
}

type autoSourceBuckets struct {
	goFiles   []string
	tsFiles   []string
	rustFiles []string
	pyFiles   []string
	rbFiles   []string
}

func collectAutoSourceBucketsFS(fsys fs.FS) (*autoSourceBuckets, error) {
	b := &autoSourceBuckets{}
	err := fs.WalkDir(fsys, ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if rel == "." {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			if rel != "." && scanutil.ShouldSkipAutoDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)
		switch {
		case strings.HasSuffix(lower, ".go") && !scanutil.IsTestHelperFileName(lower):
			b.goFiles = append(b.goFiles, rel)
		case scanutil.IsTSSourceFile(name):
			b.tsFiles = append(b.tsFiles, rel)
		case strings.HasSuffix(lower, ".rs") && !scanutil.IsTestHelperFileName(lower):
			b.rustFiles = append(b.rustFiles, rel)
		case strings.HasSuffix(lower, ".py") && !scanutil.IsTestHelperFileName(lower):
			b.pyFiles = append(b.pyFiles, rel)
		case strings.HasSuffix(lower, ".rb") && !scanutil.IsTestHelperFileName(lower):
			b.rbFiles = append(b.rbFiles, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(b.goFiles)
	sort.Strings(b.tsFiles)
	sort.Strings(b.rustFiles)
	sort.Strings(b.pyFiles)
	sort.Strings(b.rbFiles)
	return b, nil
}

func parseAutoInvariantsYAML(path string) ([]AutoInvariant, error) {
	invFile, err := kconfig.LoadInvariants(path)
	if err != nil {
		return nil, err
	}
	return convertConfigInvariants(invFile), nil
}

func parseAutoInvariantsBytes(data []byte) ([]AutoInvariant, error) {
	invFile, err := kconfig.ParseInvariants(data)
	if err != nil {
		return nil, err
	}
	return convertConfigInvariants(invFile), nil
}

func convertConfigInvariants(invFile *kconfig.InvariantsFile) []AutoInvariant {
	out := make([]AutoInvariant, 0, len(invFile.Invariants))
	for _, r := range invFile.Invariants {
		out = append(out, AutoInvariant{
			Name: r.Name, Kind: r.Kind, Sink: r.Sink,
			Sinks: append([]string(nil), r.Sinks...), Key: r.Key, Field: r.Field,
		})
	}
	return out
}
