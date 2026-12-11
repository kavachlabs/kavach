package scanutil

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"strings"
)

// ManifestDep describes one direct production dependency extracted from a
// language manifest file.
type ManifestDep struct {
	Name    string
	Version string
}

// ManifestResult holds the parsed module/package metadata and direct production
// dependencies of a manifest file.
type ManifestResult struct {
	Module string
	Name   string
	Deps   []ManifestDep
}

// ParseGoModFS parses go.mod from fsys, extracting the module path and direct
// (non-indirect) require entries.
func ParseGoModFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	defer f.Close()

	var res ManifestResult
	inRequire := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if strings.HasPrefix(trimmed, "module ") {
			if fields := strings.Fields(trimmed); len(fields) >= 2 {
				res.Module = strings.Trim(fields[1], `"`)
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
		if len(fields) == 0 {
			continue
		}
		ver := ""
		if len(fields) >= 2 {
			ver = fields[1]
		}
		res.Deps = append(res.Deps, ManifestDep{
			Name:    strings.Trim(fields[0], `"`),
			Version: ver,
		})
	}
	return res, sc.Err()
}

// ParsePackageJSONFS parses package.json from fsys, returning peer, optional,
// and direct dependencies (in that order, excluding devDependencies).
func ParsePackageJSONFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	data, err := fs.ReadFile(fsys, filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	var pkg struct {
		Name                 string            `json:"name"`
		Dependencies         map[string]string `json:"dependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return ManifestResult{}, err
	}
	res := ManifestResult{Name: pkg.Name}
	for _, group := range []map[string]string{pkg.PeerDependencies, pkg.OptionalDependencies, pkg.Dependencies} {
		for _, dep := range SortedMapKeys(group) {
			res.Deps = append(res.Deps, ManifestDep{Name: dep, Version: group[dep]})
		}
	}
	return res, nil
}

// ParseCargoTomlFS parses Cargo.toml from fsys, extracting the package name and
// production crate dependencies (excluding dev-dependencies and build-dependencies).
// Dependency names are normalized via NormalizeCargoCrate.
func ParseCargoTomlFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	defer f.Close()

	var res ManifestResult
	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(StripHashComment(sc.Text()))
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

		if section == "package" && key == "name" && res.Name == "" {
			res.Name = strings.Trim(val, `"'`)
			continue
		}
		if isCargoProdDepsSection(section) {
			res.Deps = append(res.Deps, ManifestDep{
				Name:    NormalizeCargoCrate(key),
				Version: extractTOMLVersion(val),
			})
		} else if crateName := cargoTableDepCrate(section); crateName != "" && key == "version" {
			res.Deps = append(res.Deps, ManifestDep{
				Name:    NormalizeCargoCrate(crateName),
				Version: strings.Trim(val, `"'`),
			})
		}
	}
	return res, sc.Err()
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

