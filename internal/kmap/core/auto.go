package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/kavachlabs/kavach/internal/kconfig"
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
	id         string
	name       string
	kind       string // http, kafka, grpc, queue, handler
	file       string
	code       string
	readsDB    bool
	writesDB   bool
	usesRedis  bool
	usesKafkaP bool
	usesQueue  bool
	usesHTTP   bool
	exported   bool
	directIO   bool
	txOverload bool
	topics     []string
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
	return autoSpecFromFS(os.DirFS(absDir), opts, cleanAutoName(filepath.Base(absDir)))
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

	// Single-pass fs.WalkDir to collect Go, TS/JS, Rust, Python, and Ruby files.
	buckets, err := collectAutoSourceBucketsFS(fsys)
	if err != nil {
		return nil, err
	}
	if err := scanAutoGoFilesFS(fsys, buckets.goFiles, sd); err != nil {
		return nil, err
	}
	if err := scanAutoTSFilesFS(fsys, buckets.tsFiles, sd); err != nil {
		return nil, err
	}
	if err := scanAutoRustFilesFS(fsys, buckets.rustFiles, sd); err != nil {
		return nil, err
	}
	if err := scanAutoPythonFilesFS(fsys, buckets.pyFiles, sd); err != nil {
		return nil, err
	}
	if err := scanAutoRubyFilesFS(fsys, buckets.rbFiles, sd); err != nil {
		return nil, err
	}

	// Load declarative invariants from explicit options or fs.FS .kavach/invariants.yaml.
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
	// Strip derived Links so map.json stays clean and minimal; LoadSpec rebuilds them.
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

