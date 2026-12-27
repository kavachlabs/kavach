// Package core provides stdlib-only repository detection, Go/TS AST static
// diagnostics, rule scanning, and monorepo subservice discovery over fs.FS.
package core

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kavachlabs/kavach/internal/scanutil"
)

// Supported language identifiers.
const (
	LangGo         = "go"
	LangTypeScript = "typescript"
	LangRust       = "rust"
	LangPython     = "python"
	LangRuby       = "ruby"
	LangJava       = "java"
	LangKotlin     = "kotlin"
	LangCSharp     = "csharp"
	LangPHP        = "php"
	LangElixir     = "elixir"
	LangCPP        = "cpp"
	LangUnknown    = "unknown"
)

// Driver describes a detected I/O framework or client library.
type Driver struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	Category   string `json:"category"` // database, cache, queue, http, rpc
	ImportPath string `json:"import_path"`
	Adapter    string `json:"adapter"`
	Source     string `json:"source"` // go.mod, ast, package.json, Cargo.toml, pyproject.toml, requirements.txt, Gemfile
	Version    string `json:"version,omitempty"`
}

// Detection summarizes the language, service name, manifests, and drivers
// discovered in a repository.
type Detection struct {
	Dir       string   `json:"dir"`
	Service   string   `json:"service"`
	Language  string   `json:"language"`
	Languages []string `json:"languages,omitempty"`
	Module    string   `json:"module,omitempty"`
	Manifests []string `json:"manifests,omitempty"`
	Drivers   []Driver `json:"drivers"`
}

// DiscoveredService describes a candidate service root found during monorepo discovery.
type DiscoveredService struct {
	Subpath              string   `json:"subpath"`
	Service              string   `json:"service"`
	Language             string   `json:"language"`
	Drivers              []Driver `json:"drivers"`
	StatefulDriversCount int      `json:"stateful_drivers_count"`
	HandlersCount        int      `json:"handlers_count"`
}

type driverSpec struct {
	matchPrefix string
	driver      Driver
}

func makeGoDriverSpecs(rows [][4]string) []driverSpec {
	out := make([]driverSpec, len(rows))
	for i, r := range rows {
		out[i] = driverSpec{
			matchPrefix: r[0],
			driver:      Driver{Name: r[1], Language: LangGo, Category: r[2], ImportPath: r[0], Adapter: r[3]},
		}
	}
	return out
}

func makeDriverMap(lang string, rows [][4]string) map[string]Driver {
	out := make(map[string]Driver, len(rows))
	for _, r := range rows {
		out[r[0]] = Driver{Name: r[1], Language: lang, Category: r[2], ImportPath: r[0], Adapter: r[3]}
	}
	return out
}

var goManifestDrivers = makeGoDriverSpecs([][4]string{
	{"github.com/jackc/pgx/v5", "pgx/v5", "database", "kavachpgx"},
	{"github.com/jackc/pgx", "pgx/v5", "database", "kavachpgx"},
	{"gorm.io/gorm", "gorm", "database", "kavachpgx"},
	{"gorm.io/driver/postgres", "gorm", "database", "kavachpgx"},
	{"entgo.io/ent", "ent", "database", "kavachpgx"},
	{"github.com/jmoiron/sqlx", "sqlx", "database", "kavachpgx"},
	{"github.com/ClickHouse/clickhouse-go", "clickhouse-go", "database", "kavach-clickhouse"},
	{"github.com/redis/go-redis/v9", "go-redis/v9", "cache", "kavachredis"},
	{"github.com/redis/go-redis", "go-redis/v9", "cache", "kavachredis"},
	{"github.com/go-redis/redis", "go-redis/v9", "cache", "kavachredis"},
	{"github.com/twmb/franz-go", "franz-go", "queue", "kavachkgo"},
	{"github.com/segmentio/kafka-go", "kafka-go", "queue", "kavachkgo"},
	{"github.com/IBM/sarama", "sarama", "queue", "kavachkgo"},
	{"github.com/Shopify/sarama", "sarama", "queue", "kavachkgo"},
	{"github.com/nats-io/nats.go", "nats", "queue", "kavach-nats"},
	{"github.com/rabbitmq/amqp091-go", "amqp091-go", "queue", "kavach-amqp"},
	{"github.com/riverqueue/river", "river", "queue", "kavach-river"},
	{"go.temporal.io/sdk", "temporal", "queue", "kavach-temporal"},
	{"github.com/gin-gonic/gin", "gin", "http", "kavachhttp"},
	{"github.com/go-chi/chi", "chi", "http", "kavachhttp"},
	{"github.com/labstack/echo", "echo", "http", "kavachhttp"},
	{"github.com/gofiber/fiber", "fiber", "http", "kavachhttp"},
	{"google.golang.org/grpc", "grpc", "rpc", "kavachgrpc"},
	{"connectrpc.com/connect", "connectrpc", "rpc", "kavach-connect"},
})