// NormalizeCargoCrate normalizes a Cargo crate name (lowercase, hyphens).
func NormalizeCargoCrate(name string) string {
	name = strings.Trim(strings.TrimSpace(name), `"'`)
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

func extractTOMLVersion(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, `"`) || strings.HasPrefix(val, `'`) {
		return strings.Trim(val, `"'`)
	}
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

// ParsePyprojectTomlFS parses pyproject.toml (PEP 621 & Poetry) from fsys,
// returning normalized production package names and versions.
func ParsePyprojectTomlFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	defer f.Close()

	var res ManifestResult
	section := ""
	inDepArray := false
	inDepArraySkip := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(StripHashComment(sc.Text()))
		if line == "" {
			continue
		}
		if inDepArray {
			endIdx := FindClosingBracketOutsideQuotes(line)
			chunk := line
			if endIdx >= 0 {
				chunk = line[:endIdx]
				inDepArray = false
			}
			if !inDepArraySkip {
				for _, spec := range ExtractQuotedStrings(chunk) {
					if pkg, ver, ok := ParsePythonSpec(spec); ok {
						res.Deps = append(res.Deps, ManifestDep{Name: pkg, Version: ver})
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

		if (section == "project" || section == "tool.poetry") && key == "name" && res.Name == "" {
			res.Name = strings.Trim(val, `"'`)
			continue
		}

		isPEP621Array := (section == "project" && key == "dependencies") ||
			section == "project.optional-dependencies"
		if isPEP621Array && strings.HasPrefix(val, "[") {
			skip := section == "project.optional-dependencies" && isPythonDevKey(key)
			rest := val[1:]
			if endIdx := FindClosingBracketOutsideQuotes(rest); endIdx >= 0 {
				rest = rest[:endIdx]
			} else {
				inDepArray = true
				inDepArraySkip = skip
			}
			if !skip {
				for _, spec := range ExtractQuotedStrings(rest) {
					if pkg, ver, ok := ParsePythonSpec(spec); ok {
						res.Deps = append(res.Deps, ManifestDep{Name: pkg, Version: ver})
					}
				}
			}
			continue
		}

		if isPoetryProdDepsSection(section) {
			pkg := NormalizePythonPkg(key)
			if pkg == "" || pkg == "python" {
				continue
			}
			res.Deps = append(res.Deps, ManifestDep{
				Name:    pkg,
				Version: extractTOMLVersion(val),
			})
		}
	}
	return res, sc.Err()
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

// ParseRequirementsTxtFS parses requirements.txt from fsys, returning normalized
// Python package names and pinned/minimum versions.
func ParseRequirementsTxtFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	defer f.Close()

	var res ManifestResult
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(StripHashComment(sc.Text()))
		if line == "" || strings.HasPrefix(line, "-") {
			continue
		}
		if pkg, ver, ok := ParsePythonSpec(line); ok {
			res.Deps = append(res.Deps, ManifestDep{Name: pkg, Version: ver})
		}
	}
	return res, sc.Err()
}

// ParsePythonSpec parses a PEP 508 requirement string (e.g. "psycopg[binary]>=3.1; python_version>='3.11'")
// into a normalized package name and optional version string.
func ParsePythonSpec(spec string) (pkg, ver string, ok bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(spec, ';'); idx >= 0 {
		spec = strings.TrimSpace(spec[:idx])
	}
	if idx := strings.IndexAny(spec, " \t@"); idx >= 0 {
		head := strings.TrimSpace(spec[:idx])
		if head != "" && !strings.ContainsAny(head, "=<>!~") {
			if strings.HasPrefix(strings.TrimSpace(spec[idx:]), "@") {
				spec = head
			}
		}
	}

	nameEnd := len(spec)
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

	pkg = NormalizePythonPkg(pkgRaw)
	if pkg == "" {
		return "", "", false
	}
	return pkg, ver, true
}

// NormalizePythonPkg normalizes a Python distribution name per PEP 503.
func NormalizePythonPkg(name string) string {
	name = strings.ToLower(strings.Trim(strings.TrimSpace(name), `"'`))
	name = strings.ReplaceAll(name, "_", "-")
	name = strings.ReplaceAll(name, ".", "-")
	return name
}

// NormalizeTSPackageName extracts the npm package name (including @scope/) from
// a module specifier.
func NormalizeTSPackageName(spec string) string {
	if strings.HasPrefix(spec, "@") {
		parts := strings.Split(spec, "/")
		if len(parts) >= 2 {
			return parts[0] + "/" + parts[1]
		}
		return spec
	}
	if idx := strings.IndexByte(spec, '/'); idx >= 0 {
		return spec[:idx]
	}
	return spec
}

// ParseGemfileFS parses a Ruby Gemfile from fsys, skipping development/test-only
// groups and returning lowercase gem names and optional version constraints.
func ParseGemfileFS(fsys fs.FS, filePath string) (ManifestResult, error) {
	f, err := fsys.Open(filePath)
	if err != nil {
		return ManifestResult{}, err
	}
	defer f.Close()

	var res ManifestResult
	var blockSkip []bool
	skipDepth := 0

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(StripHashComment(sc.Text()))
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
		args := ExtractQuotedStrings(line)
		if len(args) == 0 {
			continue
		}
		gemName := strings.ToLower(strings.TrimSpace(args[0]))
		ver := ""
		if len(args) >= 2 && looksLikeGemVersion(args[1]) {
			ver = args[1]
		}
		res.Deps = append(res.Deps, ManifestDep{Name: gemName, Version: ver})
	}
	return res, sc.Err()
}

func looksLikeGemVersion(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && strings.ContainsAny(s, "0123456789") && !strings.Contains(s, "http") && !strings.Contains(s, "/")
}
