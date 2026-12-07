// Package core provides stdlib-only repository detection, Go/TS AST static
// diagnostics, rule scanning, and monorepo subservice discovery over fs.FS.
package core

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Supported language identifiers.
const (
	LangGo         = "go"
	LangTypeScript = "typescript"
	LangRust       = "rust"
	LangPython     = "python"
	LangRuby       = "ruby"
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

var goManifestDrivers = []driverSpec{
	{matchPrefix: "github.com/jackc/pgx/v5", driver: Driver{Name: "pgx/v5", Language: LangGo, Category: "database", ImportPath: "github.com/jackc/pgx/v5", Adapter: "kavachpgx"}},
	{matchPrefix: "github.com/jackc/pgx", driver: Driver{Name: "pgx/v5", Language: LangGo, Category: "database", ImportPath: "github.com/jackc/pgx", Adapter: "kavachpgx"}},
	{matchPrefix: "gorm.io/gorm", driver: Driver{Name: "gorm", Language: LangGo, Category: "database", ImportPath: "gorm.io/gorm", Adapter: "kavachpgx"}},
	{matchPrefix: "gorm.io/driver/postgres", driver: Driver{Name: "gorm", Language: LangGo, Category: "database", ImportPath: "gorm.io/driver/postgres", Adapter: "kavachpgx"}},
	{matchPrefix: "entgo.io/ent", driver: Driver{Name: "ent", Language: LangGo, Category: "database", ImportPath: "entgo.io/ent", Adapter: "kavachpgx"}},
	{matchPrefix: "github.com/jmoiron/sqlx", driver: Driver{Name: "sqlx", Language: LangGo, Category: "database", ImportPath: "github.com/jmoiron/sqlx", Adapter: "kavachpgx"}},
	{matchPrefix: "github.com/ClickHouse/clickhouse-go", driver: Driver{Name: "clickhouse-go", Language: LangGo, Category: "database", ImportPath: "github.com/ClickHouse/clickhouse-go", Adapter: "kavach-clickhouse"}},
	{matchPrefix: "github.com/redis/go-redis/v9", driver: Driver{Name: "go-redis/v9", Language: LangGo, Category: "cache", ImportPath: "github.com/redis/go-redis/v9", Adapter: "kavachredis"}},
	{matchPrefix: "github.com/redis/go-redis", driver: Driver{Name: "go-redis/v9", Language: LangGo, Category: "cache", ImportPath: "github.com/redis/go-redis", Adapter: "kavachredis"}},
	{matchPrefix: "github.com/go-redis/redis", driver: Driver{Name: "go-redis/v9", Language: LangGo, Category: "cache", ImportPath: "github.com/go-redis/redis", Adapter: "kavachredis"}},
	{matchPrefix: "github.com/twmb/franz-go", driver: Driver{Name: "franz-go", Language: LangGo, Category: "queue", ImportPath: "github.com/twmb/franz-go", Adapter: "kavachkgo"}},
	{matchPrefix: "github.com/segmentio/kafka-go", driver: Driver{Name: "kafka-go", Language: LangGo, Category: "queue", ImportPath: "github.com/segmentio/kafka-go", Adapter: "kavachkgo"}},
	{matchPrefix: "github.com/IBM/sarama", driver: Driver{Name: "sarama", Language: LangGo, Category: "queue", ImportPath: "github.com/IBM/sarama", Adapter: "kavachkgo"}},
	{matchPrefix: "github.com/Shopify/sarama", driver: Driver{Name: "sarama", Language: LangGo, Category: "queue", ImportPath: "github.com/Shopify/sarama", Adapter: "kavachkgo"}},
	{matchPrefix: "github.com/nats-io/nats.go", driver: Driver{Name: "nats", Language: LangGo, Category: "queue", ImportPath: "github.com/nats-io/nats.go", Adapter: "kavach-nats"}},
	{matchPrefix: "github.com/rabbitmq/amqp091-go", driver: Driver{Name: "amqp091-go", Language: LangGo, Category: "queue", ImportPath: "github.com/rabbitmq/amqp091-go", Adapter: "kavach-amqp"}},
	{matchPrefix: "github.com/riverqueue/river", driver: Driver{Name: "river", Language: LangGo, Category: "queue", ImportPath: "github.com/riverqueue/river", Adapter: "kavach-river"}},
	{matchPrefix: "go.temporal.io/sdk", driver: Driver{Name: "temporal", Language: LangGo, Category: "queue", ImportPath: "go.temporal.io/sdk", Adapter: "kavach-temporal"}},
	{matchPrefix: "github.com/gin-gonic/gin", driver: Driver{Name: "gin", Language: LangGo, Category: "http", ImportPath: "github.com/gin-gonic/gin", Adapter: "kavachhttp"}},
	{matchPrefix: "github.com/go-chi/chi", driver: Driver{Name: "chi", Language: LangGo, Category: "http", ImportPath: "github.com/go-chi/chi", Adapter: "kavachhttp"}},
	{matchPrefix: "github.com/labstack/echo", driver: Driver{Name: "echo", Language: LangGo, Category: "http", ImportPath: "github.com/labstack/echo", Adapter: "kavachhttp"}},
	{matchPrefix: "github.com/gofiber/fiber", driver: Driver{Name: "fiber", Language: LangGo, Category: "http", ImportPath: "github.com/gofiber/fiber", Adapter: "kavachhttp"}},
	{matchPrefix: "google.golang.org/grpc", driver: Driver{Name: "grpc", Language: LangGo, Category: "rpc", ImportPath: "google.golang.org/grpc", Adapter: "kavachgrpc"}},
	{matchPrefix: "connectrpc.com/connect", driver: Driver{Name: "connectrpc", Language: LangGo, Category: "rpc", ImportPath: "connectrpc.com/connect", Adapter: "kavach-connect"}},
}

var goStdlibDrivers = map[string]Driver{
	"database/sql": {Name: "database/sql", Language: LangGo, Category: "database", ImportPath: "database/sql", Adapter: "kavachpgx", Source: "ast"},
	"net/http":     {Name: "net/http", Language: LangGo, Category: "http", ImportPath: "net/http", Adapter: "kavachhttp", Source: "ast"},
}

var tsManifestDrivers = map[string]Driver{
	"pg":                  {Name: "pg", Language: LangTypeScript, Category: "database", ImportPath: "pg", Adapter: "@kavachlabs/pg"},
	"@kavachlabs/pg":      {Name: "pg", Language: LangTypeScript, Category: "database", ImportPath: "@kavachlabs/pg", Adapter: "@kavachlabs/pg"},
	"prisma":              {Name: "prisma", Language: LangTypeScript, Category: "database", ImportPath: "prisma", Adapter: "@kavachlabs/pg"},
	"@prisma/client":      {Name: "prisma", Language: LangTypeScript, Category: "database", ImportPath: "@prisma/client", Adapter: "@kavachlabs/pg"},
	"drizzle-orm":         {Name: "drizzle-orm", Language: LangTypeScript, Category: "database", ImportPath: "drizzle-orm", Adapter: "@kavachlabs/pg"},
	"@mikro-orm/core":     {Name: "mikro-orm", Language: LangTypeScript, Category: "database", ImportPath: "@mikro-orm/core", Adapter: "@kavachlabs/pg"},
	"mikro-orm":           {Name: "mikro-orm", Language: LangTypeScript, Category: "database", ImportPath: "mikro-orm", Adapter: "@kavachlabs/pg"},
	"typeorm":             {Name: "typeorm", Language: LangTypeScript, Category: "database", ImportPath: "typeorm", Adapter: "@kavachlabs/pg"},
	"sequelize":           {Name: "sequelize", Language: LangTypeScript, Category: "database", ImportPath: "sequelize", Adapter: "@kavachlabs/pg"},
	"knex":                {Name: "knex", Language: LangTypeScript, Category: "database", ImportPath: "knex", Adapter: "@kavachlabs/pg"},
	"ioredis":             {Name: "ioredis", Language: LangTypeScript, Category: "cache", ImportPath: "ioredis", Adapter: "@kavachlabs/ioredis"},
	"@kavachlabs/ioredis": {Name: "ioredis", Language: LangTypeScript, Category: "cache", ImportPath: "@kavachlabs/ioredis", Adapter: "@kavachlabs/ioredis"},
	"redis":               {Name: "redis", Language: LangTypeScript, Category: "cache", ImportPath: "redis", Adapter: "@kavachlabs/ioredis"},
	"kafkajs":             {Name: "kafkajs", Language: LangTypeScript, Category: "queue", ImportPath: "kafkajs", Adapter: "@kavachlabs/kafkajs"},
	"@kavachlabs/kafkajs": {Name: "kafkajs", Language: LangTypeScript, Category: "queue", ImportPath: "@kavachlabs/kafkajs", Adapter: "@kavachlabs/kafkajs"},
	"bullmq":              {Name: "bullmq", Language: LangTypeScript, Category: "queue", ImportPath: "bullmq", Adapter: "@kavachlabs/bullmq"},
	"amqplib":             {Name: "amqplib", Language: LangTypeScript, Category: "queue", ImportPath: "amqplib", Adapter: "@kavachlabs/amqplib"},
	"express":             {Name: "express", Language: LangTypeScript, Category: "http", ImportPath: "express", Adapter: "@kavachlabs/http"},
	"fastify":             {Name: "fastify", Language: LangTypeScript, Category: "http", ImportPath: "fastify", Adapter: "@kavachlabs/http"},
	"hono":                {Name: "hono", Language: LangTypeScript, Category: "http", ImportPath: "hono", Adapter: "@kavachlabs/http"},
	"next":                {Name: "next", Language: LangTypeScript, Category: "http", ImportPath: "next", Adapter: "@kavachlabs/http"},
	"@nestjs/core":        {Name: "@nestjs/core", Language: LangTypeScript, Category: "http", ImportPath: "@nestjs/core", Adapter: "@kavachlabs/http"},
	"@kavachlabs/http":    {Name: "node:http", Language: LangTypeScript, Category: "http", ImportPath: "@kavachlabs/http", Adapter: "@kavachlabs/http"},
	"stripe":              {Name: "stripe", Language: LangTypeScript, Category: "rpc", ImportPath: "stripe", Adapter: "@kavachlabs/stripe"},
}

var tsStdlibDrivers = map[string]Driver{
	"http":      {Name: "node:http", Language: LangTypeScript, Category: "http", ImportPath: "node:http", Adapter: "@kavachlabs/http", Source: "ast"},
	"node:http": {Name: "node:http", Language: LangTypeScript, Category: "http", ImportPath: "node:http", Adapter: "@kavachlabs/http", Source: "ast"},
}

var rustManifestDrivers = map[string]Driver{
	"axum":           {Name: "axum", Language: LangRust, Category: "http", ImportPath: "axum", Adapter: "kavach-axum"},
	"actix-web":      {Name: "actix-web", Language: LangRust, Category: "http", ImportPath: "actix-web", Adapter: "kavach-actix"},
	"sqlx":           {Name: "sqlx", Language: LangRust, Category: "database", ImportPath: "sqlx", Adapter: "kavach-sqlx"},
	"diesel":         {Name: "diesel", Language: LangRust, Category: "database", ImportPath: "diesel", Adapter: "kavach-diesel"},
	"sea-orm":        {Name: "sea-orm", Language: LangRust, Category: "database", ImportPath: "sea-orm", Adapter: "kavach-sea-orm"},
	"tokio-postgres": {Name: "tokio-postgres", Language: LangRust, Category: "database", ImportPath: "tokio-postgres", Adapter: "kavach-postgres"},
	"redis":          {Name: "redis", Language: LangRust, Category: "cache", ImportPath: "redis", Adapter: "kavach-redis"},
	"deadpool-redis": {Name: "deadpool-redis", Language: LangRust, Category: "cache", ImportPath: "deadpool-redis", Adapter: "kavach-redis"},
	"rdkafka":        {Name: "rdkafka", Language: LangRust, Category: "queue", ImportPath: "rdkafka", Adapter: "kavach-rdkafka"},
	"lapin":          {Name: "lapin", Language: LangRust, Category: "queue", ImportPath: "lapin", Adapter: "kavach-lapin"},
	"tonic":          {Name: "tonic", Language: LangRust, Category: "rpc", ImportPath: "tonic", Adapter: "kavach-tonic"},
}

var pythonManifestDrivers = map[string]Driver{
	"sqlalchemy":      {Name: "sqlalchemy", Language: LangPython, Category: "database", ImportPath: "sqlalchemy", Adapter: "kavach-sqlalchemy"},
	"asyncpg":         {Name: "asyncpg", Language: LangPython, Category: "database", ImportPath: "asyncpg", Adapter: "kavach-asyncpg"},
	"psycopg":         {Name: "psycopg", Language: LangPython, Category: "database", ImportPath: "psycopg", Adapter: "kavach-psycopg"},
	"psycopg-binary":  {Name: "psycopg", Language: LangPython, Category: "database", ImportPath: "psycopg", Adapter: "kavach-psycopg"},
	"psycopg2":        {Name: "psycopg", Language: LangPython, Category: "database", ImportPath: "psycopg", Adapter: "kavach-psycopg"},
	"psycopg2-binary": {Name: "psycopg", Language: LangPython, Category: "database", ImportPath: "psycopg", Adapter: "kavach-psycopg"},
	"django":          {Name: "django", Language: LangPython, Category: "http", ImportPath: "django", Adapter: "kavach-django"},
	"fastapi":         {Name: "fastapi", Language: LangPython, Category: "http", ImportPath: "fastapi", Adapter: "kavach-fastapi"},
	"celery":          {Name: "celery", Language: LangPython, Category: "queue", ImportPath: "celery", Adapter: "kavach-celery"},
	"redis":           {Name: "redis", Language: LangPython, Category: "cache", ImportPath: "redis", Adapter: "kavach-redis"},
	"aiokafka":        {Name: "aiokafka", Language: LangPython, Category: "queue", ImportPath: "aiokafka", Adapter: "kavach-aiokafka"},
}

var rubyManifestDrivers = map[string]Driver{
	"activerecord": {Name: "activerecord", Language: LangRuby, Category: "database", ImportPath: "activerecord", Adapter: "kavach-activerecord"},
	"pg":           {Name: "pg", Language: LangRuby, Category: "database", ImportPath: "pg", Adapter: "kavach-pg"},
	"redis":        {Name: "redis", Language: LangRuby, Category: "cache", ImportPath: "redis", Adapter: "kavach-redis"},
	"sidekiq":      {Name: "sidekiq", Language: LangRuby, Category: "queue", ImportPath: "sidekiq", Adapter: "kavach-sidekiq"},
	"karafka":      {Name: "karafka", Language: LangRuby, Category: "queue", ImportPath: "karafka", Adapter: "kavach-karafka"},
}

var manifestNames = []string{
	"go.mod",
	"package.json",
	"Cargo.toml",
	"pyproject.toml",
	"requirements.txt",
	"Gemfile",
}

var discoveryManifestNames = map[string]bool{
	"go.mod":         true,
	"package.json":   true,
	"Cargo.toml":     true,
	"pyproject.toml": true,
	"Gemfile":        true,
}

// IsStatefulDriver reports whether d represents a stateful infrastructure driver
// (database, cache, or queue) rather than a standalone HTTP or RPC framework.
func IsStatefulDriver(d Driver) bool {
	switch d.Category {
	case "database", "cache", "queue":
		return true
	default:
		return false
	}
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

	manifests := findManifestsFS(fsys)
	for _, rel := range manifests {
		det.Manifests = append(det.Manifests, rel)

		switch path.Base(rel) {
		case "go.mod":
			langSet[LangGo] = true
			mod, drv := parseGoModFS(fsys, rel, rel)
			if det.Module == "" && mod != "" {
				det.Module = mod
			}
			if det.Service == "" && mod != "" {
				det.Service = serviceNameFromModule(mod)
			}
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		case "package.json":
			langSet[LangTypeScript] = true
			pkgName, drv := parsePackageJSONFS(fsys, rel, rel)
			if det.Service == "" && pkgName != "" {
				det.Service = sanitizeServiceName(pkgName)
			}
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		case "Cargo.toml":
			langSet[LangRust] = true
			crateName, drv := parseCargoTomlFS(fsys, rel, rel)
			if det.Service == "" && crateName != "" {
				det.Service = sanitizeServiceName(crateName)
			}
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		case "pyproject.toml":
			langSet[LangPython] = true
			pkgName, drv := parsePyprojectTomlFS(fsys, rel, rel)
			if det.Service == "" && pkgName != "" {
				det.Service = sanitizeServiceName(pkgName)
			}
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		case "requirements.txt":
			langSet[LangPython] = true
			drv := parseRequirementsTxtFS(fsys, rel, rel)
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		case "Gemfile":
			langSet[LangRuby] = true
			drv := parseGemfileFS(fsys, rel, rel)
			for _, d := range drv {
				mergeDriver(seenDrivers, d)
			}
		}
	}

	// Deterministic primary language priority: Go -> TypeScript -> Rust -> Python -> Ruby.
	for _, lang := range []string{LangGo, LangTypeScript, LangRust, LangPython, LangRuby} {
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
			det.Service = sanitizeServiceName(base)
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
			if p != "." && shouldSkipDiscoveryDir(d.Name()) {
				return fs.SkipDir
			}
			if p != "." && pathDepth(p) > 3 {
				return fs.SkipDir
			}
			return nil
		}
		if discoveryManifestNames[d.Name()] {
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

	dirs := make([]string, 0, len(candidateSet))
	for dir := range candidateSet {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	type rankedService struct {
		svc          DiscoveredService
		tier         int
		hasGoOrTS    bool
		filesScanned int
	}

	ranked := make([]rankedService, 0, len(dirs))
	for _, dir := range dirs {
		subpath := dir
		label := dir
		subFS := fsys
		if dir == "." {
			subpath = ""
			label = ""
		} else {
			sub, subErr := fs.Sub(fsys, dir)
			if subErr != nil {
				return nil, subErr
			}
			subFS = sub
		}

		// Mask descendant candidate service directories so child subservices do
		// not leak handlers or drivers into a parent/root workspace candidate.
		excluded := childServiceDirs(dir, dirs)
		if len(excluded) > 0 {
			subFS = &maskedFS{base: subFS, skipDirs: excluded}
		}

		det, detErr := DetectRepoFS(subFS, label)
		if detErr != nil {
			return nil, detErr
		}

		hasGoMod := false
		hasPkgJSON := false
		for _, m := range det.Manifests {
			switch path.Base(m) {
			case "go.mod":
				hasGoMod = true
			case "package.json":
				hasPkgJSON = true
			}
		}

		drivers := det.Drivers
		serviceName := det.Service
		lang := det.Language
		handlersCount := 0
		filesScanned := 0
		if hasGoMod || hasPkgJSON {
			rep, scanErr := scanRepoFS(subFS, label, det, scanRepoOptions{
				summaryOnly: true,
				skipGo:      !hasGoMod,
				skipTS:      !hasPkgJSON,
			})
			if scanErr != nil {
				return nil, scanErr
			}
			drivers = rep.Drivers
			serviceName = rep.Service
			lang = rep.Language
			handlersCount = len(rep.Handlers)
			filesScanned = rep.FilesScanned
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
		// Prefer modules with actual source files over empty stub manifests when tied.
		hasFilesI := !ranked[i].hasGoOrTS || ranked[i].filesScanned > 0
		hasFilesJ := !ranked[j].hasGoOrTS || ranked[j].filesScanned > 0
		if hasFilesI != hasFilesJ {
			return hasFilesI
		}
		di, dj := pathDepth(si.Subpath), pathDepth(sj.Subpath)
		if di != dj {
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
		if isTestHelperDirName(seg) || seg == "conformance" {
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
	first := segs[0]
	last := segs[len(segs)-1]

	if first == "cmd" || first == "cli" || last == "cli" ||
		strings.HasSuffix(last, "-cli") || strings.HasSuffix(last, "_cli") {
		return true
	}
	if strings.HasSuffix(last, "shared") ||
		strings.HasSuffix(last, "common") ||
		last == "util" || last == "utils" ||
		last == "types" || last == "rivertype" ||
		strings.HasSuffix(last, "-types") || strings.HasSuffix(last, "_types") {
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

func childServiceDirs(parent string, allDirs []string) map[string]bool {
	var excluded map[string]bool
	for _, other := range allDirs {
		if other == parent {
			continue
		}
		var rel string
		if parent == "." {
			rel = other
		} else if strings.HasPrefix(other, parent+"/") {
			rel = strings.TrimPrefix(other, parent+"/")
		} else {
			continue
		}
		if rel != "" && rel != "." {
			if excluded == nil {
				excluded = make(map[string]bool)
			}
			excluded[rel] = true
		}
	}
	return excluded
}

type maskedFS struct {
	base     fs.FS
	skipDirs map[string]bool
}

func (m *maskedFS) isExcluded(name string) bool {
	name = path.Clean(strings.TrimPrefix(name, "./"))
	for d := range m.skipDirs {
		if name == d || strings.HasPrefix(name, d+"/") {
			return true
		}
	}
	return false
}

func (m *maskedFS) Open(name string) (fs.File, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return m.base.Open(name)
}

func (m *maskedFS) Stat(name string) (fs.FileInfo, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return fs.Stat(m.base, name)
}

func (m *maskedFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if m.isExcluded(name) {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: fs.ErrNotExist}
	}
	entries, err := fs.ReadDir(m.base, name)
	if err != nil {
		return nil, err
	}
	out := make([]fs.DirEntry, 0, len(entries))
	cleanDir := path.Clean(strings.TrimPrefix(name, "./"))
	for _, e := range entries {
		child := e.Name()
		if cleanDir != "." && cleanDir != "" {
			child = cleanDir + "/" + e.Name()
		}
		if m.isExcluded(child) {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func findManifestsFS(fsys fs.FS) []string {
	var found []string
	for _, name := range manifestNames {
		if st, err := fs.Stat(fsys, name); err == nil && !st.IsDir() {
			found = append(found, name)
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
		if !e.IsDir() || shouldSkipDir(e.Name()) {
			continue
		}
		for _, name := range manifestNames {
			p := path.Join(e.Name(), name)
			if st, err := fs.Stat(fsys, p); err == nil && !st.IsDir() {
				found = append(found, p)
			}
		}
	}
	sort.Strings(found)
	return found
}

func parseGoModFS(fsys fs.FS, filePath, source string) (module string, drivers []Driver) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return "", nil
	}
	defer f.Close()

	inRequire := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "module ") {
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 {
				module = strings.Trim(fields[1], `"`)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "require (") || trimmed == "require(" {
			inRequire = true
			continue
		}
		if inRequire && trimmed == ")" {
			inRequire = false
			continue
		}

		// Ignore indirect dependencies so transitive packages do not pollute driver detection.
		if strings.Contains(raw, "// indirect") {
			continue
		}

		line := trimmed
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if strings.HasPrefix(line, "require ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "require "))
		} else if !inRequire {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		modPath := strings.Trim(fields[0], `"`)
		ver := ""
		if len(fields) >= 2 {
			ver = fields[1]
		}
		if d, ok := matchGoDriver(modPath, ver, source); ok {
			drivers = append(drivers, d)
		}
	}
	return module, drivers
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

func parsePackageJSONFS(fsys fs.FS, filePath, source string) (name string, drivers []Driver) {
	data, err := fs.ReadFile(fsys, filePath)
	if err != nil {
		return "", nil
	}
	var pkg struct {
		Name                 string            `json:"name"`
		Dependencies         map[string]string `json:"dependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", nil
	}
	check := func(deps map[string]string) {
		for dep, ver := range deps {
			if d, ok := tsManifestDrivers[dep]; ok {
				d.Source = source
				d.Version = ver
				drivers = append(drivers, d)
			}
		}
	}
	// Exclude devDependencies so test/tooling packages do not trigger false-positive driver detection.
	// Check peer/optional dependencies before direct dependencies so real driver versions win over @kavachlabs/* aliases.
	check(pkg.PeerDependencies)
	check(pkg.OptionalDependencies)
	check(pkg.Dependencies)
	return pkg.Name, drivers
}

func parseCargoTomlFS(fsys fs.FS, filePath, source string) (name string, drivers []Driver) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return "", nil
	}
	defer f.Close()

	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])

		if section == "package" && key == "name" && name == "" {
			name = strings.Trim(val, `"'`)
			continue
		}
		if isCargoProdDepsSection(section) {
			normKey := normalizeCargoCrate(key)
			if d, ok := rustManifestDrivers[normKey]; ok {
				d.Source = source
				d.Version = extractCargoVersion(val)
				drivers = append(drivers, d)
			}
		} else if crateName := cargoTableDepCrate(section); crateName != "" && key == "version" {
			normKey := normalizeCargoCrate(crateName)
			if d, ok := rustManifestDrivers[normKey]; ok {
				d.Source = source
				d.Version = strings.Trim(val, `"'`)
				drivers = append(drivers, d)
			}
		}
	}
	return name, drivers
}

func isCargoProdDepsSection(section string) bool {
	if section == "dependencies" || section == "workspace.dependencies" {
		return true
	}
	return strings.HasSuffix(section, ".dependencies") &&
		!strings.Contains(section, "dev-dependencies") &&
		!strings.Contains(section, "build-dependencies")
}

func cargoTableDepCrate(section string) string {
	for _, prefix := range []string{"dependencies.", "workspace.dependencies."} {
		if strings.HasPrefix(section, prefix) {
			rest := strings.TrimPrefix(section, prefix)
			if rest != "" && !strings.Contains(rest, ".") {
				return rest
			}
		}
	}
	return ""
}

func normalizeCargoCrate(name string) string {
	name = strings.Trim(strings.TrimSpace(name), `"'`)
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

func extractCargoVersion(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, `"`) || strings.HasPrefix(val, `'`) {
		return strings.Trim(val, `"'`)
	}
	// Inline table: { version = "0.7", features = [...] }
	if idx := strings.Index(val, "version"); idx >= 0 {
		rest := val[idx+len("version"):]
		if eq := strings.IndexByte(rest, '='); eq >= 0 {
			rest = strings.TrimSpace(rest[eq+1:])
			if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
				q := rest[0]
				if end := strings.IndexByte(rest[1:], q); end >= 0 {
					return rest[1 : 1+end]
				}
			}
		}
	}
	return ""
}

func parsePyprojectTomlFS(fsys fs.FS, filePath, source string) (name string, drivers []Driver) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return "", nil
	}
	defer f.Close()

	section := ""
	inDepArray := false
	inDepArraySkip := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := stripTOMLComment(line); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if inDepArray {
			endIdx := findClosingBracketOutsideQuotes(line)
			chunk := line
			if endIdx >= 0 {
				chunk = line[:endIdx]
				inDepArray = false
			}
			if !inDepArraySkip {
				for _, spec := range extractQuotedStrings(chunk) {
					if d, ok := matchPythonSpec(spec, source); ok {
						drivers = append(drivers, d)
					}
				}
			}
			if endIdx >= 0 {
				inDepArraySkip = false
			}
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])

		if (section == "project" || section == "tool.poetry") && key == "name" && name == "" {
			name = strings.Trim(val, `"'`)
			continue
		}

		isPEP621Array := (section == "project" && key == "dependencies") ||
			section == "project.optional-dependencies"
		if isPEP621Array && strings.HasPrefix(val, "[") {
			skip := section == "project.optional-dependencies" && isPythonDevKey(key)
			rest := val[1:]
			if endIdx := findClosingBracketOutsideQuotes(rest); endIdx >= 0 {
				rest = rest[:endIdx]
			} else {
				inDepArray = true
				inDepArraySkip = skip
			}
			if !skip {
				for _, spec := range extractQuotedStrings(rest) {
					if d, ok := matchPythonSpec(spec, source); ok {
						drivers = append(drivers, d)
					}
				}
			}
			continue
		}

		if isPoetryProdDepsSection(section) {
			pkg := normalizePythonPkg(key)
			if pkg == "python" {
				continue
			}
			if d, ok := pythonManifestDrivers[pkg]; ok {
				d.Source = source
				d.Version = extractCargoVersion(val)
				drivers = append(drivers, d)
			}
		}
	}
	return name, drivers
}

func findClosingBracketOutsideQuotes(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == ']' {
			return i
		}
	}
	return -1
}

func isPoetryProdDepsSection(section string) bool {
	if section == "tool.poetry.dependencies" {
		return true
	}
	if strings.HasPrefix(section, "tool.poetry.group.") && strings.HasSuffix(section, ".dependencies") {
		group := strings.TrimSuffix(strings.TrimPrefix(section, "tool.poetry.group."), ".dependencies")
		return !isPythonDevKey(group)
	}
	return false
}

func isPythonDevKey(k string) bool {
	switch strings.ToLower(strings.Trim(strings.TrimSpace(k), `"'`)) {
	case "dev", "test", "tests", "testing", "lint", "docs", "doc", "typing", "ci":
		return true
	}
	return false
}

func stripTOMLComment(s string) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' {
			return i
		}
	}
	return -1
}

func extractQuotedStrings(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] == '"' || s[i] == '\'' {
			q := s[i]
			start := i + 1
			j := start
			for j < len(s) && s[j] != q {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				j++
			}
			if j < len(s) {
				out = append(out, s[start:j])
				i = j
			}
		}
	}
	return out
}