var goStdlibDrivers = map[string]Driver{
	"database/sql": {Name: "database/sql", Language: LangGo, Category: "database", ImportPath: "database/sql", Adapter: "kavachpgx", Source: "ast"},
	"net/http":     {Name: "net/http", Language: LangGo, Category: "http", ImportPath: "net/http", Adapter: "kavachhttp", Source: "ast"},
}

var tsManifestDrivers = makeDriverMap(LangTypeScript, [][4]string{
	{"pg", "pg", "database", "@kavachlabs/pg"},
	{"@kavachlabs/pg", "pg", "database", "@kavachlabs/pg"},
	{"prisma", "prisma", "database", "@kavachlabs/pg"},
	{"@prisma/client", "prisma", "database", "@kavachlabs/pg"},
	{"drizzle-orm", "drizzle-orm", "database", "@kavachlabs/pg"},
	{"@mikro-orm/core", "mikro-orm", "database", "@kavachlabs/pg"},
	{"mikro-orm", "mikro-orm", "database", "@kavachlabs/pg"},
	{"typeorm", "typeorm", "database", "@kavachlabs/pg"},
	{"sequelize", "sequelize", "database", "@kavachlabs/pg"},
	{"knex", "knex", "database", "@kavachlabs/pg"},
	{"ioredis", "ioredis", "cache", "@kavachlabs/ioredis"},
	{"@kavachlabs/ioredis", "ioredis", "cache", "@kavachlabs/ioredis"},
	{"redis", "redis", "cache", "@kavachlabs/ioredis"},
	{"kafkajs", "kafkajs", "queue", "@kavachlabs/kafkajs"},
	{"@kavachlabs/kafkajs", "kafkajs", "queue", "@kavachlabs/kafkajs"},
	{"bullmq", "bullmq", "queue", "@kavachlabs/bullmq"},
	{"amqplib", "amqplib", "queue", "@kavachlabs/amqplib"},
	{"express", "express", "http", "@kavachlabs/http"},
	{"fastify", "fastify", "http", "@kavachlabs/http"},
	{"hono", "hono", "http", "@kavachlabs/http"},
	{"next", "next", "http", "@kavachlabs/http"},
	{"@nestjs/core", "@nestjs/core", "http", "@kavachlabs/http"},
	{"@kavachlabs/http", "node:http", "http", "@kavachlabs/http"},
	{"stripe", "stripe", "rpc", "@kavachlabs/stripe"},
})

var tsStdlibDrivers = map[string]Driver{
	"http":      {Name: "node:http", Language: LangTypeScript, Category: "http", ImportPath: "node:http", Adapter: "@kavachlabs/http", Source: "ast"},
	"node:http": {Name: "node:http", Language: LangTypeScript, Category: "http", ImportPath: "node:http", Adapter: "@kavachlabs/http", Source: "ast"},
}

var rustManifestDrivers = makeDriverMap(LangRust, [][4]string{
	{"axum", "axum", "http", "kavach-axum"},
	{"actix-web", "actix-web", "http", "kavach-actix"},
	{"sqlx", "sqlx", "database", "kavach-sqlx"},
	{"diesel", "diesel", "database", "kavach-diesel"},
	{"sea-orm", "sea-orm", "database", "kavach-sea-orm"},
	{"tokio-postgres", "tokio-postgres", "database", "kavach-postgres"},
	{"redis", "redis", "cache", "kavach-redis"},
	{"deadpool-redis", "deadpool-redis", "cache", "kavach-redis"},
	{"rdkafka", "rdkafka", "queue", "kavach-rdkafka"},
	{"lapin", "lapin", "queue", "kavach-lapin"},
	{"tonic", "tonic", "rpc", "kavach-tonic"},
})