func applyExtractedDrivers(sd *autoScanData, drivers []ExtractedDriver) {
	for _, d := range drivers {
		if sd.language == "" && d.Language != "" {
			sd.language = strings.ToLower(d.Language)
		}
		nameLower := strings.ToLower(d.Name + " " + d.Adapter)
		switch strings.ToLower(d.Category) {
		case "database":
			addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", "")
		case "cache":
			addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", "")
		case "queue":
			switch {
			case isKafkaDriverName(nameLower):
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Event stream consumer & producer", "")
			case strings.Contains(nameLower, "nats"):
				addAutoGateway(sd, "gw_nats", "external", "Message Queue (NATS)", "NATS / JetStream messaging stream", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			case strings.Contains(nameLower, "amqp") || strings.Contains(nameLower, "rabbit") || strings.Contains(nameLower, "lapin"):
				addAutoGateway(sd, "gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "AMQP message broker", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			case strings.Contains(nameLower, "river"):
				addAutoGateway(sd, "gw_queue", "state", "Job Queue (River)", "PostgreSQL-backed transactional job queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Transactional job enqueue (River)", "")
			case strings.Contains(nameLower, "bullmq"):
				addAutoGateway(sd, "gw_queue", "external", "Job Queue (BullMQ)", "Redis-backed job queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job queue enqueue (BullMQ)", "")
			case strings.Contains(nameLower, "temporal"):
				addAutoGateway(sd, "gw_queue", "external", "Workflow Queue (Temporal)", "Temporal workflow & activity task queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Workflow task enqueue (Temporal)", "")
			case strings.Contains(nameLower, "sidekiq"):
				addAutoGateway(sd, "gw_queue", "external", "Job Queue (Sidekiq)", "Redis-backed background job queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Background job enqueue (Sidekiq)", "")
			case strings.Contains(nameLower, "celery"):
				addAutoGateway(sd, "gw_queue", "external", "Job Queue (Celery)", "Distributed background task queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Background task enqueue (Celery)", "")
			default:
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
			if strings.Contains(nameLower, "reqwest") || strings.Contains(nameLower, "httpx") || strings.Contains(nameLower, "fetch") {
				addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP API calls", "")
			}
		}
	}
}

func isKafkaDriverName(nameLower string) bool {
	return strings.Contains(nameLower, "kafka") ||
		strings.Contains(nameLower, "franz-go") ||
		strings.Contains(nameLower, "sarama") ||
		strings.Contains(nameLower, "kavachkgo")
}

func detectAutoManifestsFS(fsys fs.FS, sd *autoScanData) {
	if data, err := fs.ReadFile(fsys, "go.mod"); err == nil {
		sd.language = "go"
		text := string(data)
		for _, line := range strings.Split(text, "\n") {
			t := strings.TrimSpace(line)
			if t == "" || strings.HasPrefix(t, "//") {
				continue
			}
			if strings.HasPrefix(t, "module ") {
				fields := strings.Fields(t)
				if len(fields) >= 2 {
					modPath := strings.Trim(fields[1], `"`)
					if sd.service == "" {
						parts := strings.Split(modPath, "/")
						sd.service = cleanAutoName(parts[len(parts)-1])
					}
					if modPath == "github.com/riverqueue/river" {
						addAutoGateway(sd, "gw_queue", "state", "Job Queue (River)", "PostgreSQL-backed transactional job queue", "")
						addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Transactional job enqueue (River)", "")
					}
				}
				continue
			}
			if strings.Contains(line, "// indirect") {
				continue
			}
			switch {
			case strings.Contains(t, "github.com/jackc/pgx") || strings.Contains(t, "gorm.io/gorm") || strings.Contains(t, "gorm.io/driver/postgres") ||
				strings.Contains(t, "entgo.io/ent") || strings.Contains(t, "github.com/jmoiron/sqlx") || strings.Contains(t, "ClickHouse/clickhouse-go"):
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL database driver", "")
			case strings.Contains(t, "github.com/redis/go-redis") || strings.Contains(t, "github.com/go-redis/redis"):
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Cache / coordination state (go-redis)", "")
			case strings.Contains(t, "github.com/twmb/franz-go") || strings.Contains(t, "github.com/segmentio/kafka-go") ||
				strings.Contains(t, "github.com/IBM/sarama") || strings.Contains(t, "github.com/Shopify/sarama") ||
				strings.Contains(t, "github.com/confluentinc/confluent-kafka-go"):
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Event stream consumer & producer", "")
			case strings.Contains(t, "github.com/nats-io/nats.go"):
				addAutoGateway(sd, "gw_nats", "external", "Message Queue (NATS)", "NATS JetStream / messaging", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			case strings.Contains(t, "github.com/rabbitmq/amqp091-go"):
				addAutoGateway(sd, "gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "AMQP broker", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			case strings.Contains(t, "github.com/riverqueue/river"):
				addAutoGateway(sd, "gw_queue", "state", "Job Queue (River)", "PostgreSQL-backed transactional job queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Transactional job enqueue (River)", "")
			case strings.Contains(t, "go.temporal.io/sdk"):
				addAutoGateway(sd, "gw_queue", "external", "Workflow Queue (Temporal)", "Temporal workflow & activity task queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Workflow task enqueue (Temporal)", "")
			case strings.Contains(t, "google.golang.org/grpc") || strings.Contains(t, "connectrpc.com/connect"):
				addAutoGateway(sd, "gw_grpc", "external", "gRPC / Connect", "RPC transport", "")
			}
		}
		return
	}
	if data, err := fs.ReadFile(fsys, "package.json"); err == nil {
		sd.language = "typescript"
		var pkg struct {
			Name                 string            `json:"name"`
			Dependencies         map[string]string `json:"dependencies"`
			PeerDependencies     map[string]string `json:"peerDependencies"`
			OptionalDependencies map[string]string `json:"optionalDependencies"`
		}
		if json.Unmarshal(data, &pkg) == nil {
			if sd.service == "" && pkg.Name != "" {
				sd.service = cleanAutoName(pkg.Name)
			}
			// Exclude devDependencies so frontend/test-only deps do not pollute backend gateways.
			prod := map[string]bool{}
			for _, m := range []map[string]string{pkg.Dependencies, pkg.PeerDependencies, pkg.OptionalDependencies} {
				for k := range m {
					prod[k] = true
				}
			}
			if prod["pg"] || prod["@kavachlabs/pg"] || prod["prisma"] || prod["@prisma/client"] || prod["drizzle-orm"] ||
				prod["typeorm"] || prod["sequelize"] || prod["knex"] || prod["@mikro-orm/core"] {
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL database client", "")
			}
			if prod["ioredis"] || prod["@kavachlabs/ioredis"] || prod["redis"] || prod["bullmq"] {
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache & coordination client", "")
			}
			if prod["bullmq"] {
				addAutoGateway(sd, "gw_queue", "external", "Job Queue (BullMQ)", "Redis-backed job queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job queue enqueue (BullMQ)", "")
			}
			if prod["@temporalio/worker"] || prod["@temporalio/client"] {
				addAutoGateway(sd, "gw_queue", "external", "Workflow Queue (Temporal)", "Temporal TypeScript workflow queue", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Workflow task enqueue (Temporal)", "")
			}
			if prod["kafkajs"] || prod["@kavachlabs/kafkajs"] {
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "kafkajs client", "")
			}
			if prod["nats"] {
				addAutoGateway(sd, "gw_nats", "external", "Message Queue (NATS)", "NATS messaging client", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			}
			if prod["amqplib"] {
				addAutoGateway(sd, "gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "amqplib client", "")
				addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
			}
			if prod["express"] || prod["fastify"] || prod["hono"] || prod["@nestjs/core"] || prod["@kavachlabs/http"] {
				addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
			}
		}
		return
	}
	if data, err := fs.ReadFile(fsys, "Cargo.toml"); err == nil {
		sd.language = "rust"
		prodText := extractCargoProdDepsText(string(data))
		if strings.Contains(prodText, "sqlx") || strings.Contains(prodText, "diesel") || strings.Contains(prodText, "sea-orm") || strings.Contains(prodText, "tokio-postgres") {
			addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "Rust SQL database pool", "")
		}
		if strings.Contains(prodText, "redis") || strings.Contains(prodText, "deadpool-redis") {
			addAutoGateway(sd, "gw_redis", "state", "Redis", "Rust Redis client", "")
		}
		if strings.Contains(prodText, "rdkafka") {
			addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "rdkafka client", "")
		}
		if strings.Contains(prodText, "async-nats") {
			addAutoGateway(sd, "gw_nats", "external", "Message Queue (NATS)", "async-nats client", "")
			addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
		}
		if strings.Contains(prodText, "lapin") {
			addAutoGateway(sd, "gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "lapin AMQP client", "")
			addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Queue / message publish output", "")
		}
		if strings.Contains(prodText, "tonic") {
			addAutoGateway(sd, "gw_grpc", "external", "gRPC", "tonic RPC transport", "")
		}
		if strings.Contains(prodText, "axum") || strings.Contains(prodText, "actix-web") {
			addAutoSink(sd, "http:response", "http:response", "HTTP response emitted by Rust server", "")
		}
		return
	}
	if data, err := readFirstManifestFS(fsys, "pyproject.toml", "requirements.txt"); err == nil {
		sd.language = "python"
		lower := strings.ToLower(string(data))
		if strings.Contains(lower, "sqlalchemy") || strings.Contains(lower, "asyncpg") || strings.Contains(lower, "psycopg") || strings.Contains(lower, "django") {
			addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "Python SQL / ORM store", "")
		}
		if strings.Contains(lower, "redis") || strings.Contains(lower, "celery") {
			addAutoGateway(sd, "gw_redis", "state", "Redis", "Python Redis / Celery backend", "")
		}
		if strings.Contains(lower, "celery") {
			addAutoGateway(sd, "gw_queue", "external", "Job Queue (Celery)", "Distributed background task queue", "")
			addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Background task enqueue (Celery)", "")
		}
		if strings.Contains(lower, "aiokafka") || strings.Contains(lower, "kafka-python") || strings.Contains(lower, "confluent-kafka") || strings.Contains(lower, "confluent_kafka") {
			addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Python Kafka client", "")
		}
		if strings.Contains(lower, "fastapi") || strings.Contains(lower, "flask") || strings.Contains(lower, "django") {
			addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
		}
		return
	}
	if data, err := fs.ReadFile(fsys, "Gemfile"); err == nil {
		sd.language = "ruby"
		lower := strings.ToLower(string(data))
		if strings.Contains(lower, "activerecord") || strings.Contains(lower, "pg") {
			addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "ActiveRecord / PG store", "")
		}
		if strings.Contains(lower, "redis") || strings.Contains(lower, "sidekiq") {
			addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis / Sidekiq coordination", "")
		}
		if strings.Contains(lower, "sidekiq") {
			addAutoGateway(sd, "gw_queue", "external", "Job Queue (Sidekiq)", "Redis-backed background job queue", "")
			addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Background job enqueue (Sidekiq)", "")
		}
		if strings.Contains(lower, "karafka") || strings.Contains(lower, "rdkafka") {
			addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Karafka Kafka consumer/producer", "")
		}
		if strings.Contains(lower, "rails") || strings.Contains(lower, "sinatra") {
			addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
		}
	}
}

func extractCargoProdDepsText(src string) string {
	var b strings.Builder
	section := ""
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if idx := strings.IndexByte(trimmed, '#'); idx >= 0 {
			trimmed = strings.TrimSpace(trimmed[:idx])
		}
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section = strings.ToLower(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
			continue
		}
		if strings.Contains(section, "dev-dependencies") || strings.Contains(section, "build-dependencies") {
			continue
		}
		if section == "dependencies" || section == "workspace.dependencies" ||
			strings.HasSuffix(section, ".dependencies") ||
			strings.HasPrefix(section, "dependencies.") ||
			strings.HasPrefix(section, "workspace.dependencies.") {
			b.WriteString(section)
			b.WriteByte(' ')
			b.WriteString(trimmed)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func readFirstManifestFS(fsys fs.FS, paths ...string) ([]byte, error) {
	for _, p := range paths {
		if data, err := fs.ReadFile(fsys, p); err == nil {
			return data, nil
		}
	}
	return nil, fs.ErrNotExist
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
			if rel != "." && autoSkipDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		lower := strings.ToLower(name)
		switch {
		case strings.HasSuffix(lower, ".go") && !isTestHelperFileName(lower):
			b.goFiles = append(b.goFiles, rel)
		case isAutoTSFile(name):
			b.tsFiles = append(b.tsFiles, rel)
		case strings.HasSuffix(lower, ".rs") && !isTestHelperFileName(lower):
			b.rustFiles = append(b.rustFiles, rel)
		case strings.HasSuffix(lower, ".py") && !isTestHelperFileName(lower):
			b.pyFiles = append(b.pyFiles, rel)
		case strings.HasSuffix(lower, ".rb") && !isTestHelperFileName(lower):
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

func isGeneratedGoSource(src []byte) bool {
	head := src
	if len(head) > 512 {
		head = head[:512]
	}
	return bytes.Contains(head, []byte("Code generated")) && bytes.Contains(head, []byte("DO NOT EDIT"))
}

func scanAutoGoFilesFS(fsys fs.FS, files []string, sd *autoScanData) error {
	if len(files) == 0 {
		return nil
	}
	if sd.language == "" {
		sd.language = "go"
	}

	routeSeen := map[string]bool{}
	consumeTopics := map[string]string{}
	produceTopics := map[string]string{}
	allTopics := map[string]string{}

	for _, rel := range files {
		src, err := fs.ReadFile(fsys, rel)
		if err != nil || isGeneratedGoSource(src) {
			continue
		}
		fset := token.NewFileSet()
		f, parseErr := parser.ParseFile(fset, rel, src, 0)
		if parseErr != nil {
			continue
		}
		sd.files++
		rel = filepath.ToSlash(rel)

		imports := map[string]string{}
		fileHasKafkaImport := false
		fileHasRiverImport := false
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			var alias string
			if imp.Name != nil {
				alias = imp.Name.Name
			} else {
				parts := strings.Split(p, "/")
				alias = parts[len(parts)-1]
				if len(alias) >= 2 && alias[0] == 'v' && IsDigits(alias[1:]) && len(parts) >= 2 {
					alias = parts[len(parts)-2]
				}
				if i := strings.LastIndexByte(alias, '-'); i >= 0 {
					alias = alias[i+1:]
				}
			}
			if alias != "" && alias != "_" && alias != "." {
				imports[alias] = p
			}
			switch {
			case p == "database/sql" || strings.HasPrefix(p, "github.com/jackc/pgx") || strings.HasPrefix(p, "gorm.io/") || strings.HasPrefix(p, "github.com/jmoiron/sqlx") || strings.HasPrefix(p, "entgo.io/ent"):
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", "")
			case strings.HasPrefix(p, "github.com/redis/go-redis") || strings.HasPrefix(p, "github.com/go-redis/redis"):
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", "")
			case isGoKafkaImportPath(p):
				fileHasKafkaImport = true
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", "")
			case strings.HasPrefix(p, "github.com/nats-io/nats.go"):
				addAutoGateway(sd, "gw_nats", "external", "Message Queue (NATS)", "NATS / JetStream messaging", "")
			case strings.HasPrefix(p, "github.com/rabbitmq/amqp091-go"):
				addAutoGateway(sd, "gw_rabbitmq", "external", "Message Queue (RabbitMQ)", "AMQP broker", "")
			case strings.HasPrefix(p, "github.com/riverqueue/river"):
				fileHasRiverImport = true
				addAutoGateway(sd, "gw_queue", "state", "Job Queue (River)", "PostgreSQL-backed transactional job queue", "")
			case strings.HasPrefix(p, "go.temporal.io/sdk"):
				addAutoGateway(sd, "gw_queue", "external", "Workflow Queue (Temporal)", "Temporal workflow & activity task queue", "")
			case strings.HasPrefix(p, "google.golang.org/grpc") || strings.HasPrefix(p, "connectrpc.com/connect"):
				addAutoGateway(sd, "gw_grpc", "external", "gRPC / Connect", "RPC transport", "")
			}
		}

		type parsedGoFunc struct {
			h          autoHandler
			rawName    string
			recvType   string
			isExported bool
			hasRecv    bool
			hasCtx     bool
			pureErr    bool
			directIO   bool
			callees    []string
		}
		var fileFuncs []parsedGoFunc

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Name == nil {
				continue
			}
			startLine := fset.Position(fn.Pos()).Line
			endLine := fset.Position(fn.End()).Line
			fnCode := fmt.Sprintf("%s:%d-%d", rel, startLine, endLine)
			fnName := autoFuncName(fn)
			recvType := autoFuncReceiverType(fn)
			hasRecv := recvType != ""
			hasCtx := hasGoContextParam(fn)
			pureErr := isPureErrorHelperFunc(fn)
			isExported := fn.Name.IsExported()

			hKind := classifyAutoHandler(fn, rel, fileHasKafkaImport || sd.gateways["gw_kafka"] != nil)
			h := autoHandler{
				name: fnName,
				kind: hKind,
				file: rel,
				code: fnCode,
			}
			if !pureErr && hasRecv && hasCtx && (fileHasRiverImport || sd.gateways["gw_queue"] != nil) && isQueueWorkerEntryMethod(fn.Name.Name) {
				h.usesQueue = true
			}

			var callees []string
			if fn.Body != nil {
				recvIdent := autoFuncReceiverIdent(fn)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.CompositeLit:
						if sel, ok := x.Type.(*ast.SelectorExpr); ok {
							if id, ok := sel.X.(*ast.Ident); ok && strings.HasPrefix(imports[id.Name], "github.com/twmb/franz-go") && sel.Sel.Name == "Record" {
								if topic := autoStructStringField(x, "Topic"); topic != "" {
									ref := fmt.Sprintf("%s:%d", rel, fset.Position(x.Pos()).Line)
									produceTopics[topic] = ref
									allTopics[topic] = ref
									h.usesKafkaP = true
									h.topics = append(h.topics, topic)
								}
							}
						}
					case *ast.CallExpr:
						sel, ok := x.Fun.(*ast.SelectorExpr)
						if !ok {
							if id, ok := x.Fun.(*ast.Ident); ok {
								callees = append(callees, id.Name)
							}
							return true
						}
						method := sel.Sel.Name
						line := fset.Position(x.Pos()).Line
						ref := fmt.Sprintf("%s:%d", rel, line)
						if hasRecv && recvIdent != "" {
							if id, ok := sel.X.(*ast.Ident); ok && id.Name == recvIdent {
								callees = append(callees, recvType+"."+method)
							}
						}

						var pkgPath string
						if id, ok := sel.X.(*ast.Ident); ok {
							pkgPath = imports[id.Name]
							switch {
							case (pkgPath == "database/sql" && (method == "Open" || method == "OpenDB")) ||
								(strings.HasPrefix(pkgPath, "github.com/jackc/pgx") && (method == "New" || method == "NewWithConfig" || method == "Connect")) ||
								(strings.HasPrefix(pkgPath, "gorm.io/") && (method == "Open" || method == "New")):
								addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
							case strings.HasPrefix(pkgPath, "github.com/redis/go-redis") && strings.HasPrefix(method, "New"):
								addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
							case strings.HasPrefix(pkgPath, "github.com/twmb/franz-go") && method == "ConsumeTopics":
								for _, arg := range x.Args {
									if s, ok := autoStringLit(arg); ok && s != "" {
										consumeTopics[s] = ref
										allTopics[s] = ref
									}
								}
							case strings.HasPrefix(pkgPath, "github.com/twmb/franz-go") && method == "DefaultProduceTopic":
								for _, arg := range x.Args {
									if s, ok := autoStringLit(arg); ok && s != "" {
										produceTopics[s] = ref
										allTopics[s] = ref
									}
								}
							case pkgPath == "net/http" && (method == "Get" || method == "Post" || method == "Do"):
								addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP API calls", ref)
								h.usesHTTP = true
							}
						}

						if httpMethod, ok := autoRouteMethods[method]; ok && len(x.Args) >= 2 {
							if pattern, ok := autoStringLit(x.Args[0]); ok && strings.HasPrefix(pattern, "/") {
								key := httpMethod + " " + pattern
								if !routeSeen[key] {
									routeSeen[key] = true
									sd.routes = append(sd.routes, autoRoute{
										method:  httpMethod,
										path:    pattern,
										handler: autoHandlerArg(x.Args),
										code:    ref,
									})
								}
								addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
							}
						}

						switch method {
						case "Query", "QueryRow", "QueryContext", "QueryRowContext", "Find", "First", "Take", "Count", "Raw", "Select", "GetContext":
							h.readsDB = true
							addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
						case "Exec", "ExecContext", "Create", "Save", "Update", "Updates", "Delete", "NamedExec", "NamedExecContext":
							h.writesDB = true
							addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
							addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
						}

						recvLower := strings.ToLower(autoExprString(sel.X))
						if strings.Contains(recvLower, "redis") || strings.Contains(recvLower, "rdb") || strings.Contains(recvLower, "cache") || method == "ZAdd" || method == "SetNX" || method == "HGetAll" {
							switch method {
							case "Get", "Set", "SetNX", "HGet", "HSet", "HGetAll", "Del", "Incr", "IncrBy", "SAdd", "SIsMember", "ZAdd", "ZRem", "ZRange", "Exists", "Expire", "Pipeline", "TxPipeline", "Eval":
								h.usesRedis = true
								addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
							}
						}

						if fileHasKafkaImport || looksLikeKafkaReceiver(recvLower) {
							switch method {
							case "Produce", "ProduceSync", "WriteMessages", "SendMessage":
								h.usesKafkaP = true
								addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
							case "PollFetches", "FetchMessage", "ConsumeClaim":
								addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
							}
						}
						if !pureErr && !isErrorHelperPkg(pkgPath, recvLower) && (fileHasRiverImport || sd.gateways["gw_queue"] != nil) {
							switch method {
							case "Insert", "InsertTx", "InsertMany", "InsertManyTx", "InsertManyFast", "InsertManyFastTx",
								"Enqueue", "ExecuteWorkflow", "SignalWorkflow",
								"JobInsertMany", "JobInsertFastMany", "JobInsertUniqueMany",
								"JobCompleteMany", "JobSetStateIfRunning", "JobSetStateIfRunningMany",
								"JobRescueMany", "JobCancel", "JobRetry", "JobDelete", "JobDeleteMany", "JobDeleteBefore", "JobUpdate":
								h.usesQueue = true
								addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job / message queue enqueue", ref)
							}
						}

						if len(x.Args) >= 2 && (fileHasKafkaImport || sd.gateways["gw_kafka"] != nil) {
							if envKey, ok := autoStringLit(x.Args[0]); ok && strings.Contains(strings.ToUpper(envKey), "TOPIC") {
								if defVal, ok := autoStringLit(x.Args[1]); ok && autoLooksLikeTopic(defVal) {
									upperKey := strings.ToUpper(envKey)
									allTopics[defVal] = ref
									if strings.Contains(upperKey, "CONSUME") || strings.Contains(upperKey, "INPUT") || strings.Contains(upperKey, "INCOMING") {
										consumeTopics[defVal] = ref
									} else {
										produceTopics[defVal] = ref
									}
								}
							}
						}
					}
					return true
				})
			}

			fileFuncs = append(fileFuncs, parsedGoFunc{
				h:          h,
				rawName:    fn.Name.Name,
				recvType:   recvType,
				isExported: isExported,
				hasRecv:    hasRecv,
				hasCtx:     hasCtx,
				pureErr:    pureErr,
				directIO:   h.writesDB || h.readsDB || h.usesQueue || h.usesKafkaP || h.usesRedis,
				callees:    callees,
			})
		}

		// Propagate DB/queue/gateway effects across same-file call chains so exported
		// entrypoints (e.g. Client.Insert -> validateParamsAndInsertMany -> insertMany)
		// inherit the effects of their private helper delegates.
		funcByName := make(map[string]int, len(fileFuncs))
		for i := range fileFuncs {
			funcByName[fileFuncs[i].h.name] = i
		}
		for changed := true; changed; {
			changed = false
			for i := range fileFuncs {
				if fileFuncs[i].pureErr {
					continue
				}
				for _, cname := range fileFuncs[i].callees {
					j, ok := funcByName[cname]
					if !ok || j == i {
						continue
					}
					src := &fileFuncs[j].h
					dst := &fileFuncs[i].h
					if src.readsDB && !dst.readsDB {
						dst.readsDB = true
						changed = true
					}
					if src.writesDB && !dst.writesDB {
						dst.writesDB = true
						changed = true
					}
					if src.usesRedis && !dst.usesRedis {
						dst.usesRedis = true
						changed = true
					}
					if src.usesQueue && !dst.usesQueue {
						dst.usesQueue = true
						changed = true
					}
					if src.usesKafkaP && !dst.usesKafkaP {
						dst.usesKafkaP = true
						changed = true
					}
					if src.usesHTTP && !dst.usesHTTP {
						dst.usesHTTP = true
						changed = true
					}
				}
			}
		}

		// Track private helper methods already represented by an exported entrypoint
		// on the same receiver (excluding Start/Stop lifecycle wrappers).
		delegatedToExported := map[string]bool{}
		for i := range fileFuncs {
			pf := &fileFuncs[i]
			if !pf.isExported || isLifecycleMethodName(pf.rawName) {
				continue
			}
			for _, cname := range pf.callees {
				if j, ok := funcByName[cname]; ok && !fileFuncs[j].isExported {
					delegatedToExported[cname] = true
				}
			}
		}
		for changed := true; changed; {
			changed = false
			for i := range fileFuncs {
				if !delegatedToExported[fileFuncs[i].h.name] {
					continue
				}
				for _, cname := range fileFuncs[i].callees {
					if j, ok := funcByName[cname]; ok && !fileFuncs[j].isExported && !delegatedToExported[cname] {
						delegatedToExported[cname] = true
						changed = true
					}
				}
			}
		}

		for i := range fileFuncs {
			pf := &fileFuncs[i]
			h := pf.h
			if h.kind != "" {
				sd.handlers = append(sd.handlers, h)
				continue
			}
			if pf.rawName == "main" || pf.rawName == "init" || pf.pureErr || isTestHelperPath(rel) {
				continue
			}
			if !h.writesDB && !h.readsDB && !h.usesQueue {
				continue
			}
			if isLifecycleMethodName(pf.rawName) {
				continue
			}
			if !pf.isExported {
				if delegatedToExported[h.name] || !pf.hasRecv || !pf.hasCtx || !pf.directIO {
					continue
				}
			}
			fb := h
			fb.exported = pf.isExported
			fb.directIO = pf.directIO
			if strings.HasSuffix(pf.rawName, "Tx") {
				nonTx := strings.TrimSuffix(h.name, "Tx")
				if _, hasSibling := funcByName[nonTx]; hasSibling {
					fb.txOverload = true
				}
			}
			if fb.usesQueue {
				fb.kind = "queue"
			} else {
				fb.kind = "handler"
			}
			if !isNoiseAutoHandler(fb) {
				sd.fallbackHandlers = append(sd.fallbackHandlers, fb)
			}
		}
	}

	if _, hasKafka := sd.gateways["gw_kafka"]; hasKafka {
		if len(produceTopics) == 0 && len(allTopics) > 0 {
			for t, ref := range allTopics {
				produceTopics[t] = ref
			}
		}
		for _, topic := range autoSortedMapKeys(produceTopics) {
			sinkName := "kafka:" + topic
			addAutoSink(sd, sinkName, sinkName, "Kafka produce topic "+topic, produceTopics[topic])
		}
		if len(produceTopics) == 0 {
			addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", "")
		}
		for _, topic := range autoSortedMapKeys(consumeTopics) {
			sd.routes = append(sd.routes, autoRoute{
				method: "KAFKA",
				path:   topic,
				code:   consumeTopics[topic],
			})
		}
	}

	return nil
}

func buildAutoSpec(sd *autoScanData, opts AutoOptions) *Spec {
	title := opts.Title
	if title == "" {
		title = sd.service + " topology"
	}

	spec := &Spec{
		Version: 1,
		Title:   title,
		Summary: fmt.Sprintf("Auto-generated Day-0 topology for %s (%s, %d source files scanned)", sd.service, orUnknown(sd.language), sd.files),
		Service: sd.service,
		Groups: []Group{
			{ID: "entries", Title: "Inputs & Entrypoints", Plain: "HTTP routes, Kafka topics, and service entrypoints", CodeBase: opts.CodeBase},
			{ID: "handlers", Title: "Handlers & Processors", Plain: "Domain request handlers and event processors", CodeBase: opts.CodeBase},
			{ID: "gateways", Title: "Data Stores & Dependencies", Plain: "External databases, caches, and RPC gateways intercepted on replay", CodeBase: opts.CodeBase},
			{ID: "sinks", Title: "Outputs & Sinks", Plain: "Durable side effects captured and asserted on every step", CodeBase: opts.CodeBase},
		},
	}

	nodeSet := map[string]bool{}
	addNode := func(n Node) string {
		if nodeSet[n.ID] {
			return n.ID
		}
		nodeSet[n.ID] = true
		spec.Nodes = append(spec.Nodes, n)
		return n.ID
	}

	edgeSet := map[string]bool{}
	addEdge := func(from, to, kind, label string) {
		if from == "" || to == "" || !nodeSet[from] || !nodeSet[to] || from == to {
			return
		}
		key := from + "\x00" + to + "\x00" + kind
		if edgeSet[key] {
			return
		}
		edgeSet[key] = true
		spec.Edges = append(spec.Edges, Edge{From: from, To: to, Kind: kind, Label: label, Auto: true})
	}

	// 1. Entrypoint nodes (cap at 12 for crisp canvas readability).
	var entryIDs []string
	entryHandlerTarget := map[string]string{}
	sort.Slice(sd.routes, func(i, j int) bool {
		if sd.routes[i].method != sd.routes[j].method {
			return sd.routes[i].method < sd.routes[j].method
		}
		return sd.routes[i].path < sd.routes[j].path
	})
	for i, r := range sd.routes {
		if i >= 12 {
			break
		}
		id := makeAutoID("in", r.method+"_"+r.path)
		var code []string
		if r.code != "" {
			code = []string{r.code}
		}
		if r.method == "KAFKA" {
			source := "kafka:" + r.path
			addNode(Node{
				ID:    id,
				Group: "entries",
				Kind:  "entry",
				Title: source,
				Plain: "Inbound Kafka topic " + r.path,
				Code:  code,
				Match: []Rule{{On: "input", Source: source}},
				Auto:  true,
			})
		} else {
			label := r.method + " " + r.path
			source := "http:" + label
			addNode(Node{
				ID:    id,
				Group: "entries",
				Kind:  "entry",
				Title: label,
				Plain: "Inbound HTTP route " + label,
				Code:  code,
				Match: []Rule{{On: "input", Source: source}},
				Auto:  true,
			})
			if r.handler != "" {
				entryHandlerTarget[id] = r.handler
			}
		}
		entryIDs = append(entryIDs, id)
	}
	if len(entryIDs) == 0 {
		source, plain := primaryAutoEntrypoint(sd)
		id := addNode(Node{
			ID:    "in_primary",
			Group: "entries",
			Kind:  "entry",
			Title: source,
			Plain: plain,
			Match: []Rule{{On: "input", Source: source}},
			Auto:  true,
		})
		entryIDs = append(entryIDs, id)
	}

	// Ensure any sinks referenced by explicit invariants exist in sd.sinks before ranking/building.
	for _, inv := range sd.invariants {
		if inv.Sink != "" {
			addAutoSink(sd, inv.Sink, inv.Sink, "Output sink guarded by "+inv.Name, "")
		}
		for _, s := range inv.Sinks {
			if s != "" {
				addAutoSink(sd, s, s, "Output sink guarded by "+inv.Name, "")
			}
		}
	}

	// Extract 5-source Visual Invariants + declarative invariants before handler ranking
	// so handlers connected to invariants are prioritized.
	synthesizedInvs, totalInvs := extractVisualInvariants(sd, opts)

	// 2. Strip telemetry/hook/middleware/test-helper noise and rank remaining domain handlers.
	domainHandlers := make([]autoHandler, 0, len(sd.handlers))
	for _, h := range sd.handlers {
		if isNoiseAutoHandler(h) {
			continue
		}
		domainHandlers = append(domainHandlers, h)
	}
	if len(domainHandlers) == 0 && len(sd.fallbackHandlers) > 0 {
		for _, h := range sd.fallbackHandlers {
			if isNoiseAutoHandler(h) {
				continue
			}
			domainHandlers = append(domainHandlers, h)
		}
	}
	invBonusByHandler := map[int]int{}
	for idx, h := range domainHandlers {
		for _, inv := range synthesizedInvs {
			if handlerMatchesInvariant(h, inv) {
				invBonusByHandler[idx] += 5
			}
		}
	}
	routeTargetNames := map[string]bool{}
	for _, tgt := range entryHandlerTarget {
		routeTargetNames[tgt] = true
		if dot := strings.LastIndexByte(tgt, '.'); dot >= 0 {
			routeTargetNames[tgt[dot+1:]] = true
		}
	}
	scores := make([]int, len(domainHandlers))
	orderIdx := make([]int, len(domainHandlers))
	for i, h := range domainHandlers {
		orderIdx[i] = i
		sc := handlerScore(h) + invBonusByHandler[i]
		if routeTargetNames[h.name] {
			sc += 2
		} else if dot := strings.LastIndexByte(h.name, '.'); dot >= 0 && routeTargetNames[h.name[dot+1:]] {
			sc += 2
		}
		scores[i] = sc
	}
	sort.SliceStable(orderIdx, func(i, j int) bool {
		a, b := orderIdx[i], orderIdx[j]
		if scores[a] != scores[b] {
			return scores[a] > scores[b]
		}
		return domainHandlers[a].name < domainHandlers[b].name
	})

	maxHandlers := opts.MaxHandlers
	if maxHandlers <= 0 {
		maxHandlers = 18
	}

	var keptHandlers []autoHandler
	var handlerIDs []string
	handlerByName := map[string]string{}
	for _, idx := range orderIdx {
		if len(handlerIDs) >= maxHandlers {
			break
		}
		h := domainHandlers[idx]
		id := makeAutoID("fn", h.name)
		if nodeSet[id] {
			continue
		}
		h.id = id
		addNode(Node{
			ID:    id,
			Group: "handlers",
			Kind:  "function",
			Title: h.name,
			Plain: fmt.Sprintf("%s handler (%s)", strings.ToUpper(h.kind), h.code),
			Code:  []string{h.code},
			Auto:  true,
		})
		keptHandlers = append(keptHandlers, h)
		handlerIDs = append(handlerIDs, id)
		handlerByName[h.name] = id
		if dot := strings.LastIndexByte(h.name, '.'); dot >= 0 {
			handlerByName[h.name[dot+1:]] = id
		}
	}
	if len(domainHandlers) > len(keptHandlers) {
		spec.Groups[1].Plain = fmt.Sprintf("Top %d domain handlers by invariant & sink connectivity (%d lower-signal handlers omitted)", len(keptHandlers), len(domainHandlers)-len(keptHandlers))
	}
	if len(handlerIDs) == 0 {
		id := addNode(Node{
			ID:    "fn_handler",
			Group: "handlers",
			Kind:  "function",
			Title: sd.service + ".Handle",
			Plain: "Primary service request/event handler",
			Auto:  true,
		})
		handlerIDs = append(handlerIDs, id)
	}

	// 3. Gateway / data store nodes.
	var gwIDs []string
	for _, k := range autoSortedGatewayKeys(sd.gateways) {
		gw := sd.gateways[k]
		addNode(Node{
			ID:    gw.id,
			Group: "gateways",
			Kind:  gw.kind,
			Title: gw.title,
			Plain: gw.plain,
			Code:  limitStrings(gw.codeRefs, 5),
			Auto:  true,
		})
		gwIDs = append(gwIDs, gw.id)
	}

	// 4. Sink nodes.
	var sinkIDs []string
	sinkIDByName := map[string]string{}
	for _, k := range autoSortedSinkKeys(sd.sinks) {
		sk := sd.sinks[k]
		addNode(Node{
			ID:    sk.id,
			Group: "sinks",
			Kind:  "sink",
			Title: sk.title,
			Plain: sk.plain,
			Code:  limitStrings(sk.codeRefs, 5),
			Match: []Rule{{On: "output", Sink: sk.sink}},
			Auto:  true,
		})
		sinkIDs = append(sinkIDs, sk.id)
		sinkIDByName[sk.sink] = sk.id
	}
	if len(sinkIDs) == 0 {
		id := addNode(Node{
			ID:    "sink_output",
			Group: "sinks",
			Kind:  "sink",
			Title: "service:output",
			Plain: "Emitted service output",
			Match: []Rule{{On: "output", Sink: "service:output"}},
			Auto:  true,
		})
		sinkIDs = append(sinkIDs, id)
		sinkIDByName["service:output"] = id
	}

	// 5. Wire Entry -> Handler edges.
	wiredHandler := map[string]bool{}
	for _, eid := range entryIDs {
		targetName := entryHandlerTarget[eid]
		if targetName != "" {
			if hid := handlerByName[targetName]; hid != "" {
				addEdge(eid, hid, "calls", "")
				wiredHandler[hid] = true
				continue
			}
			if dot := strings.LastIndexByte(targetName, '.'); dot >= 0 {
				if hid := handlerByName[targetName[dot+1:]]; hid != "" {
					addEdge(eid, hid, "calls", "")
					wiredHandler[hid] = true
					continue
				}
			}
		}
		addEdge(eid, handlerIDs[0], "calls", "")
		wiredHandler[handlerIDs[0]] = true
	}
	if len(entryIDs) == 1 {
		for _, hid := range handlerIDs {
			if !wiredHandler[hid] {
				addEdge(entryIDs[0], hid, "calls", "")
				wiredHandler[hid] = true
			}
		}
	}

	// 6. Wire Handler -> Gateway & Handler -> Sink edges.
	gwConnected := map[string]bool{}
	sinkConnected := map[string]bool{}
	for _, h := range keptHandlers {
		if h.id == "" {
			continue
		}
		if h.readsDB {
			addEdge(h.id, "gw_postgres", "reads", "SQL")
			gwConnected["gw_postgres"] = true
		}
		if h.writesDB {
			addEdge(h.id, "gw_postgres", "writes", "SQL")
			gwConnected["gw_postgres"] = true
			if sid := sinkIDByName["pg:exec"]; sid != "" {
				addEdge(h.id, sid, "emits", "")
				sinkConnected[sid] = true
			}
		}
		if h.usesRedis {
			addEdge(h.id, "gw_redis", "reads", "Redis")
			gwConnected["gw_redis"] = true
		}
		if h.usesHTTP {
			addEdge(h.id, "gw_http", "calls", "HTTP")
			gwConnected["gw_http"] = true
		}
		if h.usesKafkaP {
			addEdge(h.id, "gw_kafka", "writes", "Kafka")
			gwConnected["gw_kafka"] = true
			for _, t := range h.topics {
				if sid := sinkIDByName["kafka:"+t]; sid != "" {
					addEdge(h.id, sid, "emits", "")
					sinkConnected[sid] = true
				}
			}
		}
		if h.usesQueue {
			for _, gwid := range []string{"gw_queue", "gw_nats", "gw_rabbitmq"} {
				if nodeSet[gwid] {
					addEdge(h.id, gwid, "writes", "Queue")
					gwConnected[gwid] = true
				}
			}
			if sid := sinkIDByName["queue:enqueue"]; sid != "" {
				addEdge(h.id, sid, "emits", "")
				sinkConnected[sid] = true
			}
		}
		if h.kind == "http" {
			if sid := sinkIDByName["http:response"]; sid != "" {
				addEdge(h.id, sid, "emits", "")
				sinkConnected[sid] = true
			}
		}
	}
	for _, gwid := range gwIDs {
		if !gwConnected[gwid] {
			addEdge(handlerIDs[0], gwid, "reads", "")
		}
	}
	for _, sid := range sinkIDs {
		if !sinkConnected[sid] {
			addEdge(handlerIDs[0], sid, "emits", "")
		}
	}

	// 7. Column 5: Visual Invariant nodes and checks/exposed edges.
	var invIDs []string
	if len(synthesizedInvs) > 0 {
		invPlain := "System invariants extracted from schema, state machines, domain guards, transport, and clock boundaries"
		if totalInvs > len(synthesizedInvs) {
			invPlain = fmt.Sprintf("Top %d of %d extracted system invariants", len(synthesizedInvs), totalInvs)
		}
		spec.Groups = append(spec.Groups, Group{
			ID:       "invariants",
			Title:    "Invariants",
			Plain:    invPlain,
			CodeBase: opts.CodeBase,
		})
		for _, inv := range synthesizedInvs {
			addNode(Node{
				ID:              inv.id,
				Group:           "invariants",
				Kind:            "invariant",
				Title:           inv.title,
				Plain:           inv.plain,
				Detail:          inv.detail,
				Code:            inv.codeRefs,
				Invariant:       inv.invariantName,
				Auto:            true,
				ProofState:      inv.proofState,
				Category:        inv.category,
				RuleKind:        inv.ruleKind,
				FaultHypothesis: inv.faultHypothesis,
				YAMLRule:        inv.yamlRule,
				DefaultSelected: inv.defaultSelected,
			})
			invIDs = append(invIDs, inv.id)

			edgeKind := inv.edgeKind
			if edgeKind == "" {
				edgeKind = "checks"
			}
			edgeLabel := inv.ruleKind
			if edgeKind == "exposed" {
				edgeLabel = inv.ruleKind + " (exposed)"
			}
			wired := false

			// Wire matching sinks.
			for _, skName := range inv.sinkTargets {
				if sid := sinkIDByName[skName]; sid != "" {
					addEdge(sid, inv.id, edgeKind, edgeLabel)
					wired = true
				}
			}

			// Wire matching handlers (same file or symbol hint).
			if !inv.explicit {
				for _, h := range keptHandlers {
					if handlerMatchesInvariant(h, inv) {
						addEdge(h.id, inv.id, edgeKind, edgeLabel)
						wired = true
					}
				}
			}

			// Wire schema / offset_safety gateways when applicable.
			if inv.preferGateway {
				if inv.category == "schema" && nodeSet["gw_postgres"] {
					addEdge("gw_postgres", inv.id, edgeKind, edgeLabel)
					wired = true
				} else if inv.ruleKind == "offset_safety" && nodeSet["gw_kafka"] {
					addEdge("gw_kafka", inv.id, edgeKind, edgeLabel)
					wired = true
				}
			}

			// Fallback: guarantee every invariant card is connected.
			if !wired {
				if inv.explicit {
					for _, sid := range sinkIDs {
						addEdge(sid, inv.id, edgeKind, edgeLabel)
						wired = true
					}
				} else if len(keptHandlers) > 0 {
					addEdge(keptHandlers[0].id, inv.id, edgeKind, edgeLabel)
					wired = true
				} else if len(gwIDs) > 0 {
					addEdge(gwIDs[0], inv.id, edgeKind, edgeLabel)
					wired = true
				} else if len(sinkIDs) > 0 {
					addEdge(sinkIDs[0], inv.id, edgeKind, edgeLabel)
				}
			}
		}
	}

	// 8. Auto-synthesize up to 8 guided walkthrough Spec.Flows[] (one per top invariant).
	spec.Flows = buildAutoFlows(spec, invIDs, entryIDs, handlerIDs, gwIDs, sinkIDs)

	_ = spec.NormalizeAndValidate()
	return spec
}

func buildAutoFlows(spec *Spec, invIDs, entryIDs, handlerIDs, gwIDs, sinkIDs []string) []Flow {
	if len(invIDs) == 0 {
		var flowSteps []FlowStep
		flowSteps = append(flowSteps, FlowStep{
			Node: entryIDs[0],
			Text: "Inbound event or request enters the wrapped entrypoint boundary.",
		})
		flowSteps = append(flowSteps, FlowStep{
			Node: handlerIDs[0],
			Text: "Business logic executes unchanged inside the step context.",
		})
		if len(gwIDs) > 0 {
			flowSteps = append(flowSteps, FlowStep{
				Node: gwIDs[0],
				Text: "Gateway reads are recorded once and replayed deterministically offline (with fault injection on retry).",
			})
		}
		if len(sinkIDs) > 0 {
			flowSteps = append(flowSteps, FlowStep{
				Node: sinkIDs[0],
				Text: "Durable outputs are captured in memory and compared against baseline + invariants.",
			})
		}
		return []Flow{{
			ID:    "day0-flow",
			Title: "Primary service flow",
			Plain: "Auto-synthesized end-to-end path from entrypoint through gateways and sinks to invariants.",
			Steps: flowSteps,
		}}
	}

	nodeByID := make(map[string]Node, len(spec.Nodes))
	for _, n := range spec.Nodes {
		nodeByID[n.ID] = n
	}
	inEdges := map[string][]Edge{}
	outEdges := map[string][]Edge{}
	for _, e := range spec.Edges {
		inEdges[e.To] = append(inEdges[e.To], e)
		outEdges[e.From] = append(outEdges[e.From], e)
	}

	maxFlows := len(invIDs)
	if maxFlows > 8 {
		maxFlows = 8
	}
	flows := make([]Flow, 0, maxFlows)
	for i := 0; i < maxFlows; i++ {
		invID := invIDs[i]
		invNode := nodeByID[invID]

		var chosenEntry, chosenHandler, chosenGW, chosenSink string
		// Inspect incoming edges to the invariant to pick connected sink / gateway / handler.
		for _, e := range inEdges[invID] {
			src := nodeByID[e.From]
			switch src.Group {
			case "sinks":
				if chosenSink == "" {
					chosenSink = src.ID
				}
			case "gateways":
				if chosenGW == "" {
					chosenGW = src.ID
				}
			case "handlers":
				if chosenHandler == "" {
					chosenHandler = src.ID
				}
			}
		}
		// Walk backward from sink/gateway to handler if handler wasn't directly linked.
		if chosenHandler == "" && chosenSink != "" {
			for _, e := range inEdges[chosenSink] {
				if nodeByID[e.From].Group == "handlers" {
					chosenHandler = e.From
					break
				}
			}
		}
		if chosenHandler == "" && chosenGW != "" {
			for _, e := range inEdges[chosenGW] {
				if nodeByID[e.From].Group == "handlers" {
					chosenHandler = e.From
					break
				}
			}
		}
		if chosenHandler == "" && len(handlerIDs) > 0 {
			chosenHandler = handlerIDs[0]
		}

		// Walk forward from chosenHandler for missing gateway or sink.
		if chosenHandler != "" {
			for _, e := range outEdges[chosenHandler] {
				dst := nodeByID[e.To]
				if chosenGW == "" && dst.Group == "gateways" {
					chosenGW = dst.ID
				}
				if chosenSink == "" && dst.Group == "sinks" {
					chosenSink = dst.ID
				}
			}
			for _, e := range inEdges[chosenHandler] {
				if nodeByID[e.From].Group == "entries" {
					chosenEntry = e.From
					break
				}
			}
		}
		if chosenEntry == "" && len(entryIDs) > 0 {
			chosenEntry = entryIDs[0]
		}

		var steps []FlowStep
		if chosenEntry != "" {
			en := nodeByID[chosenEntry]
			steps = append(steps, FlowStep{
				Node: chosenEntry,
				Text: fmt.Sprintf("Input enters via %s%s", en.Title, formatCodeSuffix(en.Code)),
			})
		}
		if chosenHandler != "" {
			hn := nodeByID[chosenHandler]
			steps = append(steps, FlowStep{
				Node: chosenHandler,
				Text: fmt.Sprintf("Handler %s executes%s", hn.Title, formatCodeSuffix(hn.Code)),
			})
		}
		if chosenGW != "" {
			gn := nodeByID[chosenGW]
			steps = append(steps, FlowStep{
				Node: chosenGW,
				Text: fmt.Sprintf("Reads/writes %s%s", gn.Title, formatCodeSuffix(gn.Code)),
			})
		}
		if chosenSink != "" {
			sn := nodeByID[chosenSink]
			steps = append(steps, FlowStep{
				Node: chosenSink,
				Text: fmt.Sprintf("Emits side effect to %s%s", sn.Title, formatCodeSuffix(sn.Code)),
			})
		}
		invText := invNode.Plain
		if invNode.ProofState == "implied" && invNode.FaultHypothesis != "" {
			invText = invNode.FaultHypothesis
		}
		if ref := formatCodeSuffix(invNode.Code); ref != "" {
			invText += ref
		}
		steps = append(steps, FlowStep{
			Node: invID,
			Text: invText,
		})

		flowPlain := invNode.Plain
		if invNode.FaultHypothesis != "" {
			flowPlain = invNode.FaultHypothesis
		}
		flows = append(flows, Flow{
			ID:    makeAutoID("flow", invID),
			Title: invNode.Title,
			Plain: flowPlain,
			Steps: steps,
		})
	}
	return flows
}

func formatCodeSuffix(refs []string) string {
	if len(refs) == 0 || refs[0] == "" {
		return ""
	}
	return " (" + refs[0] + ")"
}

func handlerMatchesInvariant(h autoHandler, inv synthesizedInvariant) bool {
	for _, hint := range inv.handlerHints {
		if hint != "" && (h.name == hint || strings.HasSuffix(h.name, "."+hint)) {
			return true
		}
	}
	if h.file != "" {
		for _, f := range inv.files {
			if f == h.file {
				return true
			}
		}
	}
	return false
}

// isNoiseAutoHandler filters tracing/metrics/logging hooks, middleware wrappers,
// test-helper handlers, and CLI/health boilerplate from Column 2 so domain logic stays legible.
func isNoiseAutoHandler(h autoHandler) bool {
	if isTestHelperPath(h.file) {
		return true
	}
	lowerName := strings.ToLower(h.name)
	shortName := lowerName
	recvName := ""
	if dot := strings.LastIndexByte(lowerName, '.'); dot >= 0 {
		recvName = lowerName[:dot]
		shortName = lowerName[dot+1:]
	}
	normName := strings.ReplaceAll(lowerName, "_", "")
	lowerFile := strings.ToLower(h.file)

	if strings.Contains(normName, "testhandler") ||
		strings.Contains(normName, "mockhandler") ||
		strings.Contains(normName, "fakehandler") ||
		strings.Contains(normName, "slogtest") ||
		strings.Contains(lowerName, "middlewaredefaults") ||
		strings.Contains(lowerName, "middlewarefunc") ||
		strings.HasPrefix(lowerName, "hook") ||
		strings.Contains(lowerFile, "hook_defaults") ||
		strings.Contains(lowerFile, "middleware_defaults") {
		return true
	}
	if (strings.HasSuffix(recvName, "middleware") || strings.Contains(recvName, "middleware")) &&
		!h.writesDB && !h.usesKafkaP && !h.usesRedis {
		return true
	}

	noiseSuffixes := []string{"hook", "tracer", "metrics", "logger", "middleware"}
	for _, sfx := range noiseSuffixes {
		if strings.HasSuffix(shortName, sfx) || strings.HasSuffix(lowerName, sfx) {
			return true
		}
	}
	noisePrefixes := []string{
		"onfetchrecord", "onproducerecord", "onbroker", "onbatch", "onpartitions",
		"withlogging", "withmetrics", "withtracing", "newrootcmd",
	}
	for _, pfx := range noisePrefixes {
		if strings.HasPrefix(shortName, pfx) {
			return true
		}
	}
	if strings.Contains(lowerName, "datadog") || strings.Contains(lowerName, "otel") ||
		strings.Contains(lowerName, "prometheus") || strings.Contains(lowerName, "telemetry") ||
		strings.Contains(lowerName, "jaeger") || strings.Contains(lowerName, "statsd") {
		return true
	}
	if strings.Contains(lowerFile, "telemetry") || strings.Contains(lowerFile, "metrics") ||
		strings.Contains(lowerFile, "tracing") || strings.Contains(lowerFile, "middleware") {
		if !h.writesDB && !h.usesKafkaP && !h.usesRedis {
			return true
		}
	}
	switch shortName {
	case "healthz", "readyz", "livez", "healthcheck", "ping", "metricshandler", "recoverer":
		if !h.writesDB && !h.usesKafkaP {
			return true
		}
	}
	return false
}

func addAutoGateway(sd *autoScanData, id, kind, title, plain, codeRef string) {
	gw, ok := sd.gateways[id]
	if !ok {
		gw = &autoGateway{id: id, kind: kind, title: title, plain: plain}
		sd.gateways[id] = gw
	}
	if codeRef != "" && !containsStr(gw.codeRefs, codeRef) {
		gw.codeRefs = append(gw.codeRefs, codeRef)
	}
}

func addAutoSink(sd *autoScanData, sink, title, plain, codeRef string) {
	sk, ok := sd.sinks[sink]
	if !ok {
		sk = &autoSink{id: makeAutoID("sink", sink), sink: sink, title: title, plain: plain}
		sd.sinks[sink] = sk
	}
	if codeRef != "" && !containsStr(sk.codeRefs, codeRef) {
		sk.codeRefs = append(sk.codeRefs, codeRef)
	}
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
			Name:  r.Name,
			Kind:  r.Kind,
			Sink:  r.Sink,
			Sinks: append([]string(nil), r.Sinks...),
			Key:   r.Key,
			Field: r.Field,
		})
	}
	return out
}