func parseRequirementsTxtFS(fsys fs.FS, filePath, source string) (drivers []Driver) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		if d, ok := matchPythonSpec(line, source); ok {
			drivers = append(drivers, d)
		}
	}
	return drivers
}

func matchPythonSpec(spec, source string) (Driver, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return Driver{}, false
	}
	if idx := strings.IndexByte(spec, ';'); idx >= 0 {
		spec = strings.TrimSpace(spec[:idx])
	}
	if idx := strings.IndexAny(spec, " \t@"); idx >= 0 {
		// Handle "pkg @ https://..." or "pkg == 1.0"
		head := strings.TrimSpace(spec[:idx])
		if head != "" && !strings.ContainsAny(head, "=<>!~") {
			rest := strings.TrimSpace(spec[idx:])
			if strings.HasPrefix(rest, "@") {
				spec = head
			}
		}
	}

	nameEnd := len(spec)
	ver := ""
	for i := 0; i < len(spec); i++ {
		switch spec[i] {
		case '[', '=', '<', '>', '!', '~', ' ', '\t':
			nameEnd = i
			i = len(spec)
		}
	}
	pkgRaw := spec[:nameEnd]
	rest := strings.TrimSpace(spec[nameEnd:])
	if strings.HasPrefix(rest, "[") {
		if closeIdx := strings.IndexByte(rest, ']'); closeIdx >= 0 {
			rest = strings.TrimSpace(rest[closeIdx+1:])
		}
	}
	for _, op := range []string{"===", "==", ">=", "<=", "~=", "!=", ">", "<"} {
		if strings.HasPrefix(rest, op) {
			v := strings.TrimSpace(strings.TrimPrefix(rest, op))
			if comma := strings.IndexByte(v, ','); comma >= 0 {
				v = strings.TrimSpace(v[:comma])
			}
			ver = v
			break
		}
	}

	pkg := normalizePythonPkg(pkgRaw)
	d, ok := pythonManifestDrivers[pkg]
	if !ok {
		return Driver{}, false
	}
	d.Source = source
	d.Version = ver
	return d, true
}