var pythonManifestDrivers = makeDriverMap(LangPython, [][4]string{
	{"sqlalchemy", "sqlalchemy", "database", "kavach-sqlalchemy"},
	{"asyncpg", "asyncpg", "database", "kavach-asyncpg"},
	{"psycopg", "psycopg", "database", "kavach-psycopg"},
	{"psycopg-binary", "psycopg", "database", "kavach-psycopg"},
	{"psycopg2", "psycopg", "database", "kavach-psycopg"},
	{"psycopg2-binary", "psycopg", "database", "kavach-psycopg"},
	{"django", "django", "http", "kavach-django"},
	{"fastapi", "fastapi", "http", "kavach-fastapi"},
	{"celery", "celery", "queue", "kavach-celery"},
	{"redis", "redis", "cache", "kavach-redis"},
	{"aiokafka", "aiokafka", "queue", "kavach-aiokafka"},
})

var rubyManifestDrivers = makeDriverMap(LangRuby, [][4]string{
	{"activerecord", "activerecord", "database", "kavach-activerecord"},
	{"pg", "pg", "database", "kavach-pg"},
	{"redis", "redis", "cache", "kavach-redis"},
	{"sidekiq", "sidekiq", "queue", "kavach-sidekiq"},
	{"karafka", "karafka", "queue", "kavach-karafka"},
})

var javaManifestDrivers = makeDriverMap(LangJava, [][4]string{
	{"postgresql", "postgresql", "database", "kavach-jdbc"},
	{"hibernate", "hibernate", "database", "kavach-jdbc"},
	{"spring-boot-starter-data-jpa", "spring-data-jpa", "database", "kavach-jdbc"},
	{"spring-kafka", "spring-kafka", "queue", "kavach-kafka"},
	{"kafka-clients", "kafka-clients", "queue", "kavach-kafka"},
	{"jedis", "jedis", "cache", "kavach-redis"},
	{"lettuce-core", "lettuce", "cache", "kavach-redis"},
	{"spring-boot-starter-web", "spring-web", "http", "kavach-http"},
})

var phpManifestDrivers = makeDriverMap(LangPHP, [][4]string{
	{"laravel/framework", "laravel", "http", "kavach-php"},
	{"doctrine/orm", "doctrine", "database", "kavach-php-db"},
	{"predis/predis", "predis", "cache", "kavach-redis"},
	{"php-amqplib/php-amqplib", "amqp", "queue", "kavach-amqp"},
})

var elixirManifestDrivers = makeDriverMap(LangElixir, [][4]string{
	{"ecto", "ecto", "database", "kavach-ecto"},
	{"ecto_sql", "ecto_sql", "database", "kavach-ecto"},
	{"postgrex", "postgrex", "database", "kavach-ecto"},
	{"phoenix", "phoenix", "http", "kavach-phoenix"},
	{"oban", "oban", "queue", "kavach-oban"},
	{"broadway_kafka", "broadway_kafka", "queue", "kavach-kafka"},
	{"redix", "redix", "cache", "kavach-redis"},
})

func parseTextManifestDeps(fsys fs.FS, rel string, known map[string]Driver) (scanutil.ManifestResult, error) {
	raw, err := fs.ReadFile(fsys, rel)
	if err != nil {
		return scanutil.ManifestResult{}, err
	}
	low := strings.ToLower(string(raw))
	var res scanutil.ManifestResult
	for k := range known {
		if strings.Contains(low, strings.ToLower(k)) {
			res.Deps = append(res.Deps, scanutil.ManifestDep{Name: k})
		}
	}
	return res, nil
}

func parseJavaManifestFS(fsys fs.FS, rel string) (scanutil.ManifestResult, error) {
	return parseTextManifestDeps(fsys, rel, javaManifestDrivers)
}

func parsePHPManifestFS(fsys fs.FS, rel string) (scanutil.ManifestResult, error) {
	return parseTextManifestDeps(fsys, rel, phpManifestDrivers)
}

func parseElixirManifestFS(fsys fs.FS, rel string) (scanutil.ManifestResult, error) {
	return parseTextManifestDeps(fsys, rel, elixirManifestDrivers)
}

type manifestDescriptor struct {
	filename   string
	language   string
	parse      func(fs.FS, string) (scanutil.ManifestResult, error)
	driverMap  map[string]Driver
	isGoMod    bool
	discoverOK bool
}

