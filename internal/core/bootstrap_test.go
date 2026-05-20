package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// -----------------------------------------------------------------------------
// Pure unit tests for the helper functions exercised by init().
//
// findGoTestAncestor is exercised via an in-memory fake processNode chain so we
// can simulate any process hierarchy deterministically without spawning real
// children.
// -----------------------------------------------------------------------------

// fakeProcessNode is a synthetic processNode for testing findGoTestAncestor.
// Build a chain via chainNodes(child, parent, grandparent, ...).
type fakeProcessNode struct {
	pidValue    int
	procName    string
	procCmdline []string
	procCT      int64
	procCwd     string
	parentNode  *fakeProcessNode
	nameErr     error
	cmdlineErr  error
	ctErr       error
	cwdErr      error
	parentErr   error
}

func (f *fakeProcessNode) pid() int                   { return f.pidValue }
func (f *fakeProcessNode) name() (string, error)      { return f.procName, f.nameErr }
func (f *fakeProcessNode) cmdline() ([]string, error) { return f.procCmdline, f.cmdlineErr }
func (f *fakeProcessNode) createTime() (int64, error) { return f.procCT, f.ctErr }
func (f *fakeProcessNode) cwd() (string, error)       { return f.procCwd, f.cwdErr }
func (f *fakeProcessNode) parent() (processNode, error) {
	if f.parentErr != nil {
		return nil, f.parentErr
	}
	if f.parentNode == nil {
		return nil, nil
	}
	return f.parentNode, nil
}

// chainNodes wires `nodes` together so nodes[i].parent == nodes[i+1].
// nodes[0] is the leaf (current process); the last node has no parent.
func chainNodes(nodes ...*fakeProcessNode) *fakeProcessNode {
	for i := 0; i < len(nodes)-1; i++ {
		nodes[i].parentNode = nodes[i+1]
	}
	return nodes[0]
}

func TestFindGoTestAncestor_SelfIsGoTestBinary(t *testing.T) {
	leaf := &fakeProcessNode{pidValue: 100, procName: "core.test", procCT: 12345}
	pid, ct, _, ok := findGoTestAncestor(leaf, leaf.pidValue)
	if !ok {
		t.Fatal("expected to find go-test ancestor (self matches *.test)")
	}
	if pid != 100 || ct != 12345 {
		t.Fatalf("expected pid=100 ct=12345, got pid=%d ct=%d", pid, ct)
	}
}

func TestFindGoTestAncestor_GoTestDriverParent(t *testing.T) {
	leaf := &fakeProcessNode{pidValue: 200, procName: "bash"}
	parent := &fakeProcessNode{pidValue: 199, procName: "go", procCmdline: []string{"/usr/bin/go", "test", "./..."}, procCT: 9999}
	chainNodes(leaf, parent)
	pid, ct, _, ok := findGoTestAncestor(leaf, leaf.pidValue)
	if !ok {
		t.Fatal("expected to find `go test` driver as parent")
	}
	if pid != 199 || ct != 9999 {
		t.Fatalf("expected pid=199 ct=9999, got pid=%d ct=%d", pid, ct)
	}
}

func TestFindGoTestAncestor_DeepChain(t *testing.T) {
	leaf := &fakeProcessNode{pidValue: 300, procName: "helper"}
	bash := &fakeProcessNode{pidValue: 299, procName: "bash"}
	sh := &fakeProcessNode{pidValue: 298, procName: "sh"}
	gotest := &fakeProcessNode{pidValue: 297, procName: "go", procCmdline: []string{"go", "test"}, procCT: 5555}
	chainNodes(leaf, bash, sh, gotest)
	pid, ct, _, ok := findGoTestAncestor(leaf, leaf.pidValue)
	if !ok {
		t.Fatal("expected walk to find go-test ancestor across multiple shell hops")
	}
	if pid != 297 || ct != 5555 {
		t.Fatalf("expected pid=297 ct=5555, got pid=%d ct=%d", pid, ct)
	}
}

func TestFindGoTestAncestor_NoGoTestInChain(t *testing.T) {
	leaf := &fakeProcessNode{pidValue: 400, procName: "helper"}
	bash := &fakeProcessNode{pidValue: 399, procName: "bash"}
	zsh := &fakeProcessNode{pidValue: 398, procName: "zsh"}
	launchd := &fakeProcessNode{pidValue: 1, procName: "launchd"}
	chainNodes(leaf, bash, zsh, launchd)
	_, _, _, ok := findGoTestAncestor(leaf, leaf.pidValue)
	if ok {
		t.Fatal("expected walk to find NO go-test ancestor (chain contains only shells + init)")
	}
}

func TestFindGoTestAncestor_RespectsMaxHops(t *testing.T) {
	// Build a chain of (processWalkMaxHops + 5) shells, with a go-test driver
	// at the very top. The walk should give up before reaching it.
	depth := processWalkMaxHops + 5
	nodes := make([]*fakeProcessNode, depth+1)
	for i := 0; i < depth; i++ {
		nodes[i] = &fakeProcessNode{pidValue: 500 - i, procName: "bash"}
	}
	nodes[depth] = &fakeProcessNode{pidValue: 500 - depth, procName: "go", procCmdline: []string{"go", "test"}, procCT: 1}
	chainNodes(nodes...)
	_, _, _, ok := findGoTestAncestor(nodes[0], nodes[0].pidValue)
	if ok {
		t.Fatalf("expected walk to give up after %d hops; go-test was buried at depth %d", processWalkMaxHops, depth)
	}
}

