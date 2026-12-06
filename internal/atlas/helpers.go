package atlas

import (
	"fmt"
	"path"
	"strings"
)

// ParseRepoSlug splits "owner/repo" into owner and name, validating against §8.1 rules.
func ParseRepoSlug(slug string) (owner, name string, ok bool) {
	slug = strings.TrimSpace(slug)
	slug = strings.TrimPrefix(slug, "https://github.com/")
	slug = strings.TrimPrefix(slug, "http://github.com/")
	slug = strings.TrimSuffix(slug, ".git")
	slug = strings.Trim(slug, "/")
	parts := strings.Split(slug, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	if !isValidSlugPart(parts[0]) || !isValidSlugPart(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func isValidSlugPart(s string) bool {
	if len(s) == 0 || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

// CleanSubpath validates and normalizes a relative monorepo subpath per §8.1.
func CleanSubpath(subpath string) (string, error) {
	subpath = strings.TrimSpace(subpath)
	if subpath == "" || subpath == "." {
		return "", nil
	}
	if strings.HasPrefix(subpath, "/") || strings.HasPrefix(subpath, "\\") {
		return "", fmt.Errorf("invalid subpath %q: leading slash not allowed", subpath)
	}
	for i := 0; i < len(subpath); i++ {
		if subpath[i] < 0x20 || subpath[i] == 0x7f {
			return "", fmt.Errorf("invalid subpath %q: control character", subpath)
		}
	}
	norm := strings.ReplaceAll(subpath, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid subpath %q: parent traversal not allowed", subpath)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == "" {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("invalid subpath %q", subpath)
	}
	return cleaned, nil
}

// BuildCodeBaseURL builds the GitHub blob URL prefix for kmap Group.CodeBase (§5.3).
func BuildCodeBaseURL(owner, name, sha, subpath string) string {
	if owner == "" || name == "" {
		return ""
	}
	ref := sha
	if ref == "" {
		ref = "HEAD"
	}
	base := fmt.Sprintf("https://github.com/%s/%s/blob/%s/", owner, name, ref)
	if subpath != "" {
		base += strings.Trim(subpath, "/") + "/"
	}
	return base
}

// BuildAgentSetupPrompt builds the 1-click prompt for coding agents (§5.5).
func BuildAgentSetupPrompt(repoOwner, repoName, service, language, subpath string, invariantNames []string) string {
	target := service
	if repoOwner != "" && repoName != "" {
		target = repoOwner + "/" + repoName
		if subpath != "" {
			target += " (" + subpath + ")"
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Verify stateful invariants in %s (%s):\n", target, language)
	b.WriteString("1. Install Kavach CLI: `brew install kavachlabs/tap/kavach` (or `curl -fsSL https://www.thekavachlabs.com/install.sh | sh`).\n")
	if subpath != "" {
		fmt.Fprintf(&b, "2. Run `cd %s && kavach init --service %s` and save the extracted rules to `.kavach/invariants.yaml`.\n", subpath, service)
	} else {
		fmt.Fprintf(&b, "2. Run `kavach init --service %s` and save the extracted rules to `.kavach/invariants.yaml`.\n", service)
	}
	if len(invariantNames) > 0 {
		limit := len(invariantNames)
		if limit > 5 {
			limit = 5
		}
		fmt.Fprintf(&b, "3. Key invariants to guard: %s.\n", strings.Join(invariantNames[:limit], ", "))
		b.WriteString("4. Record traffic with `kavach dev --cmd \"<start>\"` and run `kavach explore .kavach/capsules/*.kavach --bin \"<start>\"` to replay faults and prove every invariant.")
	} else {
		b.WriteString("3. Record traffic with `kavach dev --cmd \"<start>\"` and run `kavach explore .kavach/capsules/*.kavach --bin \"<start>\"` to replay faults.")
	}
	return b.String()
}