var manifestTable = []manifestDescriptor{
	{filename: "go.mod", language: LangGo, parse: scanutil.ParseGoModFS, isGoMod: true, discoverOK: true},
	{filename: "package.json", language: LangTypeScript, parse: scanutil.ParsePackageJSONFS, driverMap: tsManifestDrivers, discoverOK: true},
	{filename: "Cargo.toml", language: LangRust, parse: scanutil.ParseCargoTomlFS, driverMap: rustManifestDrivers, discoverOK: true},
	{filename: "pyproject.toml", language: LangPython, parse: scanutil.ParsePyprojectTomlFS, driverMap: pythonManifestDrivers, discoverOK: true},
	{filename: "requirements.txt", language: LangPython, parse: scanutil.ParseRequirementsTxtFS, driverMap: pythonManifestDrivers},
	{filename: "Gemfile", language: LangRuby, parse: scanutil.ParseGemfileFS, driverMap: rubyManifestDrivers, discoverOK: true},
	{filename: "pom.xml", language: LangJava, parse: parseJavaManifestFS, driverMap: javaManifestDrivers, discoverOK: true},
	{filename: "build.gradle", language: LangJava, parse: parseJavaManifestFS, driverMap: javaManifestDrivers, discoverOK: true},
	{filename: "build.gradle.kts", language: LangKotlin, parse: parseJavaManifestFS, driverMap: javaManifestDrivers, discoverOK: true},
	{filename: "composer.json", language: LangPHP, parse: parsePHPManifestFS, driverMap: phpManifestDrivers, discoverOK: true},
	{filename: "mix.exs", language: LangElixir, parse: parseElixirManifestFS, driverMap: elixirManifestDrivers, discoverOK: true},
}

var manifestByName = func() map[string]manifestDescriptor {
	m := make(map[string]manifestDescriptor, len(manifestTable))
	for _, d := range manifestTable {
		m[d.filename] = d
	}
	return m
}()

// IsStatefulDriver reports whether d represents a stateful infrastructure driver
// (database, cache, or queue) rather than a standalone HTTP or RPC framework.
func IsStatefulDriver(d Driver) bool {
	return d.Category == "database" || d.Category == "cache" || d.Category == "queue"
}

// HasStatefulDrivers reports whether drivers contains at least one stateful
// infrastructure driver (database, cache, or queue).
func HasStatefulDrivers(drivers []Driver) bool {
	for _, d := range drivers {
		if IsStatefulDriver(d) {
			return true
		}
	}
	return false
}

// DetectRepo inspects go.mod, package.json, Cargo.toml, pyproject.toml,
// requirements.txt, and Gemfile under dir to detect the repository's primary
// language, service name, and I/O drivers.
func DetectRepo(dir string) (*Detection, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return DetectRepoFS(os.DirFS(absDir), absDir)
}

// DetectRepoFS inspects manifests in fsys to detect the repository's primary
// language, service name, and I/O drivers.
func DetectRepoFS(fsys fs.FS, rootLabel string) (*Detection, error) {
	if fsys == nil {
		return nil, fmt.Errorf("nil filesystem")
	}
	det := &Detection{
		Dir:      rootLabel,
		Language: LangUnknown,
		Drivers:  []Driver{},
	}

	seenDrivers := map[string]Driver{}
	langSet := map[string]bool{}

	for _, rel := range findManifestsFS(fsys) {
		det.Manifests = append(det.Manifests, rel)
		desc, ok := manifestByName[path.Base(rel)]
		if !ok {
			continue
		}
		langSet[desc.language] = true
		res, err := desc.parse(fsys, rel)
		if err != nil {
			continue
		}
		if desc.isGoMod {
			if det.Module == "" && res.Module != "" {
				det.Module = res.Module
			}
			if det.Service == "" && res.Module != "" {
				det.Service = scanutil.ServiceNameFromModule(res.Module)
			}
			for _, dep := range res.Deps {
				if d, ok := matchGoDriver(dep.Name, dep.Version, rel); ok {
					mergeDriver(seenDrivers, d)
				}
			}
			continue
		}
		if det.Service == "" && res.Name != "" {
			det.Service = scanutil.SanitizeServiceName(res.Name)
		}
		// Match non-@kavachlabs/* packages first so real driver versions win over SDK aliases.
		for pass := 0; pass < 2; pass++ {
			for _, dep := range res.Deps {
				isAlias := strings.HasPrefix(dep.Name, "@kavachlabs/")
				if (pass == 0 && isAlias) || (pass == 1 && !isAlias) {
					continue
				}
				if d, ok := desc.driverMap[dep.Name]; ok {
					d.Source = rel
					d.Version = dep.Version
					mergeDriver(seenDrivers, d)
				}
			}
		}
	}

	// Deterministic primary language priority across Tier 1 & Tier 2 backends.
	for _, lang := range []string{LangGo, LangTypeScript, LangRust, LangPython, LangRuby, LangJava, LangKotlin, LangCSharp, LangPHP, LangElixir, LangCPP} {
		if langSet[lang] {
			det.Languages = append(det.Languages, lang)
			if det.Language == LangUnknown {
				det.Language = lang
			}
		}
	}

	if det.Service == "" {
		base := path.Base(filepath.ToSlash(rootLabel))
		if base != "" && base != "." && base != "/" {
			det.Service = scanutil.SanitizeServiceName(base)
		}
	}
	if det.Service == "" {
		det.Service = "service"
	}

	det.Drivers = sortedDrivers(seenDrivers)
	return det, nil
}