var autoRouteMethods = map[string]string{
	"HandleFunc": "ANY", "Handle": "ANY",
	"GET": "GET", "Get": "GET",
	"POST": "POST", "Post": "POST",
	"PUT": "PUT", "Put": "PUT",
	"DELETE": "DELETE", "Delete": "DELETE",
	"PATCH": "PATCH", "Patch": "PATCH",
}

func classifyAutoHandler(fn *ast.FuncDecl, relPath string, hasKafka bool) string {
	if fn.Name == nil || fn.Name.Name == "main" || fn.Name.Name == "init" {
		return ""
	}
	if fn.Type != nil && fn.Type.Params != nil {
		var hasW, hasR bool
		for _, field := range fn.Type.Params.List {
			ts := autoExprString(field.Type)
			switch {
			case strings.HasSuffix(ts, "http.ResponseWriter"):
				hasW = true
			case strings.HasSuffix(ts, "http.Request"):
				hasR = true
			case strings.HasSuffix(ts, "gin.Context"), strings.HasSuffix(ts, "echo.Context"), strings.HasSuffix(ts, "fiber.Ctx"):
				return "http"
			case strings.HasSuffix(ts, "kgo.Record"), strings.HasSuffix(ts, "kafka.Message"), strings.HasSuffix(ts, "sarama.ConsumerMessage"):
				return "kafka"
			}
		}
		if hasW && hasR {
			return "http"
		}
	}
	lower := strings.ToLower(relPath)
	inPkg := strings.Contains(lower, "handler") || strings.Contains(lower, "processor") ||
		strings.Contains(lower, "consumer") || strings.Contains(lower, "service") || strings.Contains(lower, "api/")
	if inPkg && fn.Name.IsExported() {
		for _, p := range []string{"Handle", "Process", "Consume", "StartProcessing", "Serve"} {
			if strings.HasPrefix(fn.Name.Name, p) {
				if hasKafka && (strings.Contains(strings.ToLower(fn.Name.Name), "event") || strings.Contains(strings.ToLower(fn.Name.Name), "process")) {
					return "kafka"
				}
				return "handler"
			}
		}
	}
	return ""
}