func normalizePythonPkg(name string) string {
	name = strings.Trim(strings.TrimSpace(name), `"'`)
	name = strings.ToLower(name)
	name = strings.ReplaceAll(name, "_", "-")
	name = strings.ReplaceAll(name, ".", "-")
	return name
}

func parseGemfileFS(fsys fs.FS, filePath, source string) (drivers []Driver) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return nil
	}
	defer f.Close()

	var blockSkip []bool
	skipDepth := 0

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := stripTOMLComment(line); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}

		if line == "end" || strings.HasPrefix(line, "end ") {
			if len(blockSkip) > 0 {
				if blockSkip[len(blockSkip)-1] {
					skipDepth--
				}
				blockSkip = blockSkip[:len(blockSkip)-1]
			}
			continue
		}

		if strings.HasSuffix(line, " do") || strings.Contains(line, " do |") {
			skip := false
			if strings.HasPrefix(line, "group ") || strings.HasPrefix(line, "group(") {
				lower := strings.ToLower(line)
				if (strings.Contains(lower, ":development") || strings.Contains(lower, ":test")) &&
					!strings.Contains(lower, ":production") {
					skip = true
				}
			}
			blockSkip = append(blockSkip, skip)
			if skip {
				skipDepth++
			}
			continue
		}

		if skipDepth > 0 {
			continue
		}

		if !strings.HasPrefix(line, "gem ") && !strings.HasPrefix(line, "gem(") {
			continue
		}
		lower := strings.ToLower(line)
		if (strings.Contains(lower, "group:") || strings.Contains(lower, "groups:")) &&
			(strings.Contains(lower, ":development") || strings.Contains(lower, ":test")) &&
			!strings.Contains(lower, ":production") {
			continue
		}

		args := extractQuotedStrings(line)
		if len(args) == 0 {
			continue
		}
		gemName := strings.ToLower(strings.TrimSpace(args[0]))
		d, ok := rubyManifestDrivers[gemName]
		if !ok {
			continue
		}
		d.Source = source
		if len(args) >= 2 && looksLikeGemVersion(args[1]) {
			d.Version = args[1]
		}
		drivers = append(drivers, d)
	}
	return drivers
}