// DiscoverServices walks dir up to depth 3 to discover monorepo subservices
// ranked by (StatefulDriversCount desc, HandlersCount desc).
func DiscoverServices(dir string) ([]DiscoveredService, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return DiscoverServicesFS(os.DirFS(absDir))
}

// DiscoverServicesFS walks fsys up to depth 3 across go.mod, package.json,
// Cargo.toml, pyproject.toml, and Gemfile, returning candidate services ranked
// by (StatefulDriversCount desc, HandlersCount desc).
func DiscoverServicesFS(fsys fs.FS) ([]DiscoveredService, error) {
	if fsys == nil {
		return nil, fmt.Errorf("nil filesystem")
	}

	candidateSet := map[string]bool{}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if p == "." {
				return walkErr
			}
			return nil
		}
		if d.IsDir() {
			if p != "." && (scanutil.ShouldSkipDiscoveryDir(d.Name()) || pathDepth(p) > 3) {
				return fs.SkipDir
			}
			return nil
		}
		if desc, ok := manifestByName[d.Name()]; ok && desc.discoverOK {
			dir := path.Dir(p)
			if dir == "." || pathDepth(dir) <= 3 {
				candidateSet[dir] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(candidateSet) == 0 {
		return []DiscoveredService{}, nil
	}

	dirs := scanutil.SortedMapKeys(candidateSet)

	type rankedService struct {
		svc          DiscoveredService
		tier         int
		hasGoOrTS    bool
		filesScanned int
	}

	ranked := make([]rankedService, 0, len(dirs))
	for _, dir := range dirs {
		subpath, label, subFS := dir, dir, fsys
		if dir == "." {
			subpath, label = "", ""
		} else {
			sub, subErr := fs.Sub(fsys, dir)
			if subErr != nil {
				return nil, subErr
			}
			subFS = sub
		}

		// Mask descendant candidate service directories so child subservices do
		// not leak handlers or drivers into a parent/root workspace candidate.
		subFS = scanutil.NewMaskedFS(subFS, scanutil.ChildServiceDirs(dir, dirs))

		det, detErr := DetectRepoFS(subFS, label)
		if detErr != nil {
			return nil, detErr
		}

		var hasGoMod, hasPkgJSON bool
		for _, m := range det.Manifests {
			switch path.Base(m) {
			case "go.mod":
				hasGoMod = true
			case "package.json":
				hasPkgJSON = true
			}
		}

		drivers, serviceName, lang := det.Drivers, det.Service, det.Language
		handlersCount, filesScanned := 0, 0
		if hasGoMod || hasPkgJSON {
			rep, scanErr := scanRepoFS(subFS, label, det, scanRepoOptions{
				summaryOnly: true,
				skipGo:      !hasGoMod,
				skipTS:      !hasPkgJSON,
			})
			if scanErr != nil {
				return nil, scanErr
			}
			drivers, serviceName, lang = rep.Drivers, rep.Service, rep.Language
			handlersCount, filesScanned = len(rep.Handlers), rep.FilesScanned
		}

		statefulCount := 0
		for _, drv := range drivers {
			if IsStatefulDriver(drv) {
				statefulCount++
			}
		}
		tier := classifyServiceDiscoveryTier(subpath, statefulCount, hasGoMod || hasPkgJSON, filesScanned)

		ranked = append(ranked, rankedService{
			svc: DiscoveredService{
				Subpath:              subpath,
				Service:              serviceName,
				Language:             lang,
				Drivers:              drivers,
				StatefulDriversCount: statefulCount,
				HandlersCount:        handlersCount,
			},
			tier:         tier,
			hasGoOrTS:    hasGoMod || hasPkgJSON,
			filesScanned: filesScanned,
		})
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].tier != ranked[j].tier {
			return ranked[i].tier > ranked[j].tier
		}
		si, sj := ranked[i].svc, ranked[j].svc
		if si.StatefulDriversCount != sj.StatefulDriversCount {
			return si.StatefulDriversCount > sj.StatefulDriversCount
		}
		if si.HandlersCount != sj.HandlersCount {
			return si.HandlersCount > sj.HandlersCount
		}
		if len(si.Drivers) != len(sj.Drivers) {
			return len(si.Drivers) > len(sj.Drivers)
		}
		hasFilesI := !ranked[i].hasGoOrTS || ranked[i].filesScanned > 0
		hasFilesJ := !ranked[j].hasGoOrTS || ranked[j].filesScanned > 0
		if hasFilesI != hasFilesJ {
			return hasFilesI
		}
		if di, dj := pathDepth(si.Subpath), pathDepth(sj.Subpath); di != dj {
			return di < dj
		}
		return si.Subpath < sj.Subpath
	})

	services := make([]DiscoveredService, len(ranked))
	for i, r := range ranked {
		services[i] = r.svc
	}
	return services, nil
}