func isGoKafkaImportPath(p string) bool {
	return strings.HasPrefix(p, "github.com/twmb/franz-go") ||
		strings.HasPrefix(p, "github.com/segmentio/kafka-go") ||
		strings.HasPrefix(p, "github.com/IBM/sarama") ||
		strings.HasPrefix(p, "github.com/Shopify/sarama") ||
		strings.HasPrefix(p, "github.com/confluentinc/confluent-kafka-go") ||
		strings.Contains(p, "/sarama")
}

func looksLikeKafkaReceiver(recvLower string) bool {
	return strings.Contains(recvLower, "kafka") ||
		strings.Contains(recvLower, "kgo") ||
		strings.Contains(recvLower, "sarama")
}

func hasNonKafkaQueueGateway(sd *autoScanData) bool {
	if sd == nil {
		return false
	}
	for _, id := range []string{"gw_queue", "gw_nats", "gw_rabbitmq"} {
		if _, ok := sd.gateways[id]; ok {
			return true
		}
	}
	return false
}

func primaryAutoEntrypoint(sd *autoScanData) (source, plain string) {
	if _, hasKafka := sd.gateways["gw_kafka"]; hasKafka {
		return "kafka:events", "Inbound Kafka event stream"
	}
	if hasNonKafkaQueueGateway(sd) {
		return "queue:jobs", "Inbound queue jobs & messages"
	}
	if _, hasHTTP := sd.sinks["http:response"]; hasHTTP {
		return "http:request", "Inbound HTTP request"
	}
	if _, hasGRPC := sd.gateways["gw_grpc"]; hasGRPC {
		return "rpc:service", "Inbound RPC service calls"
	}
	if sd.gateways["gw_postgres"] != nil || sd.gateways["gw_redis"] != nil {
		return "db:operations", "Database & stateful operations"
	}
	return "service:entrypoint", "Service entrypoint for " + sd.service
}

