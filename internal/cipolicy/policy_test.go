// Package cipolicy contains repository-level conformity tests that enforce
// CI/CD supply-chain, reliability, and configuration lockstep invariants.
package cipolicy

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	matches, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	setup := filepath.Join(root, ".github", "copilot-setup-steps.yml")
	if _, statErr := os.Stat(setup); statErr == nil {
		matches = append(matches, setup)
	}
	slices.Sort(matches)
	return matches
}

func actionFiles(t *testing.T) []string {
	t.Helper()
	files := workflowFiles(t)
	matches, err := filepath.Glob(filepath.Join(repoRoot(t), ".github", "actions", "*", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, matches...)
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
	goReleaserCmd = regexp.MustCompile(`^\s*main:\s*\./cmd/([a-zA-Z0-9_-]+)\s*$`)
)

// checkUsesPinning returns an error description for every non-local `uses:` line
// that is not pinned to a full 40-hex-character commit SHA with a `# v...` comment.
func checkUsesPinning(content string) []string {
	var violations []string
	for line := range strings.SplitSeq(content, "\n") {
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
// of jobID -> body lines.
func parseJobBlocks(content string) map[string][]string {
	jobs := make(map[string][]string)
	inJobs := false
	currentJob := ""
	for line := range strings.SplitSeq(content, "\n") {
		if !inJobs {
			if strings.TrimSpace(line) == "jobs:" && !strings.HasPrefix(line, " ") {
				inJobs = true
			}
			continue
		}
		// A non-indented non-empty, non-comment line ends `jobs:`.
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

// checkCheckoutPersistCredentials verifies that every `actions/checkout` step
// explicitly sets `persist-credentials: false` so GITHUB_TOKEN is not left in
// `.git/config` during test execution.
func checkCheckoutPersistCredentials(content string) []int {
	lines := strings.Split(content, "\n")
	var missingLines []int
	for i, line := range lines {
		if !strings.Contains(line, "uses: actions/checkout@") {
			continue
		}
		found := false
		for j := i + 1; j < len(lines); j++ {
			trimmed := strings.TrimSpace(lines[j])
			if strings.HasPrefix(trimmed, "- ") {
				break
			}
			if trimmed == "persist-credentials: false" {
				found = true
				break
			}
		}
		if !found {
			missingLines = append(missingLines, i+1)
		}
	}
	return missingLines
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

		// Every job must declare an explicit timeout-minutes to avoid 6h hangs.
		jobs := parseJobBlocks(content)
		if len(jobs) == 0 {
			t.Errorf("%s: no jobs parsed under jobs:", rel)
		}
		for _, jobID := range slices.Sorted(maps.Keys(jobs)) {
			hasTimeout := false
			for _, line := range jobs[jobID] {
				if strings.HasPrefix(strings.TrimSpace(line), "timeout-minutes:") {
					hasTimeout = true
					break
				}
			}
			if !hasTimeout {
				t.Errorf("%s: job %q is missing timeout-minutes", rel, jobID)
			}
		}

		// Every actions/checkout step must set persist-credentials: false.
		for _, ln := range checkCheckoutPersistCredentials(content) {
			t.Errorf("%s:%d: actions/checkout must set persist-credentials: false", rel, ln)
		}

		// Workflows must use 1.26.x / 1.27.x + check-latest rather than
		// go-version-file: go.mod (which installs unpatched 1.26.0).
		if strings.Contains(content, "go-version-file: go.mod") {
			t.Errorf("%s: use explicit minor wildcard (e.g. 1.26.x + check-latest: true) instead of go-version-file: go.mod", rel)
		}
	}
}

func TestToolVersionsInLockstep(t *testing.T) {
	t.Parallel()
	makefile := readRepoFile(t, "Makefile")
	ciYML := readRepoFile(t, ".github/workflows/ci.yml")

	makeVars := make(map[string]string)
	for line := range strings.SplitSeq(makefile, "\n") {
		if m := makeVarRE.FindStringSubmatch(line); m != nil {
			makeVars[m[1]] = m[2]
		}
	}

	checks := []struct {
		makeVar string
		pkg     string
	}{
		{"GOLANGCI_LINT_VERSION", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint"},
		{"GOVULNCHECK_VERSION", "golang.org/x/vuln/cmd/govulncheck"},
		{"ACTIONLINT_VERSION", "github.com/rhysd/actionlint/cmd/actionlint"},
		{"DEADCODE_VERSION", "golang.org/x/tools/cmd/deadcode"},
	}

	for _, tc := range checks {
		ver, ok := makeVars[tc.makeVar]
		if !ok {
			t.Errorf("Makefile is missing %s", tc.makeVar)
			continue
		}
		wantInstall := tc.pkg + "@" + ver
		if !strings.Contains(ciYML, wantInstall) {
			t.Errorf(".github/workflows/ci.yml does not contain %q (out of sync with Makefile %s=%s)", wantInstall, tc.makeVar, ver)
		}
		if !strings.Contains(ciYML, "-"+ver) {
			t.Errorf(".github/workflows/ci.yml cache key does not include version %s for %s", ver, tc.makeVar)
		}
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

func TestGoReleaserCoversAllCommandsAndReproducibility(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	cfg := readRepoFile(t, ".goreleaser.yml")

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
	for line := range strings.SplitSeq(cfg, "\n") {
		if m := goReleaserCmd.FindStringSubmatch(line); m != nil {
			cmdsInConfig[m[1]] = true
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

	for _, required := range []string{"CGO_ENABLED=0", "-trimpath", "mod_timestamp:", "checksum:", "sboms:"} {
		if !strings.Contains(cfg, required) {
			t.Errorf(".goreleaser.yml is missing required hardening setting %q", required)
		}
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

	t.Run("job block parsing", func(t *testing.T) {
		t.Parallel()
		sample := "name: Demo\njobs:\n  build:\n    timeout-minutes: 10\n    runs-on: ubuntu-latest\n  test:\n    runs-on: ubuntu-latest\n"
		jobs := parseJobBlocks(sample)
		if len(jobs) != 2 {
			t.Fatalf("parsed %d jobs, want 2: %v", len(jobs), jobs)
		}
		if !strings.Contains(strings.Join(jobs["build"], "\n"), "timeout-minutes: 10") {
			t.Fatalf("build job missing timeout-minutes: %v", jobs["build"])
		}
		if strings.Contains(strings.Join(jobs["test"], "\n"), "timeout-minutes:") {
			t.Fatalf("test job unexpectedly had timeout-minutes: %v", jobs["test"])
		}
	})

	t.Run("checkout persist-credentials", func(t *testing.T) {
		t.Parallel()
		sample := strings.Join([]string{
			"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"        with:",
			"          persist-credentials: false",
			"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7",
			"      - run: go test ./...",
		}, "\n")
		got := checkCheckoutPersistCredentials(sample)
		want := []int{4}
		if !slices.Equal(got, want) {
			t.Fatalf("checkCheckoutPersistCredentials = %v, want %v", got, want)
		}
	})
}
