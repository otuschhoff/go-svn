// Package cipolicy contains repository-level conformity tests that enforce
// CI/CD supply-chain, reliability, and configuration lockstep invariants.
package cipolicy

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	path := filepath.Join(repoRoot(t), rel)
	data, err := os.ReadFile(path) //nolint:gosec // fixed repository-relative path in conformity test
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func workflowFiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot(t)
	var matches []string
	for _, pat := range []string{"*.yml", "*.yaml"} {
		found, err := filepath.Glob(filepath.Join(root, ".github", "workflows", pat))
		if err != nil {
			t.Fatal(err)
		}
		matches = append(matches, found...)
	}
	for _, name := range []string{"copilot-setup-steps.yml", "copilot-setup-steps.yaml"} {
		setup := filepath.Join(root, ".github", name)
		if _, statErr := os.Stat(setup); statErr == nil {
			matches = append(matches, setup)
		}
	}
	slices.Sort(matches)
	return matches
}

func actionFiles(t *testing.T) []string {
	t.Helper()
	files := workflowFiles(t)
	for _, name := range []string{"action.yml", "action.yaml"} {
		matches, err := filepath.Glob(filepath.Join(repoRoot(t), ".github", "actions", "*", name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	slices.Sort(files)
	return files
}

var (
	usesLineRE    = regexp.MustCompile(`^\s*-?\s*uses:\s*(.+)$`)
	pinnedSHARE   = regexp.MustCompile(`^[^@\s]+@[0-9a-f]{40}\s+#\s+v[0-9]`)
	jobHeaderRE   = regexp.MustCompile(`^  ([a-zA-Z0-9_-]+):\s*$`)
	makeVarRE     = regexp.MustCompile(`^([A-Z0-9_]+)\s*\?=\s*(\S+)`)
	fuzzMatrixRE  = regexp.MustCompile(`\{\s*package:\s*(\S+),\s*target:\s*(\S+)\s*\}`)
	fuzzFuncRE    = regexp.MustCompile(`^func\s+(Fuzz[A-Za-z0-9_]+)\(`)
	goMinorWildRE = regexp.MustCompile(`^1\.\d+\.x$`)
)

func lineIndent(line string) int {
	return len(line) - len(strings.TrimLeft(line, " "))
}

func unquoteYAMLValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

// checkUsesPinning returns an error description for every non-local `uses:` line
// that is not pinned to a full 40-hex-character commit SHA with a `# v...` comment.
func checkUsesPinning(content string) []string {
	var violations []string
	for raw := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		m := usesLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ref := strings.TrimSpace(m[1])
		if strings.HasPrefix(ref, "./") {
			continue
		}
		if !pinnedSHARE.MatchString(ref) {
			violations = append(violations, ref)
		}
	}
	return violations
}

// parseJobBlocks splits a GitHub Actions workflow's `jobs:` section into a map
// of jobID -> body lines (stripping trailing CR for CRLF compatibility).
func parseJobBlocks(content string) map[string][]string {
	jobs := make(map[string][]string)
	inJobs := false
	currentJob := ""
	for raw := range strings.SplitSeq(content, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if !inJobs {
			if strings.TrimSpace(line) == "jobs:" && !strings.HasPrefix(line, " ") {
				inJobs = true
			}
			continue
		}
		if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#") {
			break
		}
		if m := jobHeaderRE.FindStringSubmatch(line); m != nil {
			currentJob = m[1]
			jobs[currentJob] = nil
			continue
		}
		if currentJob != "" {
			jobs[currentJob] = append(jobs[currentJob], line)
		}
	}
	return jobs
}

// hasJobTimeout reports whether a job block declares a job-level timeout-minutes
// key (at exact 4-space indentation, ignoring step-level timeouts).
func hasJobTimeout(jobLines []string) bool {
	for _, line := range jobLines {
		if strings.HasPrefix(line, "    timeout-minutes:") {
			return true
		}
	}
	return false
}

// parseStepWith parses the `with:` mapping belonging exclusively to the step
// containing `uses:` at lines[usesIdx], regardless of whether `with:` appears
// before or after `uses:`.
func parseStepWith(lines []string, usesIdx int) map[string]string {
	stepStart, itemIndent, stepIndent := findStepStart(lines, usesIdx)
	result := make(map[string]string)
	inWith := false
	withIndent := -1
	for j := stepStart; j < len(lines); j++ {
		line := lines[j]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := lineIndent(line)
		if j > stepStart && (indent < stepIndent || (indent == itemIndent && strings.HasPrefix(trimmed, "- "))) {
			break
		}
		effective := trimmed
		effectiveIndent := indent
		if j == stepStart && strings.HasPrefix(trimmed, "- ") {
			effective = strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
			effectiveIndent = stepIndent
		}
		if !inWith {
			if effectiveIndent == stepIndent && effective == "with:" {
				inWith = true
				withIndent = effectiveIndent
			}
			continue
		}
		if effectiveIndent <= withIndent {
			inWith = false
			continue
		}
		if k, v, ok := strings.Cut(effective, ":"); ok {
			result[strings.TrimSpace(k)] = unquoteYAMLValue(v)
		}
	}
	return result
}

func findStepStart(lines []string, usesIdx int) (int, int, int) {
	usesLine := lines[usesIdx]
	indent := lineIndent(usesLine)
	if strings.HasPrefix(strings.TrimLeft(usesLine, " "), "- ") {
		return usesIdx, indent, indent + 2
	}
	stepIndent := indent
	itemIndent := max(0, stepIndent-2)
	stepStart := usesIdx
	for k := usesIdx - 1; k >= 0; k-- {
		trimmed := strings.TrimSpace(lines[k])
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		curIndent := lineIndent(lines[k])
		if curIndent == itemIndent && strings.HasPrefix(trimmed, "- ") {
			return k, itemIndent, stepIndent
		}
		if curIndent < stepIndent {
			return stepStart, itemIndent, stepIndent
		}
		stepStart = k
	}
	return stepStart, itemIndent, stepIndent
}

func splitLinesCRLF(content string) []string {
	raw := strings.Split(content, "\n")
	lines := make([]string, len(raw))
	for i, line := range raw {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// checkCheckoutPersistCredentials verifies that every `actions/checkout` step
// explicitly sets `persist-credentials: false` inside its own `with:` block.
func checkCheckoutPersistCredentials(content string) []int {
	lines := splitLinesCRLF(content)
	var missingLines []int
	for i, line := range lines {
		m := usesLineRE.FindStringSubmatch(line)
		if m == nil || !strings.HasPrefix(strings.TrimSpace(m[1]), "actions/checkout@") {
			continue
		}
		withMap := parseStepWith(lines, i)
		if withMap["persist-credentials"] != "false" {
			missingLines = append(missingLines, i+1)
		}
	}
	return missingLines
}

// checkSetupGoVersionPolicy verifies that every `actions/setup-go` step uses an
// explicit minor wildcard (`1.N.x`) with `check-latest: true` and does not use
// `go-version-file`.
func checkSetupGoVersionPolicy(content string) []string {
	lines := splitLinesCRLF(content)
	var violations []string
	for i, line := range lines {
		m := usesLineRE.FindStringSubmatch(line)
		if m == nil || !strings.HasPrefix(strings.TrimSpace(m[1]), "actions/setup-go@") {
			continue
		}
		withMap := parseStepWith(lines, i)
		if vf, ok := withMap["go-version-file"]; ok {
			violations = append(violations, "line "+strconv.Itoa(i+1)+": uses go-version-file="+vf)
		}
		if ver := withMap["go-version"]; !goMinorWildRE.MatchString(ver) {
			violations = append(violations, "line "+strconv.Itoa(i+1)+": go-version="+ver+" must match 1.N.x")
		}
		if withMap["check-latest"] != "true" {
			violations = append(violations, "line "+strconv.Itoa(i+1)+": missing check-latest: true")
		}
	}
	return violations
}

func TestWorkflowActionsPinnedToCommitSHA(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	files := actionFiles(t)
	if len(files) == 0 {
		t.Fatal("expected at least one GitHub Actions workflow/action file")
	}
	for _, file := range files {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		content := readRepoFile(t, rel)
		for _, v := range checkUsesPinning(content) {
			t.Errorf("%s: unpinned or uncommented action reference %q (must be <action>@<40-hex-sha> # vN)", rel, v)
		}
	}
}

func TestWorkflowSecurityAndTimeoutPolicy(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	for _, file := range workflowFiles(t) {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		content := readRepoFile(t, rel)

		// Every workflow must declare explicit top-level permissions.
		hasPermissions := false
		for line := range strings.SplitSeq(content, "\n") {
			if strings.HasPrefix(line, "permissions:") {
				hasPermissions = true
				break
			}
		}
		if !hasPermissions {
			t.Errorf("%s: missing top-level permissions declaration", rel)
		}

		// Every job must declare an explicit job-level timeout-minutes to avoid 6h hangs.
		jobs := parseJobBlocks(content)
		if len(jobs) == 0 {
			t.Errorf("%s: no jobs parsed under jobs:", rel)
		}
		for _, jobID := range slices.Sorted(maps.Keys(jobs)) {
			if !hasJobTimeout(jobs[jobID]) {
				t.Errorf("%s: job %q is missing job-level timeout-minutes", rel, jobID)
			}
		}

		// Workflows must use explicit minor wildcards (1.N.x) + check-latest: true.
		for _, v := range checkSetupGoVersionPolicy(content) {
			t.Errorf("%s: %s", rel, v)
		}
	}

	// Every actions/checkout step across workflows AND composite actions must
	// set persist-credentials: false.
	for _, file := range actionFiles(t) {
		rel, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		content := readRepoFile(t, rel)
		for _, ln := range checkCheckoutPersistCredentials(content) {
			t.Errorf("%s:%d: actions/checkout must set persist-credentials: false", rel, ln)
		}
	}
}

func checkToolVersionLockstep(ciYML, pkg, cachePrefix, ver string) (bool, bool) {
	installRE := regexp.MustCompile(`(?m)` + regexp.QuoteMeta(pkg+"@"+ver) + `(?:\s|$)`)
	cacheRE := regexp.MustCompile(`(?m)` + regexp.QuoteMeta(cachePrefix+ver) + `(?:[-]|$|\s)`)
	return installRE.MatchString(ciYML), cacheRE.MatchString(ciYML)
}

func TestToolVersionsInLockstep(t *testing.T) {
	t.Parallel()
	makefile := readRepoFile(t, "Makefile")
	ciYML := readRepoFile(t, ".github/workflows/ci.yml")
	benchYML := readRepoFile(t, ".github/workflows/benchmark.yml")
	releaseYML := readRepoFile(t, ".github/workflows/release.yml")

	makeVars := make(map[string]string)
	for raw := range strings.SplitSeq(makefile, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if m := makeVarRE.FindStringSubmatch(line); m != nil {
			makeVars[m[1]] = m[2]
		}
	}

	checks := []struct {
		makeVar     string
		pkg         string
		cachePrefix string
		workflow    string
		content     string
	}{
		{"GOLANGCI_LINT_VERSION", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", "gl-", ".github/workflows/ci.yml", ciYML},
		{"GOVULNCHECK_VERSION", "golang.org/x/vuln/cmd/govulncheck", "-go1.27-", ".github/workflows/ci.yml", ciYML},
		{"ACTIONLINT_VERSION", "github.com/rhysd/actionlint/cmd/actionlint", "al-", ".github/workflows/ci.yml", ciYML},
		{"DEADCODE_VERSION", "golang.org/x/tools/cmd/deadcode", "dc-", ".github/workflows/ci.yml", ciYML},
		{"BENCHSTAT_VERSION", "golang.org/x/perf/cmd/benchstat", "-go1.26-", ".github/workflows/benchmark.yml", benchYML},
	}

	for _, tc := range checks {
		ver, ok := makeVars[tc.makeVar]
		if !ok {
			t.Errorf("Makefile is missing %s", tc.makeVar)
			continue
		}
		hasInstall, hasCache := checkToolVersionLockstep(tc.content, tc.pkg, tc.cachePrefix, ver)
		if !hasInstall {
			t.Errorf("%s does not install exact %s@%s (out of sync with Makefile %s)", tc.workflow, tc.pkg, ver, tc.makeVar)
		}
		if !hasCache {
			t.Errorf("%s cache key does not contain exact %s%s for %s", tc.workflow, tc.cachePrefix, ver, tc.makeVar)
		}
	}

	// GoReleaser must use an exact pinned version (no floating "~> v2" range)
	// matching Makefile GORELEASER_VERSION in both ci.yml and release.yml.
	grVer, ok := makeVars["GORELEASER_VERSION"]
	if !ok {
		t.Error("Makefile is missing GORELEASER_VERSION")
	} else {
		wantGR := "version: " + grVer
		for name, content := range map[string]string{
			".github/workflows/ci.yml":      ciYML,
			".github/workflows/release.yml": releaseYML,
		} {
			if strings.Contains(content, `"~> v2"`) {
				t.Errorf("%s uses floating GoReleaser range \"~> v2\"; pin exact %s", name, grVer)
			}
			if !strings.Contains(content, wantGR) {
				t.Errorf("%s does not contain %q (out of sync with Makefile GORELEASER_VERSION)", name, wantGR)
			}
		}
	}
}

func TestCosignReleaseSigning(t *testing.T) {
	t.Parallel()
	cfg := readRepoFile(t, ".goreleaser.yml")
	for _, required := range []string{"signs:", "cmd: cosign", "artifacts: checksum"} {
		if !strings.Contains(cfg, required) {
			t.Errorf(".goreleaser.yml is missing Cosign release signing setting %q", required)
		}
	}
	releaseYML := readRepoFile(t, ".github/workflows/release.yml")
	if !strings.Contains(releaseYML, "sigstore/cosign-installer@") {
		t.Error(".github/workflows/release.yml must install cosign via sigstore/cosign-installer")
	}
	if !strings.Contains(releaseYML, "actions/attest-sbom@") {
		t.Error(".github/workflows/release.yml must attest SBOMs via actions/attest-sbom")
	}
	if !strings.Contains(releaseYML, "--skip=sign") {
		t.Error(".github/workflows/release.yml snapshot dry-run must explicitly pass --skip=sign")
	}

	// Enforce strict privilege separation between read-only PR dry-run and
	// tag-only publishing in release.yml.
	jobs := parseJobBlocks(releaseYML)
	dryRun := strings.Join(jobs["release-dry-run"], "\n")
	if dryRun == "" {
		t.Error(".github/workflows/release.yml is missing release-dry-run job")
	} else {
		if strings.Contains(dryRun, ": write") {
			t.Error(".github/workflows/release.yml release-dry-run job must not request any write permissions")
		}
		if !strings.Contains(dryRun, "contents: read") {
			t.Error(".github/workflows/release.yml release-dry-run job must declare contents: read")
		}
	}
	pub := strings.Join(jobs["release"], "\n")
	if !strings.Contains(pub, "if: startsWith(github.ref, 'refs/tags/v')") {
		t.Error(".github/workflows/release.yml release job must be gated by if: startsWith(github.ref, 'refs/tags/v')")
	}
}

func TestCustomGCLAndNilAwayAuditLockstep(t *testing.T) {
	t.Parallel()
	makefile := readRepoFile(t, "Makefile")
	customGCL := readRepoFile(t, ".custom-gcl.yml")
	auditYML := readRepoFile(t, ".github/workflows/nilaway-audit.yml")

	var glVer string
	for raw := range strings.SplitSeq(makefile, "\n") {
		if m := makeVarRE.FindStringSubmatch(strings.TrimSuffix(raw, "\r")); m != nil && m[1] == "GOLANGCI_LINT_VERSION" {
			glVer = m[2]
			break
		}
	}
	if glVer == "" {
		t.Fatal("Makefile is missing GOLANGCI_LINT_VERSION")
	}
	if !strings.Contains(customGCL, "version: "+glVer) {
		t.Errorf(".custom-gcl.yml version does not match Makefile GOLANGCI_LINT_VERSION (%s)", glVer)
	}
	hasInstall, hasCache := checkToolVersionLockstep(auditYML, "github.com/golangci/golangci-lint/v2/cmd/golangci-lint", "gl-", glVer)
	if !hasInstall {
		t.Errorf(".github/workflows/nilaway-audit.yml does not install exact golangci-lint@%s", glVer)
	}
	if !hasCache {
		t.Errorf(".github/workflows/nilaway-audit.yml cache key does not contain exact gl-%s", glVer)
	}
	if !strings.Contains(auditYML, "hashFiles('.custom-gcl.yml')") {
		t.Error(".github/workflows/nilaway-audit.yml cache key must include hashFiles('.custom-gcl.yml')")
	}
}

func TestFullTreeIntegrationLintAndDependabotGuard(t *testing.T) {
	t.Parallel()
	ciYML := readRepoFile(t, ".github/workflows/ci.yml")
	if strings.Contains(ciYML, "--new-from-rev") {
		t.Error(".github/workflows/ci.yml should run full-tree --build-tags=integration lint without --new-from-rev")
	}
	if strings.Count(ciYML, "golangci-lint run --build-tags=integration") < 3 {
		t.Error(".github/workflows/ci.yml must run full-tree --build-tags=integration across Linux, macOS, and Windows")
	}

	autoMerge := readRepoFile(t, ".github/workflows/dependabot-auto-merge.yml")
	for _, required := range []string{
		"permissions: {}",
		"if: github.actor == 'dependabot[bot]'",
		"version-update:semver-major",
		"dependabot/fetch-metadata@",
	} {
		if !strings.Contains(autoMerge, required) {
			t.Errorf(".github/workflows/dependabot-auto-merge.yml is missing required security guard %q", required)
		}
	}
	if strings.Contains(autoMerge, "actions/checkout") {
		t.Error(".github/workflows/dependabot-auto-merge.yml must not check out untrusted PR code")
	}
}

func TestFuzzTargetsInLockstep(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	registryRaw := readRepoFile(t, "scripts/fuzz-targets.txt")
	ciYML := readRepoFile(t, ".github/workflows/ci.yml")

	registry := make(map[string]bool)
	for line := range strings.SplitSeq(registryRaw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			t.Fatalf("scripts/fuzz-targets.txt: malformed line %q", line)
		}
		key := fields[0] + " " + fields[1]
		registry[key] = true

		// Verify the Fuzz* function actually exists in the target package.
		pkgDir := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(fields[0], "./")))
		testFiles, err := filepath.Glob(filepath.Join(pkgDir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		foundFunc := false
		for _, tf := range testFiles {
			data, readErr := os.ReadFile(tf) //nolint:gosec // package test file under repo root
			if readErr != nil {
				t.Fatal(readErr)
			}
			for tl := range strings.SplitSeq(string(data), "\n") {
				if m := fuzzFuncRE.FindStringSubmatch(tl); m != nil && m[1] == fields[1] {
					foundFunc = true
					break
				}
			}
			if foundFunc {
				break
			}
		}
		if !foundFunc {
			t.Errorf("scripts/fuzz-targets.txt lists %s, but func %s was not found in %s/*_test.go", key, fields[1], fields[0])
		}
	}

	ciTargets := make(map[string]bool)
	for _, m := range fuzzMatrixRE.FindAllStringSubmatch(ciYML, -1) {
		ciTargets[m[1]+" "+m[2]] = true
	}

	for key := range registry {
		if !ciTargets[key] {
			t.Errorf("fuzz target %q is in scripts/fuzz-targets.txt but missing from .github/workflows/ci.yml fuzz matrix", key)
		}
	}
	for key := range ciTargets {
		if !registry[key] {
			t.Errorf("fuzz target %q is in .github/workflows/ci.yml fuzz matrix but missing from scripts/fuzz-targets.txt", key)
		}
	}
}

type goReleaserBuild struct {
	id              string
	main            string
	anchor          string
	mergeAnchor     string
	env             []string
	hasEnv          bool
	flags           []string
	hasFlags        bool
	modTimestamp    string
	hasModTimestamp bool
}

type parsedGoReleaser struct {
	builds            []goReleaserBuild
	checksumAlgorithm string
	sbomEntries       int
}

func parseGoReleaserConfig(cfg string) parsedGoReleaser {
	var parsed parsedGoReleaser
	section := ""
	subList := ""
	var cur *goReleaserBuild

	for _, line := range splitLinesCRLF(cfg) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := lineIndent(line)
		if indent == 0 {
			section = strings.TrimSuffix(trimmed, ":")
			subList = ""
			cur = nil
			if strings.HasPrefix(trimmed, "sboms:") && strings.Contains(trimmed, "[]") {
				parsed.sbomEntries = 0
				section = ""
			}
			continue
		}
		switch section {
		case "builds":
			cur, subList = parseGoReleaserBuildLine(&parsed, cur, subList, indent, trimmed)
		case "checksum":
			if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.TrimSpace(k) == "algorithm" {
				parsed.checksumAlgorithm = unquoteYAMLValue(v)
			}
		case "sboms":
			if indent == 2 && strings.HasPrefix(trimmed, "- ") {
				parsed.sbomEntries++
			}
		}
	}
	resolveGoReleaserAnchors(parsed.builds)
	return parsed
}

func parseGoReleaserBuildLine(parsed *parsedGoReleaser, cur *goReleaserBuild, subList string, indent int, trimmed string) (*goReleaserBuild, string) {
	if indent == 2 && strings.HasPrefix(trimmed, "-") {
		parsed.builds = append(parsed.builds, goReleaserBuild{})
		cur = &parsed.builds[len(parsed.builds)-1]
		subList = ""
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		if anchor, ok := strings.CutPrefix(rest, "&"); ok {
			cur.anchor = anchor
		} else if k, v, ok := strings.Cut(rest, ":"); ok && strings.TrimSpace(k) == "<<" {
			cur.mergeAnchor = strings.TrimPrefix(strings.TrimSpace(v), "*")
		}
		return cur, subList
	}
	if cur == nil {
		return nil, ""
	}
	if indent == 4 {
		subList = ""
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			return cur, subList
		}
		key, val := strings.TrimSpace(k), unquoteYAMLValue(v)
		switch key {
		case "id":
			cur.id = val
		case "main":
			cur.main = val
		case "mod_timestamp":
			cur.modTimestamp = val
			cur.hasModTimestamp = true
		case "env":
			cur.hasEnv = true
			if val != "[]" {
				subList = key
			}
		case "flags":
			cur.hasFlags = true
			if val != "[]" {
				subList = key
			}
		}
		return cur, subList
	}
	if indent >= 6 && strings.HasPrefix(trimmed, "- ") {
		item := unquoteYAMLValue(strings.TrimPrefix(trimmed, "- "))
		switch subList {
		case "env":
			cur.env = append(cur.env, item)
		case "flags":
			cur.flags = append(cur.flags, item)
		}
	}
	return cur, subList
}

func resolveGoReleaserAnchors(builds []goReleaserBuild) {
	anchors := make(map[string]goReleaserBuild)
	for _, b := range builds {
		if b.anchor != "" {
			anchors[b.anchor] = b
		}
	}
	for i := range builds {
		base, ok := anchors[builds[i].mergeAnchor]
		if !ok {
			continue
		}
		if !builds[i].hasEnv {
			builds[i].env = base.env
		}
		if !builds[i].hasFlags {
			builds[i].flags = base.flags
		}
		if !builds[i].hasModTimestamp {
			builds[i].modTimestamp = base.modTimestamp
		}
	}
}

func validateGoReleaserHardening(cfg string) []string {
	parsed := parseGoReleaserConfig(cfg)
	var errs []string
	if len(parsed.builds) == 0 {
		errs = append(errs, "no builds defined")
	}
	for _, b := range parsed.builds {
		name := b.id
		if name == "" {
			name = b.main
		}
		if !slices.Contains(b.env, "CGO_ENABLED=0") {
			errs = append(errs, "build "+name+" missing CGO_ENABLED=0")
		}
		if !slices.Contains(b.flags, "-trimpath") {
			errs = append(errs, "build "+name+" missing -trimpath")
		}
		if b.modTimestamp == "" {
			errs = append(errs, "build "+name+" missing mod_timestamp")
		}
	}
	if parsed.checksumAlgorithm != "sha256" {
		errs = append(errs, "checksum.algorithm="+parsed.checksumAlgorithm+" (want sha256)")
	}
	if parsed.sbomEntries == 0 {
		errs = append(errs, "sboms has no entries")
	}
	return errs
}

func TestGoReleaserCoversAllCommandsAndReproducibility(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	cfg := readRepoFile(t, ".goreleaser.yml")
	parsed := parseGoReleaserConfig(cfg)

	entries, err := os.ReadDir(filepath.Join(root, "cmd"))
	if err != nil {
		t.Fatal(err)
	}
	cmdsInRepo := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() {
			cmdsInRepo[entry.Name()] = true
		}
	}

	cmdsInConfig := make(map[string]bool)
	for _, b := range parsed.builds {
		if name, ok := strings.CutPrefix(b.main, "./cmd/"); ok {
			cmdsInConfig[name] = true
		}
	}

	for name := range cmdsInRepo {
		if !cmdsInConfig[name] {
			t.Errorf("cmd/%s exists in repository but has no build entry in .goreleaser.yml", name)
		}
	}
	for name := range cmdsInConfig {
		if !cmdsInRepo[name] {
			t.Errorf(".goreleaser.yml references ./cmd/%s which does not exist", name)
		}
	}

	for _, problem := range validateGoReleaserHardening(cfg) {
		t.Errorf(".goreleaser.yml: %s", problem)
	}
}