// classifyServiceDiscoveryTier assigns a discovery priority bucket:
//   - 3: primary stateful service (real stateful drivers and non-auxiliary subpath)
//   - 2: auxiliary/shared/CLI/driver-adapter/workspace-stub stateful module
//   - 1: non-stateful module (e.g. frontend or pure type/library package)
//   - 0: test-only or conformance module
func classifyServiceDiscoveryTier(subpath string, statefulCount int, hasGoOrTS bool, filesScanned int) int {
	if isTestSubpath(subpath) {
		return 0
	}
	if statefulCount == 0 {
		return 1
	}
	if isAuxiliarySubpath(subpath) || (hasGoOrTS && filesScanned == 0) {
		return 2
	}
	return 3
}

func isTestSubpath(subpath string) bool {
	if subpath == "" {
		return false
	}
	for _, seg := range strings.Split(strings.ToLower(subpath), "/") {
		if scanutil.IsTestHelperDirName(seg) || seg == "conformance" {
			return true
		}
	}
	return false
}

func isAuxiliarySubpath(subpath string) bool {
	if subpath == "" {
		return false
	}
	segs := strings.Split(strings.ToLower(subpath), "/")
	first, last := segs[0], segs[len(segs)-1]

	if first == "cmd" || first == "cli" || last == "cli" ||
		scanutil.HasAnySuffix(last, "-cli", "_cli", "shared", "common", "-types", "_types") ||
		last == "util" || last == "utils" || last == "types" || last == "rivertype" {
		return true
	}
	for _, seg := range segs {
		switch seg {
		case "shared", "common", "utils", "util",
			"driver", "drivers", "riverdriver",
			"adapter", "adapters",
			"sdk", "sdks",
			"migrate", "migrations", "migrator",
			"tool", "tools":
			return true
		}
	}
	return false
}

func pathDepth(p string) int {
	if p == "" || p == "." {
		return 0
	}
	return strings.Count(p, "/") + 1
}

func findManifestsFS(fsys fs.FS) []string {
	var found []string
	for _, desc := range manifestTable {
		if st, err := fs.Stat(fsys, desc.filename); err == nil && !st.IsDir() {
			found = append(found, desc.filename)
		}
	}
	if len(found) > 0 {
		return found
	}
	// Fallback: check up to depth 2 for monorepo roots.
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() || scanutil.ShouldSkipDir(e.Name()) {
			continue
		}
		for _, desc := range manifestTable {
			p := path.Join(e.Name(), desc.filename)
			if st, err := fs.Stat(fsys, p); err == nil && !st.IsDir() {
				found = append(found, p)
			}
		}
	}
	sort.Strings(found)
	return found
}

func matchGoDriver(importPath, ver, source string) (Driver, bool) {
	for _, spec := range goManifestDrivers {
		if importPath == spec.matchPrefix || strings.HasPrefix(importPath, spec.matchPrefix+"/") {
			d := spec.driver
			d.Source = source
			d.Version = ver
			return d, true
		}
	}
	return Driver{}, false
}

func mergeDriver(seen map[string]Driver, d Driver) {
	key := d.Language + ":" + d.Name
	if prev, exists := seen[key]; exists {
		if prev.Version == "" && d.Version != "" {
			prev.Version = d.Version
			seen[key] = prev
		}
		return
	}
	seen[key] = d
}

func sortedDrivers(seen map[string]Driver) []Driver {
	out := make([]Driver, 0, len(seen))
	for _, d := range seen {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Category != out[j].Category {
			return out[i].Category < out[j].Category
		}
		return out[i].Name < out[j].Name
	})
	return out
}
