package servers

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestProcessEarlyExitCanBeStopped(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	serverProcess := startProcess(t, executable, "-test.run=^TestProcessHelperExit$")
	address, _, err := reserveAddress("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if err := serverProcess.waitForTCP(address, time.Second); err == nil {
		t.Fatal("waitForTCP succeeded after the process exited")
	}
	if err := serverProcess.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestProcessHelperExit(*testing.T) {}

func TestProcessStopDoesNotWaitForInheritedPipes(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	inSubreaper := os.Getenv("GO_SVN_INHERITED_PIPE_REAPER") == "1"
	if supportsChildSubreaper() && !inSubreaper {
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestProcessStopDoesNotWaitForInheritedPipes$") //nolint:gosec // reruns test inside dedicated Linux subreaper
		cmd.Env = append(os.Environ(), "GO_SVN_INHERITED_PIPE_REAPER=1")
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("subreaper inherited-pipe test failed: %v\n%s", runErr, out)
		}
		return
	}
	if inSubreaper {
		if reapErr := enableChildSubreaper(); reapErr != nil {
			t.Fatalf("enableChildSubreaper: %v", reapErr)
		}
	}

	t.Setenv("GO_SVN_PROCESS_PARENT", "1")
	serverProcess := startProcess(t, executable, "-test.run=^TestProcessHelperWithDescendant$")
	deadline := time.Now().Add(2 * time.Second)
	var descendantPID int
	for {
		if _, after, ok := strings.Cut(serverProcess.output.String(), "descendant-started:"); ok {
			pidStr, _, hasNewline := strings.Cut(after, "\n")
			if hasNewline {
				descendantPID, err = strconv.Atoi(strings.TrimSpace(pidStr))
				if err != nil {
					t.Fatalf("parse descendant PID %q: %v", pidStr, err)
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("helper descendant did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var reapDone chan struct{}
	if inSubreaper && descendantPID > 0 {
		reapDone = make(chan struct{})
		go func() {
			defer close(reapDone)
			<-serverProcess.done
			reapAdoptedProcess(descendantPID)
		}()
	}
	started := time.Now()
	if err := serverProcess.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if reapDone != nil {
		<-reapDone
	}
	if elapsed := time.Since(started); elapsed > processWaitDelay+time.Second {
		t.Fatalf("stop took %s", elapsed)
	}
}

func TestProcessHelperWithDescendant(t *testing.T) {
	if os.Getenv("GO_SVN_PROCESS_DESCENDANT") == "1" {
		time.Sleep(3 * time.Second)
		return
	}
	if os.Getenv("GO_SVN_PROCESS_PARENT") != "1" {
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(executable, "-test.run=^TestProcessHelperWithDescendant$") //nolint:gosec // Reruns this test binary.
	command.Env = append(os.Environ(), "GO_SVN_PROCESS_DESCENDANT=1")
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("descendant-started:%d\n", command.Process.Pid)
}

func TestSvnserveOptionsDefaults(t *testing.T) {
	var options SvnserveOptions
	options.applyDefaults()
	if options.Host != "127.0.0.1" || options.Username == "" || options.Password == "" {
		t.Fatalf("defaults not applied: %+v", options)
	}
	if options.AnonymousAccess != AccessRead || options.AuthenticatedAccess != AccessWrite {
		t.Fatalf("access defaults not applied: %+v", options)
	}
}

func TestValidateAccess(t *testing.T) {
	for _, access := range []Access{AccessNone, AccessRead, AccessWrite} {
		if err := validateAccess(access); err != nil {
			t.Fatalf("validateAccess(%q): %v", access, err)
		}
	}
	if err := validateAccess("invalid"); err == nil {
		t.Fatal("validateAccess accepted an invalid value")
	}
}

func TestWriteSvnserveConfig(t *testing.T) {
	repository := t.TempDir()
	options := SvnserveOptions{
		Username:            "alice",
		Password:            "secret",
		Realm:               "example",
		AnonymousAccess:     AccessNone,
		AuthenticatedAccess: AccessWrite,
	}
	writeSvnserveConfig(t, repository, options)

	config := readTestFile(t, filepath.Join(repository, "conf", "svnserve.conf"))
	for _, line := range []string{"anon-access = none", "auth-access = write", "password-db = passwd", "realm = example"} {
		if !strings.Contains(config, line) {
			t.Fatalf("svnserve.conf does not contain %q:\n%s", line, config)
		}
	}
	passwords := readTestFile(t, filepath.Join(repository, "conf", "passwd"))
	if !strings.Contains(passwords, "alice = secret") {
		t.Fatalf("passwd has unexpected content:\n%s", passwords)
	}
}

func TestShellQuote(t *testing.T) {
	if got, want := shellQuote("a'b"), `'a'\''b'`; got != want {
		t.Fatalf("shellQuote() = %q, want %q", got, want)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // Files written below a test directory.
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