func TestPolicyParsersUnit(t *testing.T) {
	t.Parallel()

	t.Run("uses pinning", func(t *testing.T) {
		t.Parallel()
		sample := strings.Join([]string{
			"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"      - uses: ./.github/actions/build-svn-cmdline-helpers",
			"      - uses: actions/setup-go@v5",
			"      - uses: actions/cache@caa296126883cff596d87d8935842f9db880ef25",
		}, "\n")
		got := checkUsesPinning(sample)
		want := []string{
			"actions/setup-go@v5",
			"actions/cache@caa296126883cff596d87d8935842f9db880ef25",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("checkUsesPinning = %v, want %v", got, want)
		}
	})

	t.Run("job block parsing and job-level timeout including CRLF", func(t *testing.T) {
		t.Parallel()
		sample := "name: Demo\r\njobs:\r\n  build:\r\n    timeout-minutes: 10\r\n    runs-on: ubuntu-latest\r\n\r\n  step_only_timeout:\r\n    runs-on: ubuntu-latest\r\n    steps:\r\n      - run: echo hi\r\n        timeout-minutes: 5\r\n"
		jobs := parseJobBlocks(sample)
		if len(jobs) != 2 {
			t.Fatalf("parsed %d jobs, want 2: %v", len(jobs), jobs)
		}
		if !hasJobTimeout(jobs["build"]) {
			t.Fatal("build job should satisfy job-level timeout")
		}
		if hasJobTimeout(jobs["step_only_timeout"]) {
			t.Fatal("step-level timeout-minutes must not satisfy job-level timeout policy")
		}
	})

	t.Run("checkout persist-credentials spacing, with-before-uses, and with-block scope", func(t *testing.T) {
		t.Parallel()
		sample := strings.Join([]string{
			"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"        with:",
			"          persist-credentials: false",
			"      - with:",
			"          persist-credentials: false",
			"        uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"      - uses:  actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"    env:",
			"      NOTE: |",
			"        persist-credentials: false",
		}, "\n")
		got := checkCheckoutPersistCredentials(sample)
		want := []int{7}
		if !slices.Equal(got, want) {
			t.Fatalf("checkCheckoutPersistCredentials = %v, want %v", got, want)
		}
	})

	t.Run("setup-go version policy", func(t *testing.T) {
		t.Parallel()
		sample := strings.Join([]string{
			"      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7",
			"        with:",
			"          go-version: \"1.26.x\"",
			"          check-latest: true",
			"      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7",
			"        with:",
			"          go-version-file: \"go.mod\"",
			"      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7",
			"        with:",
			"          go-version: \"1.26.0\"",
		}, "\n")
		got := checkSetupGoVersionPolicy(sample)
		if len(got) != 5 {
			t.Fatalf("checkSetupGoVersionPolicy = %v (len %d), want 5 violations", got, len(got))
		}
	})

	t.Run("tool version lockstep rejects prefix substrings", func(t *testing.T) {
		t.Parallel()
		ciSample := "key: lint-tools-Linux-X64-go1.26-al-v1.7.12-dc-v0.54.0-gl-v2.15.0\ngo install github.com/rhysd/actionlint/cmd/actionlint@v1.7.12\n"
		if okInstall, okCache := checkToolVersionLockstep(ciSample, "github.com/rhysd/actionlint/cmd/actionlint", "al-", "v1.7.1"); okInstall || okCache {
			t.Fatalf("prefix version v1.7.1 should not match v1.7.12: install=%v cache=%v", okInstall, okCache)
		}
		if okInstall, okCache := checkToolVersionLockstep(ciSample, "github.com/rhysd/actionlint/cmd/actionlint", "al-", "v1.7.12"); !okInstall || !okCache {
			t.Fatalf("exact version v1.7.12 should match: install=%v cache=%v", okInstall, okCache)
		}
	})

	t.Run("goreleaser effective settings ignore comments and catch missing defaults", func(t *testing.T) {
		t.Parallel()
		bad := strings.Join([]string{
			"# -trimpath CGO_ENABLED=0 mod_timestamp: checksum: sboms:",
			"builds:",
			"  - &build_defaults",
			"    id: a",
			"    main: ./cmd/a",
			"    env:",
			"      - CGO_ENABLED=0",
			"    mod_timestamp: \"{{ .CommitTimestamp }}\"",
			"  - id: b",
			"    main: ./cmd/b",
			"checksum:",
			"  algorithm: sha1",
			"sboms: []",
		}, "\n")
		errs := validateGoReleaserHardening(bad)
		if len(errs) != 6 {
			t.Fatalf("validateGoReleaserHardening(bad) = %v (len %d), want 6 errors", errs, len(errs))
		}

		emptyOverride := strings.Join([]string{
			"builds:",
			"  - &build_defaults",
			"    id: a",
			"    main: ./cmd/a",
			"    env:",
			"      - CGO_ENABLED=0",
			"    flags:",
			"      - -trimpath",
			"    mod_timestamp: \"{{ .CommitTimestamp }}\"",
			"  - <<: *build_defaults",
			"    id: b",
			"    main: ./cmd/b",
			"    env: []",
			"    flags: []",
			"    mod_timestamp: \"\"",
			"checksum:",
			"  algorithm: sha256",
			"sboms:",
			"  - artifacts: archive",
		}, "\n")
		if got := validateGoReleaserHardening(emptyOverride); len(got) != 3 {
			t.Fatalf("validateGoReleaserHardening(emptyOverride) = %v (len %d), want 3 errors", got, len(got))
		}
	})
}