func handlerScore(h autoHandler) int {
	score := 0
	if h.readsDB {
		score += 2
	}
	if h.writesDB {
		score += 3
	}
	if h.usesRedis {
		score += 2
	}
	if h.usesKafkaP {
		score += 4
	}
	if h.usesQueue {
		score += 2
	}
	if h.usesHTTP {
		score += 1
	}
	if h.exported {
		score += 2
	}
	if h.directIO {
		score += 1
	}
	if h.txOverload {
		score -= 2
	}
	if h.kind == "kafka" || h.kind == "http" {
		score += 1
	}
	return score
}

func autoFuncName(fn *ast.FuncDecl) string {
	if recv := autoFuncReceiverType(fn); recv != "" {
		return recv + "." + fn.Name.Name
	}
	return fn.Name.Name
}

func autoFuncReceiverType(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		return strings.TrimPrefix(autoExprString(fn.Recv.List[0].Type), "*")
	}
	return ""
}

func autoFuncReceiverIdent(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		return fn.Recv.List[0].Names[0].Name
	}
	return ""
}

func hasGoContextParam(fn *ast.FuncDecl) bool {
	if fn.Type == nil || fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		ts := autoExprString(field.Type)
		if ts == "context.Context" || strings.HasSuffix(ts, ".Context") {
			return true
		}
	}
	return false
}

func isPureErrorHelperFunc(fn *ast.FuncDecl) bool {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		return false
	}
	if hasGoContextParam(fn) {
		return false
	}
	if fn.Type == nil {
		return false
	}
	takesErr := false
	if fn.Type.Params != nil {
		for _, field := range fn.Type.Params.List {
			ts := autoExprString(field.Type)
			if ts == "error" || strings.HasSuffix(ts, "Error") {
				takesErr = true
			}
		}
	}
	returnsOnlyErr := false
	if fn.Type.Results != nil && len(fn.Type.Results.List) == 1 {
		ts := autoExprString(fn.Type.Results.List[0].Type)
		if ts == "error" || strings.HasSuffix(ts, "Error") {
			returnsOnlyErr = true
		}
	}
	return takesErr || returnsOnlyErr
}