func looksLikeGemVersion(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return strings.ContainsAny(s, "0123456789") && !strings.Contains(s, "http") && !strings.Contains(s, "/")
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

func serviceNameFromModule(mod string) string {
	mod = strings.TrimSpace(mod)
	mod = strings.TrimSuffix(mod, "/")
	parts := strings.Split(mod, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		// Skip version suffixes like v2, v3.
		if len(p) >= 2 && p[0] == 'v' && isAllDigits(p[1:]) {
			continue
		}
		if s := sanitizeServiceName(p); s != "" {
			return s
		}
	}
	return ""
}

func sanitizeServiceName(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.LastIndexByte(s, '/'); idx >= 0 {
		s = s[idx+1:]
	}
	s = strings.TrimPrefix(s, "@")
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		case r == ' ' || r == '.':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-_")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isTestSuiteDirName(name string) bool {
	switch strings.ToLower(name) {
	case "test", "tests", "__tests__":
		return true
	}
	return false
}

func isTestHelperDirName(name string) bool {
	lower := strings.ToLower(name)
	if lower == "backtest" {
		return false
	}
	switch lower {
	case "testdata", "coverage", "__tests__", "__mocks__", "__fakes__",
		"testutil", "testutils", "test_util", "test_utils", "test-util", "test-utils",
		"testhelper", "testhelpers", "test_helper", "test_helpers", "test-helper", "test-helpers",
		"testfactory", "test_factory", "test-factory", "testfactories",
		"testfixtures", "test_fixtures", "test-fixtures",
		"testing", "slogtest", "httptest", "mocks", "fakes", "e2e", "fixtures":
		return true
	}
	for _, prefix := range []string{"testutil", "testhelper", "testfactory", "testfixture"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, suffix := range []string{"test", "tests", "testing", "mocks", "fixtures"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func pathHasTestHelperDir(relPath string) bool {
	dir := path.Dir(path.Clean(strings.ReplaceAll(relPath, "\\", "/")))
	if dir == "." || dir == "" {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if isTestHelperDirName(seg) {
			return true
		}
	}
	return false
}

func shouldSkipDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "vendor", "node_modules", "target", "dist", "build", "third_party":
		return true
	}
	return isTestHelperDirName(name)
}

func shouldSkipDiscoveryDir(name string) bool {
	if shouldSkipDir(name) {
		return true
	}
	switch strings.ToLower(name) {
	case "examples", "example", "bench", "benchmarks", "benches", "docs", "doc", "__snapshots__", "__pycache__", "venv":
		return true
	}
	return false
}