func TestLooksLikeGoTestProcess_MatchesGoTestDriver(t *testing.T) {
	cases := []struct {
		name string
		node *fakeProcessNode
		want bool
	}{
		{"go test", &fakeProcessNode{procName: "go", procCmdline: []string{"/usr/bin/go", "test", "./..."}}, true},
		{"go run", &fakeProcessNode{procName: "go", procCmdline: []string{"/usr/bin/go", "run", "."}}, false},
		{"package.test", &fakeProcessNode{procName: "myproject.test"}, true},
		{"package.test.exe", &fakeProcessNode{procName: "myproject.test.exe"}, true},
		{"bash", &fakeProcessNode{procName: "bash"}, false},
		{"go (no args)", &fakeProcessNode{procName: "go", procCmdline: []string{"go"}}, false},
		{"go (cmdline error)", &fakeProcessNode{procName: "go", cmdlineErr: errBoom}, false},
		{"name error", &fakeProcessNode{nameErr: errBoom}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := looksLikeGoTestProcess(tc.node)
			if got != tc.want {
				t.Fatalf("looksLikeGoTestProcess(%q): got %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

var errBoom = errBoomT("boom")

type errBoomT string

func (e errBoomT) Error() string { return string(e) }

func TestHashSessionID_DeterministicForSameInputs(t *testing.T) {
	a := hashSessionID(12345, 1700000000000)
	b := hashSessionID(12345, 1700000000000)
	if a != b {
		t.Fatalf("hashSessionID should be deterministic for identical inputs, got %q vs %q", a, b)
	}
	if len(a) != 64 {
		t.Fatalf("hashSessionID should produce a 64-char hex sha256 digest, got len=%d (%q)", len(a), a)
	}
}

func TestHashSessionID_DiffersForDifferentInputs(t *testing.T) {
	a := hashSessionID(12345, 1700000000000)
	b := hashSessionID(12346, 1700000000000)
	c := hashSessionID(12345, 1700000000001)
	if a == b {
		t.Fatalf("hashSessionID should differ when pid differs, both %q", a)
	}
	if a == c {
		t.Fatalf("hashSessionID should differ when createTime differs, both %q", a)
	}
}

// -----------------------------------------------------------------------------
// E2E tests that simulate different process-tree hierarchies and assert the
// resulting session IDs are correct.
//
// Each scenario builds a tiny standalone program that imports this package,
// prints its SessionID, and exits. The program is launched under various
// shell / driver wrappers to produce the hierarchy under test.
// -----------------------------------------------------------------------------

// helperProgramModule compiles the bootstrap_test_helper subpackage into a
// throw-away binary in a TempDir and returns its absolute path. Living under
// internal/core/bootstrap_test_helper/ lets it import the unexported sessionID
// logic from the same internal subtree without any go.mod gymnastics.
//
// Returns the binary path and the module root directory (callers occasionally
// need it as a cwd anchor for `go run`-style scenarios).
func helperProgramModule(t *testing.T) (binPath, moduleRoot string) {
	t.Helper()

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot determine caller path")
	}
	rootAbs, err := filepath.Abs(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	if err != nil {
		t.Fatalf("resolve module root: %v", err)
	}

	binName := "bootstrap-helper"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binAbs := filepath.Join(t.TempDir(), binName)
	if out, err := runCmd(rootAbs, nil, "go", "build", "-o", binAbs, "./internal/core/bootstrap_test_helper"); err != nil {
		t.Fatalf("go build helper: %v\n%s", err, out)
	}
	return binAbs, rootAbs
}

// runAndCaptureSessionID runs the helper binary under the given wrapper and
// returns the printed session ID.
//
// The wrapper is a slice of command arguments where one element equals the
// sentinel "@@HELPER@@"; that element is replaced with the helper binary path
// before exec. This lets a test express e.g. `["bash", "-c", "@@HELPER@@"]` or
// `["sh", "-c", "bash -c @@HELPER@@"]` etc.
//
// Pass extraEnv to inject env vars (e.g. TESTCONTAINERS_SESSION_ID_OVERRIDE).
func runAndCaptureSessionID(t *testing.T, binPath string, wrapper []string, extraEnv map[string]string) string {
	t.Helper()
	args := make([]string, len(wrapper))
	for i, a := range wrapper {
		if strings.Contains(a, "@@HELPER@@") {
			args[i] = strings.ReplaceAll(a, "@@HELPER@@", binPath)
		} else {
			args[i] = a
		}
	}
	if len(args) == 0 {
		t.Fatal("wrapper must not be empty")
	}
	out, err := runCmd("", extraEnv, args[0], args[1:]...)
	if err != nil {
		t.Fatalf("wrapper %v failed: %v\noutput:\n%s", wrapper, err, out)
	}
	line := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if line == "" {
		t.Fatalf("wrapper %v produced empty output\nfull output:\n%s", wrapper, out)
	}
	return line
}

// TestSessionID_DirectChildOfShell_ThroughBashWrapper verifies the no-ancestor
// branch with one intermediate shell. The helper's parent is bash; bash's
// parent is the test binary (which IS a go-test process). We expect the walk
// to find that go-test ancestor and consequently the session ID to MATCH the
// outer test's session ID — i.e. reuse the same reaper.
func TestSessionID_LaunchedFromGoTest_ReusesAncestorSessionID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess-spawning test under -short")
	}
	binPath, _ := helperProgramModule(t)

	// Outer (this test) is running under `go test`. The helper is launched
	// directly from the test binary; the walk should find this very test
	// binary (matches `*.test` suffix) and use its pid+createTime. Therefore
	// the helper's session ID must equal SessionID() observed in this test.
	out := runAndCaptureSessionID(t, binPath, []string{"@@HELPER@@"}, nil)
	if out != SessionID() {
		t.Fatalf("helper launched as direct child of `*.test` binary should inherit session ID %q, got %q", SessionID(), out)
	}
}

// TestSessionID_OverrideEnvTakesPrecedence verifies the explicit override env
// var bypasses any process-tree walking.
func TestSessionID_OverrideEnvTakesPrecedence(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess-spawning test under -short")
	}
	binPath, _ := helperProgramModule(t)

	cases := []string{
		"my-explicit-session-id",
		"another-one-12345",
		"  trimmed-with-spaces  ", // expect override to be trimmed
	}
	for _, override := range cases {
		t.Run(strings.TrimSpace(override), func(t *testing.T) {
			out := runAndCaptureSessionID(t, binPath, []string{"@@HELPER@@"}, map[string]string{
				sessionIDOverrideEnvVar: override,
			})
			want := strings.TrimSpace(override)
			if out != want {
				t.Fatalf("override %q: expected session ID %q, got %q", override, want, out)
			}
		})
	}
}

// TestSessionID_DeepShellChain_StillFindsGoTestAncestor verifies the
// process-walk handles intermediate shells. We launch the helper from inside a
// nested `sh -c "bash -c <helper>"` started by this test binary. The walk
// should still find the outer `*.test` ancestor and reuse its session ID.
//
// Without the fork's walking logic, intermediate shells would mask the
// `go test` ancestor and the helper would fall into the no-ancestor branch
// with a fresh session ID.
func TestSessionID_DeepShellChain_StillFindsGoTestAncestor(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess-spawning test under -short")
	}
	if runtime.GOOS == "windows" {
		t.Skip("test relies on sh/bash; skip on Windows")
	}
	binPath, _ := helperProgramModule(t)

	out := runAndCaptureSessionID(t, binPath, []string{
		"sh", "-c", "bash -c '@@HELPER@@'",
	}, nil)
	if out != SessionID() {
		t.Fatalf("helper launched via sh→bash from the test binary should still find the go-test ancestor and reuse session ID %q, got %q", SessionID(), out)
	}
}

// TestSessionID_TwoParallelGoTestsUnderSharedShell_DistinctIDs simulates two
// genuinely independent `go test` invocations launched in parallel from a
// shared shell — the situation that breaks under the pre-fork logic.
//
// We can't easily `go test` arbitrary packages in a unit test, but we can
// reproduce the same shape by launching two helper binaries that fake being a
// `*.test` binary. Each binary's parent is the shell; their walk-up sees
// themselves first (because they ARE `*.test`-named here) but they have
// distinct pids, so the resulting session IDs must differ.
func TestSessionID_TwoParallelTestBinariesUnderSharedShell_DistinctIDs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess-spawning test under -short")
	}
	if runtime.GOOS == "windows" {
		t.Skip("test relies on bash; skip on Windows")
	}
	binPath, dir := helperProgramModule(t)

	// Rename the helper to look like a *.test binary so the walk sees the
	// helper itself as a go-test process — but each invocation still has a
	// distinct pid, so the session IDs MUST differ.
	fakeTestBin := filepath.Join(dir, "fake.test")
	if err := os.Rename(binPath, fakeTestBin); err != nil {
		t.Fatalf("rename helper to %q: %v", fakeTestBin, err)
	}

	out, err := runCmd("", nil, "bash", "-c",
		fakeTestBin+" & "+fakeTestBin+" & wait")
	if err != nil {
		t.Fatalf("parallel bash launch failed: %v\n%s", err, out)
	}
	lines := []string{}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 session ID outputs, got %d:\n%s", len(lines), out)
	}
	if lines[0] == lines[1] {
		t.Fatalf("two parallel *.test binaries under a shared bash should produce DIFFERENT session IDs (their own pids differ), got both %q", lines[0])
	}
}

// runCmd runs a command in `dir` (empty = inherit) with extra env vars merged
// on top of os.Environ(), and returns combined stdout+stderr.
func runCmd(dir string, extraEnv map[string]string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(extraEnv) > 0 {
		env := os.Environ()
		for k, v := range extraEnv {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