func isErrorHelperPkg(pkgPath, recvLower string) bool {
	return strings.HasSuffix(pkgPath, "/rivertype") ||
		pkgPath == "errors" ||
		pkgPath == "fmt" ||
		recvLower == "rivertype" ||
		recvLower == "errors"
}

func isQueueWorkerEntryMethod(name string) bool {
	switch name {
	case "Insert", "InsertTx", "InsertMany", "InsertManyTx", "InsertManyFast", "InsertManyFastTx",
		"JobCancel", "JobCancelTx", "JobRetry", "JobRetryTx", "JobDelete", "JobDeleteTx",
		"JobDeleteMany", "JobDeleteManyTx", "JobSetStateIfRunning",
		"Execute", "Migrate", "MigrateTx", "Work":
		return true
	}
	return false
}

func isLifecycleMethodName(name string) bool {
	switch name {
	case "Start", "Stop", "StopAndCancel", "Stopped", "ResetSubscribeChan", "Close":
		return true
	}
	return false
}

func autoExprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.StarExpr:
		return "*" + autoExprString(x.X)
	case *ast.SelectorExpr:
		return autoExprString(x.X) + "." + x.Sel.Name
	case *ast.IndexExpr:
		return autoExprString(x.X)
	case *ast.IndexListExpr:
		return autoExprString(x.X)
	case *ast.ArrayType:
		return "[]" + autoExprString(x.Elt)
	default:
		return ""
	}
}

func autoStringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

func autoStructStringField(lit *ast.CompositeLit, field string) string {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
			if s, ok := autoStringLit(kv.Value); ok {
				return s
			}
		}
	}
	return ""
}

func autoHandlerArg(args []ast.Expr) string {
	if len(args) < 2 {
		return ""
	}
	switch fn := args[len(args)-1].(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return autoExprString(fn)
	}
	return ""
}

func autoLooksLikeTopic(s string) bool {
	if len(s) < 2 || len(s) > 128 || strings.ContainsAny(s, " \t\n/\\:") {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func autoSkipDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	switch lower {
	case "vendor", "node_modules", "target", "dist", "build", "third_party", "coverage", "__pycache__", "venv", "benches":
		return true
	}
	return isTestHelperDirName(lower)
}

func isTestHelperDirName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "." {
		return false
	}
	switch lower {
	case "test", "tests", "testing", "testdata", "test_data",
		"testutil", "testutils", "test_util", "test_utils",
		"testhelper", "testhelpers", "test_helper", "test_helpers",
		"testfactory", "test_factory", "testfactories",
		"testfixtures", "testfixture", "test_fixtures", "test_fixture",
		"testkit", "testharness", "test_harness",
		"slogtest", "httptest", "mocks", "mock", "fakes", "fake",
		"fixtures", "fixture", "e2e", "__tests__", "__mocks__", "__snapshots__":
		return true
	}
	switch lower {
	case "backtest", "latest", "attest", "contest", "protest":
		return false
	}
	for _, sfx := range []string{"test", "tests", "testing", "mocks", "fixtures"} {
		if strings.HasSuffix(lower, sfx) {
			return true
		}
	}
	for _, pfx := range []string{"testutil", "testhelper", "testfactory", "testfixture"} {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	return false
}

func isTestHelperFileName(base string) bool {
	lower := strings.ToLower(strings.TrimSpace(base))
	if lower == "" {
		return false
	}
	if strings.HasSuffix(lower, "_test.go") ||
		(strings.HasPrefix(lower, "test_") && strings.HasSuffix(lower, ".go")) ||
		strings.HasSuffix(lower, "_mock.go") ||
		(strings.HasPrefix(lower, "mock_") && strings.HasSuffix(lower, ".go")) ||
		strings.HasSuffix(lower, "_fake.go") ||
		(strings.HasPrefix(lower, "fake_") && strings.HasSuffix(lower, ".go")) ||
		strings.Contains(lower, ".test.") ||
		strings.Contains(lower, ".spec.") ||
		strings.HasSuffix(lower, "_test.rs") ||
		(strings.HasPrefix(lower, "test_") && strings.HasSuffix(lower, ".py")) ||
		strings.HasSuffix(lower, "_test.py") ||
		strings.HasSuffix(lower, "_spec.rb") ||
		strings.HasSuffix(lower, "_test.rb") {
		return true
	}
	norm := strings.ReplaceAll(lower, "_", "")
	return strings.Contains(norm, "testhandler") ||
		strings.Contains(norm, "mockhandler") ||
		strings.Contains(norm, "fakehandler") ||
		strings.Contains(norm, "slogtest")
}

func isTestHelperPath(relPath string) bool {
	if strings.TrimSpace(relPath) == "" {
		return false
	}
	clean := path.Clean(strings.ReplaceAll(relPath, "\\", "/"))
	parts := strings.Split(clean, "/")
	for i := 0; i < len(parts)-1; i++ {
		if isTestHelperDirName(parts[i]) {
			return true
		}
	}
	last := parts[len(parts)-1]
	return isTestHelperFileName(last)
}

// --- TypeScript / JavaScript scanner ---

var (
	reAutoTSRoute       = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.(get|post|put|patch|delete|all)\s*\(\s*['"](/[^'"]*)['"](?:\s*,\s*([A-Za-z_$][\w$.]*))?`)
	reAutoTSNextApp     = regexp.MustCompile(`\bexport\s+(?:async\s+)?(?:function|const)\s+(GET|POST|PUT|PATCH|DELETE)\b`)
	reAutoTSNextPages   = regexp.MustCompile(`\bexport\s+default\s+(?:async\s+)?function(?:\s+([A-Za-z_$][\w$]*))?`)
	reAutoTSKafkaSub    = regexp.MustCompile(`\.subscribe\s*\(`)
	reAutoTSKafkaSend   = regexp.MustCompile(`\.send\s*\(`)
	reAutoTSKafkaTopic  = regexp.MustCompile(`\btopic\s*:\s*['"]([A-Za-z0-9._-]+)['"]`)
	reAutoTSKafkaTopics = regexp.MustCompile(`\btopics\s*:\s*\[([^\]]+)\]`)
	reAutoTSStringLit   = regexp.MustCompile(`['"]([A-Za-z0-9._-]+)['"]`)
	reAutoTSKafkaRun    = regexp.MustCompile(`\b(eachMessage|eachBatch)\s*[:(]`)
	reAutoTSSQLWrite    = regexp.MustCompile(`(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoTSSQLRead     = regexp.MustCompile(`(?i)\bSELECT\b`)
	reAutoTSPGQuery     = regexp.MustCompile(`(?:\.query|\.execute)\s*\(`)
	reAutoTSPrismaRead  = regexp.MustCompile(`\.find(?:Many|First|Unique|FirstOrThrow|UniqueOrThrow)\s*\(`)
	reAutoTSPrismaWrite = regexp.MustCompile(`\.(?:create|createMany|update|updateMany|upsert|delete|deleteMany)\s*\(`)
	reAutoTSDrizzleRd   = regexp.MustCompile(`\.select\s*\(`)
	reAutoTSDrizzleWr   = regexp.MustCompile(`\.(?:insert|update|delete)\s*\(`)
	reAutoTSRedisOp     = regexp.MustCompile(`\b[A-Za-z0-9_$]*(?:redis|rdb|cache)[A-Za-z0-9_$]*\.(get|set|setnx|hget|hset|hgetall|del|incr|incrby|sadd|sismember|zadd|zrem|zrange|exists|expire|pipeline|multi|ping)\s*\(`)
	reAutoTSFetch       = regexp.MustCompile(`\bfetch\s*\(`)
	reAutoTSPGInit      = regexp.MustCompile(`\b(?:new\s+(?:pg\.)?(?:Pool|Client)|wrapPool|createReplayPool|new\s+PrismaClient|drizzle)\s*\(`)
	reAutoTSRedisInit   = regexp.MustCompile(`\b(?:new\s+(?:Redis|IORedis)|wrapRedis|createReplayRedis|createClient)\s*\(`)
	reAutoTSKafkaInit    = regexp.MustCompile(`\b(?:new\s+Kafka|wrapKafka|createReplayKafka)\s*\(`)
	reAutoTSNonKafkaSend = regexp.MustCompile(`\b(?:res|reply|response|ws|socket|ctx)\s*\.send\s*\(`)
	reAutoTSBullMQ       = regexp.MustCompile(`\b(?:new\s+(?:Queue|Worker)|from\s+['"]bullmq['"]|require\s*\(\s*['"]bullmq['"]\s*\))`)
)

func isAutoTSFile(name string) bool {
	lower := strings.ToLower(name)
	if isTestHelperFileName(lower) || strings.HasSuffix(lower, ".d.ts") ||
		strings.HasSuffix(lower, ".config.ts") || strings.HasSuffix(lower, ".config.js") || strings.HasSuffix(lower, ".config.mjs") {
		return false
	}
	for _, ext := range []string{".ts", ".tsx", ".mts", ".js", ".mjs"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func scanAutoTSFilesFS(fsys fs.FS, files []string, sd *autoScanData) error {
	if len(files) == 0 {
		return nil
	}
	if sd.language == "" {
		sd.language = "typescript"
	}

	routeSeen := map[string]bool{}
	for _, r := range sd.routes {
		routeSeen[r.method+" "+r.path] = true
	}
	consumeTopics := map[string]string{}
	produceTopics := map[string]string{}
	allTopics := map[string]string{}

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rel = filepath.ToSlash(rel)

		cleaned := stripAutoJSComments(string(raw))
		lines := strings.Split(cleaned, "\n")

		fileHasKafka := containsFoldASCII(cleaned, "kafkajs") ||
			containsFoldASCII(cleaned, "rdkafka") ||
			containsFoldASCII(cleaned, "\"kafka") ||
			containsFoldASCII(cleaned, "'kafka") ||
			reAutoTSKafkaInit.MatchString(cleaned) ||
			reAutoTSKafkaRun.MatchString(cleaned)
		fileHasBullMQ := containsFoldASCII(cleaned, "bullmq")

		var fileReadsDB, fileWritesDB, fileUsesRedis, fileUsesKafkaP, fileUsesHTTP bool
		var fileTopics []string
		var fileHandlers []autoHandler

		nextAppPath, isNextApp := autoNextAppRoute(rel)
		nextPagesPath, isNextPages := autoNextPagesRoute(rel)

		inSubscribeWindow := 0
		inSendWindow := 0

		for idx, line := range lines {
			lineNum := idx + 1
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				if inSubscribeWindow > 0 {
					inSubscribeWindow--
				}
				if inSendWindow > 0 {
					inSendWindow--
				}
				continue
			}
			ref := fmt.Sprintf("%s:%d", rel, lineNum)
			lowerLine := strings.ToLower(line)

			if inSubscribeWindow > 0 {
				inSubscribeWindow--
			}
			if inSendWindow > 0 {
				inSendWindow--
			}

			if strings.Contains(line, "(") {
				if (strings.Contains(line, "Pool") || strings.Contains(line, "Client") || strings.Contains(line, "drizzle") || strings.Contains(line, "wrapPool")) && reAutoTSPGInit.MatchString(line) {
					addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				}
				if (strings.Contains(line, "Redis") || strings.Contains(line, "createClient")) && reAutoTSRedisInit.MatchString(line) {
					addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
				}
				if strings.Contains(line, "Kafka") && reAutoTSKafkaInit.MatchString(line) {
					fileHasKafka = true
					addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
				}
				if fileHasBullMQ && reAutoTSBullMQ.MatchString(line) {
					addAutoGateway(sd, "gw_queue", "external", "Job Queue (BullMQ)", "Redis-backed job queue", ref)
					addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Job queue enqueue (BullMQ)", ref)
				}
			}

			if strings.Contains(line, "/") && strings.Contains(line, ".") && (strings.Contains(lowerLine, ".get(") || strings.Contains(lowerLine, ".post(") || strings.Contains(lowerLine, ".put(") || strings.Contains(lowerLine, ".patch(") || strings.Contains(lowerLine, ".delete(") || strings.Contains(lowerLine, ".all(")) {
				if m := reAutoTSRoute.FindStringSubmatch(line); m != nil {
					recv := strings.ToLower(m[1])
					if !strings.Contains(recv, "redis") && !strings.Contains(recv, "cache") && !strings.Contains(recv, "map") && !strings.Contains(recv, "headers") {
						method := strings.ToUpper(m[2])
						if method == "ALL" {
							method = "ANY"
						}
						routePath := m[3]
						key := method + " " + routePath
						hName := m[4]
						if hName == "" || hName == "async" || hName == "function" {
							hName = key
						}
						if !routeSeen[key] {
							routeSeen[key] = true
							sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, handler: hName, code: ref})
						}
						addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
						fileHandlers = append(fileHandlers, autoHandler{name: hName, kind: "http", file: rel, code: ref})
					}
				}
			}

			if isNextApp {
				if m := reAutoTSNextApp.FindStringSubmatch(line); m != nil {
					method := m[1]
					key := method + " " + nextAppPath
					if !routeSeen[key] {
						routeSeen[key] = true
						sd.routes = append(sd.routes, autoRoute{method: method, path: nextAppPath, handler: key, code: ref})
					}
					addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
					fileHandlers = append(fileHandlers, autoHandler{name: key, kind: "http", file: rel, code: ref})
				}
			}
			if isNextPages {
				if m := reAutoTSNextPages.FindStringSubmatch(line); m != nil {
					hName := m[1]
					if hName == "" {
						hName = "handler"
					}
					key := "ANY " + nextPagesPath
					if !routeSeen[key] {
						routeSeen[key] = true
						sd.routes = append(sd.routes, autoRoute{method: "ANY", path: nextPagesPath, handler: hName, code: ref})
					}
					addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
					fileHandlers = append(fileHandlers, autoHandler{name: hName, kind: "http", file: rel, code: ref})
				}
			}

			if fileHasKafka && strings.Contains(line, ".subscribe(") && reAutoTSKafkaSub.MatchString(line) {
				inSubscribeWindow = 4
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
			}
			if fileHasKafka && strings.Contains(line, ".send(") && reAutoTSKafkaSend.MatchString(line) && !reAutoTSNonKafkaSend.MatchString(lowerLine) {
				inSendWindow = 4
				fileUsesKafkaP = true
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
			}
			if (strings.Contains(line, "eachMessage") || strings.Contains(line, "eachBatch")) && reAutoTSKafkaRun.MatchString(line) {
				if m := reAutoTSKafkaRun.FindStringSubmatch(line); m != nil {
					fileHandlers = append(fileHandlers, autoHandler{name: m[1], kind: "kafka", file: rel, code: ref})
					addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
				}
			}
			if fileHasKafka && strings.Contains(line, "topic") {
				for _, m := range reAutoTSKafkaTopic.FindAllStringSubmatch(line, -1) {
					t := m[1]
					if autoLooksLikeTopic(t) {
						allTopics[t] = ref
						if inSubscribeWindow > 0 {
							consumeTopics[t] = ref
						} else if inSendWindow > 0 {
							produceTopics[t] = ref
							fileUsesKafkaP = true
							fileTopics = append(fileTopics, t)
						}
					}
				}
				for _, m := range reAutoTSKafkaTopics.FindAllStringSubmatch(line, -1) {
					for _, sm := range reAutoTSStringLit.FindAllStringSubmatch(m[1], -1) {
						t := sm[1]
						if autoLooksLikeTopic(t) {
							allTopics[t] = ref
							if inSubscribeWindow > 0 {
								consumeTopics[t] = ref
							}
						}
					}
				}
			}

			if (strings.Contains(line, ".query") || strings.Contains(line, ".execute")) && reAutoTSPGQuery.MatchString(line) {
				if reAutoTSSQLWrite.MatchString(line) {
					fileWritesDB = true
					addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
					addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
				} else {
					fileReadsDB = true
					addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				}
			} else if (strings.Contains(lowerLine, "pool") || strings.Contains(lowerLine, "client") || strings.Contains(lowerLine, "sql")) &&
				(containsFoldASCII(line, "insert into") || containsFoldASCII(line, "update ") || containsFoldASCII(line, "delete from")) && reAutoTSSQLWrite.MatchString(line) {
				fileWritesDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
			} else if (strings.Contains(lowerLine, "from ") || strings.Contains(lowerLine, "where ")) && containsFoldASCII(line, "select") && reAutoTSSQLRead.MatchString(line) {
				fileReadsDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
			}

			if (strings.Contains(line, ".find") && reAutoTSPrismaRead.MatchString(line)) || (strings.Contains(lowerLine, "db.") && strings.Contains(line, ".select(") && reAutoTSDrizzleRd.MatchString(line)) {
				fileReadsDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
			}
			if (strings.Contains(lowerLine, "prisma.") && reAutoTSPrismaWrite.MatchString(line)) || (strings.Contains(lowerLine, "db.") && reAutoTSDrizzleWr.MatchString(line)) {
				fileWritesDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
			}

			if (strings.Contains(lowerLine, "redis") || strings.Contains(lowerLine, "rdb") || strings.Contains(lowerLine, "cache")) && reAutoTSRedisOp.MatchString(lowerLine) {
				fileUsesRedis = true
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
			}
			if strings.Contains(line, "fetch(") && reAutoTSFetch.MatchString(line) {
				fileUsesHTTP = true
				addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP fetch calls", ref)
			}
		}

		for i := range fileHandlers {
			fileHandlers[i].readsDB = fileReadsDB
			fileHandlers[i].writesDB = fileWritesDB
			fileHandlers[i].usesRedis = fileUsesRedis
			fileHandlers[i].usesKafkaP = fileUsesKafkaP
			fileHandlers[i].usesHTTP = fileUsesHTTP
			fileHandlers[i].topics = fileTopics
			sd.handlers = append(sd.handlers, fileHandlers[i])
		}
	}

	if _, hasKafka := sd.gateways["gw_kafka"]; hasKafka {
		if len(produceTopics) == 0 && len(allTopics) > 0 {
			for t, ref := range allTopics {
				if _, isConsume := consumeTopics[t]; !isConsume {
					produceTopics[t] = ref
				}
			}
		}
		for _, topic := range autoSortedMapKeys(produceTopics) {
			sinkName := "kafka:" + topic
			addAutoSink(sd, sinkName, sinkName, "Kafka produce topic "+topic, produceTopics[topic])
		}
		if len(produceTopics) == 0 {
			addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", "")
		}
		for _, topic := range autoSortedMapKeys(consumeTopics) {
			key := "KAFKA " + topic
			if !routeSeen[key] {
				routeSeen[key] = true
				sd.routes = append(sd.routes, autoRoute{method: "KAFKA", path: topic, code: consumeTopics[topic]})
			}
		}
	}
	return nil
}

// --- Lightweight Rust / Python / Ruby scanners ---

var (
	reAutoRustActixAttr = regexp.MustCompile(`#\[(get|post|put|delete|patch)\s*\(\s*"(/[^"]*)"`)
	reAutoRustAxumRoute = regexp.MustCompile(`\.route\s*\(\s*"(/[^"]*)"\s*,\s*(?:axum::routing::)?(get|post|put|delete|patch)\s*\(\s*([A-Za-z0-9_:]+)`)
	reAutoRustFn        = regexp.MustCompile(`^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*\(`)
	reAutoRustSQLRead   = regexp.MustCompile(`sqlx::query|diesel::|fetch_one|fetch_all|fetch_optional|\.select\(`)
	reAutoRustSQLWrite  = regexp.MustCompile(`diesel::(?:insert_into|update|delete)|\.execute\(|(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoRustRedis     = regexp.MustCompile(`redis::cmd|deadpool_redis|redis_conn|\.set_nx\(|\.get\(`)
	reAutoRustKafka     = regexp.MustCompile(`FutureProducer|StreamConsumer|rdkafka|\.send\(|FutureRecord::to`)
	reAutoRustHTTP      = regexp.MustCompile(`reqwest::Client|reqwest::get`)

	reAutoPyRoute       = regexp.MustCompile(`@(?:[A-Za-z_]\w*)\.(get|post|put|delete|patch|route)\s*\(\s*['"](/[^'"]*)['"]`)
	reAutoPyCeleryTask  = regexp.MustCompile(`@(?:[A-Za-z_]\w*)\.(?:task|shared_task)`)
	reAutoPyDef         = regexp.MustCompile(`^\s*(?:async\s+)?def\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*\(`)
	reAutoPySQLWrite    = regexp.MustCompile(`session\.(?:add|delete|commit)|\.objects\.(?:create|update|get_or_create)|(?i)\b(?:INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b`)
	reAutoPySQLRead     = regexp.MustCompile(`session\.(?:execute|query)|\.objects\.(?:filter|get)|(?i)\bSELECT\b`)
	reAutoPyRedis       = regexp.MustCompile(`\b(?:redis|aioredis|rdb|cache)\.(?:get|set|setnx|hset|zadd|incr)\b`)
	reAutoPyKafka       = regexp.MustCompile(`AIOKafkaConsumer|AIOKafkaProducer|KafkaConsumer|KafkaProducer|\.send\(`)
	reAutoPyHTTP        = regexp.MustCompile(`\b(?:httpx|requests|aiohttp)\.(?:get|post|put|request|ClientSession)\b`)

	reAutoRbRoute       = regexp.MustCompile(`^\s*(get|post|put|patch|delete)\s+['"](/[^'"]*)['"]`)
	reAutoRbClass       = regexp.MustCompile(`class\s+([A-Za-z0-9_:]+)\s*<`)
	reAutoRbDef         = regexp.MustCompile(`^\s*def\s+([a-zA-Z_][a-zA-Z0-9_!?]*)\b`)
	reAutoRbSQLWrite    = regexp.MustCompile(`ActiveRecord::Base\.transaction|\.create!|\.update!|\.save!|\.destroy!`)
	reAutoRbSQLRead     = regexp.MustCompile(`\.find_by|\.where\(|\.pluck\(|PG::Connection`)
	reAutoRbRedis       = regexp.MustCompile(`Redis\.current|\$redis|redis\.(?:get|set|setnx|hset)`)
	reAutoRbKafka       = regexp.MustCompile(`Karafka|produce_sync|Rdkafka`)
	reAutoRbHTTP        = regexp.MustCompile(`Net::HTTP|Faraday\.|HTTParty\.`)
)

func scanAutoRustFilesFS(fsys fs.FS, files []string, sd *autoScanData) error {
	if len(files) == 0 {
		return nil
	}
	if sd.language == "" {
		sd.language = "rust"
	}
	routeSeen := map[string]bool{}
	for _, r := range sd.routes {
		routeSeen[r.method+" "+r.path] = true
	}

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := strings.Contains(rawStr, "rdkafka") ||
			strings.Contains(rawStr, "FutureProducer") ||
			strings.Contains(rawStr, "StreamConsumer") ||
			strings.Contains(rawStr, "FutureRecord")
		lines := strings.Split(rawStr, "\n")
		var readsDB, writesDB, usesRedis, usesKafkaP, usesHTTP bool
		var fileHandlers []autoHandler
		pendingRoute := ""

		for idx, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "//") {
				continue
			}
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if strings.HasPrefix(trimmed, "#[") {
				if m := reAutoRustActixAttr.FindStringSubmatch(line); m != nil {
					method := strings.ToUpper(m[1])
					routePath := m[2]
					pendingRoute = method + " " + routePath
					if !routeSeen[pendingRoute] {
						routeSeen[pendingRoute] = true
						sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, code: ref})
					}
					addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
				}
			}
			if strings.Contains(line, ".route(") {
				if m := reAutoRustAxumRoute.FindStringSubmatch(line); m != nil {
					method := strings.ToUpper(m[2])
					routePath := m[1]
					hName := m[3]
					key := method + " " + routePath
					if !routeSeen[key] {
						routeSeen[key] = true
						sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, handler: hName, code: ref})
					}
					addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
					fileHandlers = append(fileHandlers, autoHandler{name: hName, kind: "http", file: rel, code: ref})
				}
			}
			if strings.Contains(line, "fn ") {
				if m := reAutoRustFn.FindStringSubmatch(line); m != nil {
					fnName := m[1]
					if pendingRoute != "" {
						if len(sd.routes) > 0 && sd.routes[len(sd.routes)-1].handler == "" {
							sd.routes[len(sd.routes)-1].handler = fnName
						}
						fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "http", file: rel, code: ref})
						pendingRoute = ""
					} else if looksLikeDomainHandlerName(fnName) {
						fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "handler", file: rel, code: ref})
					}
				}
			}
			if (strings.Contains(line, "diesel::") || strings.Contains(line, ".execute(") || containsFoldASCII(line, "insert into") || containsFoldASCII(line, "update ") || containsFoldASCII(line, "delete from")) && reAutoRustSQLWrite.MatchString(line) {
				writesDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
			} else if (strings.Contains(line, "sqlx::") || strings.Contains(line, "diesel::") || strings.Contains(line, "fetch_") || strings.Contains(line, ".select(")) && reAutoRustSQLRead.MatchString(line) {
				readsDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
			}
			if (strings.Contains(line, "redis") || strings.Contains(line, ".set_nx(") || strings.Contains(line, ".get(")) && reAutoRustRedis.MatchString(line) {
				usesRedis = true
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
			}
			if (fileHasKafka || strings.Contains(line, "rdkafka") || strings.Contains(line, "FutureProducer") || strings.Contains(line, "StreamConsumer") || strings.Contains(line, "FutureRecord")) && reAutoRustKafka.MatchString(line) {
				lowerLine := strings.ToLower(line)
				if strings.Contains(line, "rdkafka") || strings.Contains(line, "FutureProducer") || strings.Contains(line, "StreamConsumer") || strings.Contains(line, "FutureRecord") || strings.Contains(lowerLine, "producer") || strings.Contains(lowerLine, "kafka") {
					usesKafkaP = true
					addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
					addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", ref)
				}
			}
			if strings.Contains(line, "reqwest::") && reAutoRustHTTP.MatchString(line) {
				usesHTTP = true
				addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP API calls", ref)
			}
		}

		for i := range fileHandlers {
			fileHandlers[i].readsDB = readsDB
			fileHandlers[i].writesDB = writesDB
			fileHandlers[i].usesRedis = usesRedis
			fileHandlers[i].usesKafkaP = usesKafkaP
			fileHandlers[i].usesHTTP = usesHTTP
			sd.handlers = append(sd.handlers, fileHandlers[i])
		}
	}
	return nil
}

func scanAutoPythonFilesFS(fsys fs.FS, files []string, sd *autoScanData) error {
	if len(files) == 0 {
		return nil
	}
	if sd.language == "" {
		sd.language = "python"
	}
	routeSeen := map[string]bool{}
	for _, r := range sd.routes {
		routeSeen[r.method+" "+r.path] = true
	}

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := strings.Contains(rawStr, "aiokafka") ||
			strings.Contains(rawStr, "AIOKafka") ||
			strings.Contains(rawStr, "KafkaConsumer") ||
			strings.Contains(rawStr, "KafkaProducer") ||
			strings.Contains(rawStr, "confluent_kafka")
		fileHasCelery := strings.Contains(rawStr, "celery")
		lines := strings.Split(rawStr, "\n")
		var readsDB, writesDB, usesRedis, usesKafkaP, usesHTTP bool
		var fileHandlers []autoHandler
		pendingKind := ""

		for idx, line := range lines {
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if m := reAutoPyRoute.FindStringSubmatch(line); m != nil {
				method := strings.ToUpper(m[1])
				if method == "ROUTE" {
					method = "ANY"
				}
				routePath := m[2]
				key := method + " " + routePath
				if !routeSeen[key] {
					routeSeen[key] = true
					sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, code: ref})
				}
				addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
				pendingKind = "http"
			} else if reAutoPyCeleryTask.MatchString(line) {
				pendingKind = "queue"
				if fileHasCelery {
					addAutoGateway(sd, "gw_queue", "external", "Job Queue (Celery)", "Distributed background task queue", ref)
					addAutoSink(sd, "queue:enqueue", "queue:enqueue", "Background task enqueue (Celery)", ref)
				}
			}
			if m := reAutoPyDef.FindStringSubmatch(line); m != nil {
				fnName := m[1]
				if pendingKind != "" {
					if pendingKind == "http" && len(sd.routes) > 0 && sd.routes[len(sd.routes)-1].handler == "" {
						sd.routes[len(sd.routes)-1].handler = fnName
					}
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: pendingKind, file: rel, code: ref})
					pendingKind = ""
				} else if looksLikeDomainHandlerName(fnName) {
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: "handler", file: rel, code: ref})
				}
			}
			if reAutoPySQLWrite.MatchString(line) {
				writesDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
			} else if reAutoPySQLRead.MatchString(line) {
				readsDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
			}
			if reAutoPyRedis.MatchString(line) {
				usesRedis = true
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
			}
			if (fileHasKafka || strings.Contains(line, "AIOKafka") || strings.Contains(line, "KafkaConsumer") || strings.Contains(line, "KafkaProducer")) && reAutoPyKafka.MatchString(line) {
				usesKafkaP = true
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
				addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", ref)
			}
			if reAutoPyHTTP.MatchString(line) {
				usesHTTP = true
				addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP API calls", ref)
			}
		}

		for i := range fileHandlers {
			fileHandlers[i].readsDB = readsDB
			fileHandlers[i].writesDB = writesDB
			fileHandlers[i].usesRedis = usesRedis
			fileHandlers[i].usesKafkaP = usesKafkaP
			fileHandlers[i].usesHTTP = usesHTTP
			sd.handlers = append(sd.handlers, fileHandlers[i])
		}
	}
	return nil
}

func scanAutoRubyFilesFS(fsys fs.FS, files []string, sd *autoScanData) error {
	if len(files) == 0 {
		return nil
	}
	if sd.language == "" {
		sd.language = "ruby"
	}
	routeSeen := map[string]bool{}
	for _, r := range sd.routes {
		routeSeen[r.method+" "+r.path] = true
	}

	for _, rel := range files {
		raw, err := fs.ReadFile(fsys, rel)
		if err != nil {
			continue
		}
		sd.files++
		rawStr := string(raw)
		fileHasKafka := strings.Contains(rawStr, "Karafka") || strings.Contains(rawStr, "Rdkafka") || strings.Contains(rawStr, "produce_sync")
		lines := strings.Split(rawStr, "\n")
		var readsDB, writesDB, usesRedis, usesKafkaP, usesHTTP bool
		var fileHandlers []autoHandler
		curClass := ""

		for idx, line := range lines {
			ref := fmt.Sprintf("%s:%d", rel, idx+1)
			if m := reAutoRbClass.FindStringSubmatch(line); m != nil {
				curClass = m[1]
			}
			if m := reAutoRbRoute.FindStringSubmatch(line); m != nil {
				method := strings.ToUpper(m[1])
				routePath := m[2]
				key := method + " " + routePath
				if !routeSeen[key] {
					routeSeen[key] = true
					sd.routes = append(sd.routes, autoRoute{method: method, path: routePath, code: ref})
				}
				addAutoSink(sd, "http:response", "http:response", "HTTP response emitted to caller", "")
			}
			if m := reAutoRbDef.FindStringSubmatch(line); m != nil {
				fnName := m[1]
				if curClass != "" {
					fnName = curClass + "." + fnName
				}
				if looksLikeDomainHandlerName(m[1]) || m[1] == "perform" || m[1] == "consume" {
					kind := "handler"
					if m[1] == "consume" && (fileHasKafka || sd.gateways["gw_kafka"] != nil) {
						kind = "kafka"
					} else if m[1] == "perform" {
						kind = "queue"
					}
					fileHandlers = append(fileHandlers, autoHandler{name: fnName, kind: kind, file: rel, code: ref})
				}
			}
			if reAutoRbSQLWrite.MatchString(line) {
				writesDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
				addAutoSink(sd, "pg:exec", "pg:exec", "SQL write statements (INSERT/UPDATE/DELETE)", ref)
			} else if reAutoRbSQLRead.MatchString(line) {
				readsDB = true
				addAutoGateway(sd, "gw_postgres", "state", "PostgreSQL / SQL", "SQL queries and transactions", ref)
			}
			if reAutoRbRedis.MatchString(line) {
				usesRedis = true
				addAutoGateway(sd, "gw_redis", "state", "Redis", "Redis cache and coordination reads/writes", ref)
			}
			if (fileHasKafka || strings.Contains(line, "Karafka") || strings.Contains(line, "Rdkafka")) && reAutoRbKafka.MatchString(line) {
				usesKafkaP = true
				addAutoGateway(sd, "gw_kafka", "external", "Kafka Broker", "Kafka event stream", ref)
				addAutoSink(sd, "kafka:produce", "kafka:produce", "Kafka producer output stream", ref)
			}
			if reAutoRbHTTP.MatchString(line) {
				usesHTTP = true
				addAutoGateway(sd, "gw_http", "external", "Outbound HTTP", "External HTTP API calls", ref)
			}
		}

		for i := range fileHandlers {
			fileHandlers[i].readsDB = readsDB
			fileHandlers[i].writesDB = writesDB
			fileHandlers[i].usesRedis = usesRedis
			fileHandlers[i].usesKafkaP = usesKafkaP
			fileHandlers[i].usesHTTP = usesHTTP
			sd.handlers = append(sd.handlers, fileHandlers[i])
		}
	}
	return nil
}

func containsFoldASCII(s, substr string) bool {
	n := len(substr)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	first := substr[0]
	firstUpper := first
	if first >= 'a' && first <= 'z' {
		firstUpper = first - ('a' - 'A')
	}
	for i := 0; i <= len(s)-n; i++ {
		c := s[i]
		if c != first && c != firstUpper {
			continue
		}
		if strings.EqualFold(s[i:i+n], substr) {
			return true
		}
	}
	return false
}

func looksLikeDomainHandlerName(fn string) bool {
	lower := strings.ToLower(fn)
	for _, pfx := range []string{"handle", "process", "consume", "create", "update", "charge", "refund", "transfer", "apply", "execute", "dispatch", "ingest", "reconcile", "settle"} {
		if strings.HasPrefix(lower, pfx) {
			return true
		}
	}
	return false
}

func autoNextAppRoute(relPath string) (string, bool) {
	p := filepath.ToSlash(relPath)
	if !strings.HasPrefix(path.Base(p), "route.") {
		return "", false
	}
	for _, marker := range []string{"src/app/", "app/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			sub := strings.TrimPrefix(p[idx+len(marker):], "/")
			dir := path.Dir(sub)
			if dir == "." || dir == "" {
				return "/", true
			}
			return "/" + dir, true
		}
	}
	return "", false
}

func autoNextPagesRoute(relPath string) (string, bool) {
	p := filepath.ToSlash(relPath)
	for _, marker := range []string{"src/pages/api/", "pages/api/"} {
		if idx := strings.Index(p, marker); idx >= 0 {
			sub := p[idx+len(marker):]
			sub = strings.TrimSuffix(sub, path.Ext(sub))
			sub = strings.TrimSuffix(sub, "/index")
			if sub == "" || sub == "index" {
				return "/api", true
			}
			return "/api/" + sub, true
		}
	}
	return "", false
}

func stripAutoJSComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	var quote byte
	inLine, inBlock := false, false
	for i := 0; i < n; i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				b.WriteByte('\n')
			}
			continue
		}
		if inBlock {
			if c == '\n' {
				b.WriteByte('\n')
			} else if c == '*' && i+1 < n && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && i+1 < n {
				i++
				b.WriteByte(src[i])
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote = c
			b.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < n {
			if src[i+1] == '/' {
				inLine = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlock = true
				i++
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

func makeAutoID(prefix, raw string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('_')
	prevUS := true
	for _, r := range strings.ToLower(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevUS = false
		default:
			if !prevUS {
				b.WriteByte('_')
				prevUS = true
			}
		}
	}
	s := strings.TrimRight(b.String(), "_")
	if s == prefix {
		return prefix + "_node"
	}
	return s
}

func cleanAutoName(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimPrefix(s, "@")
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return strings.Trim(b.String(), "-_")
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func containsStr(slice []string, want string) bool {
	for _, s := range slice {
		if s == want {
			return true
		}
	}
	return false
}

func limitStrings(slice []string, max int) []string {
	if len(slice) <= max {
		return slice
	}
	return slice[:max]
}

func autoSortedMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func autoSortedGatewayKeys(m map[string]*autoGateway) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func autoSortedSinkKeys(m map[string]*autoSink) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
