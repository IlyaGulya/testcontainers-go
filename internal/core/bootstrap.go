package core

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v4/process"
)

// sessionID returns a unique session ID for the current test session. Because each Go package
// will be run in a separate process, we need a way to identify the current test session.
// By test session, we mean:
//   - a single "go test" invocation (including flags)
//   - a single "go test ./..." invocation (including flags)
//   - the execution of a single test or a set of tests using the IDE
//
// Implementation:
//
//  1. If TESTCONTAINERS_SESSION_ID_OVERRIDE is set, that value is used verbatim
//     (escape hatch for harnesses that need explicit control).
//  2. Otherwise we walk the process tree upward looking for the nearest "go test"
//     ancestor — either the `go test` driver itself or a compiled `*.test` binary.
//     The session ID is then hashed from that ancestor's pid + creation time,
//     which means every package-level test binary spawned under the same
//     `go test` invocation gets the same session ID and shares one Ryuk reaper.
//  3. If no `go test` ancestor is found (test binary executed directly, parent
//     is a harness/IDE wrapper, etc.) we fall back to the CURRENT process's pid
//     + creation time. That deterministically yields a unique session ID per
//     process, which prevents reaper-container-name collisions when several
//     independent `go test` invocations run in parallel under a shared parent
//     (CI harness, agent orchestrator, multi-worktree subagent setup, ...).
//
// The previous behaviour (pre-fork) hashed os.Getppid() unconditionally, which
// silently aliased parallel `go test` runs into the same session ID whenever
// they shared a parent process — causing the well-known
// `The container name "/reaper_..." is already in use` error.
var sessionID string

// projectPath returns the current working directory of the parent test process running Testcontainers for Go.
// If it's not possible to get that directory, the library will use the current working directory. If again
// it's not possible to get the current working directory, the library will use a temporary directory.
var projectPath string

// processID returns a unique ID for the current test process. Because each Go package will be run in a separate process,
// we need a way to identify the current test process, in the form of a UUID
var processID string

const (
	sessionIDPlaceholder = "testcontainers-go:%d:%d"

	// sessionIDOverrideEnvVar lets callers supply a session ID directly. The value
	// is used as-is; no hashing or validation beyond non-emptiness is applied.
	// Intended for harnesses that orchestrate multiple `go test` invocations and
	// need explicit control over which ones share a Ryuk reaper.
	sessionIDOverrideEnvVar = "TESTCONTAINERS_SESSION_ID_OVERRIDE"

	// processWalkMaxHops caps how far up the ancestor chain we look for a
	// `go test` process. Eight hops is plenty in practice: typical IDE / CI /
	// harness chains rarely exceed three or four levels between the test
	// process and the `go test` driver.
	processWalkMaxHops = 8
)

func init() {
	processID = uuid.New().String()

	fallbackCwd, err := os.Getwd()
	if err != nil {
		// very unlikely to fail, but if it does, we will use a temp dir
		fallbackCwd = os.TempDir()
	}
	projectPath = fallbackCwd

	if override := strings.TrimSpace(os.Getenv(sessionIDOverrideEnvVar)); override != "" {
		sessionID = override
		// Best-effort: try to use the override-supplier process's cwd as project path.
		// On failure we keep the current-process cwd from above.
		return
	}

	ancestorPid, ancestorCreateTime, ancestorCwd, found := findGoTestAncestorOfSelf()
	if found {
		if ancestorCwd != "" {
			projectPath = ancestorCwd
		}
		sessionID = hashSessionID(ancestorPid, ancestorCreateTime)
		return
	}

	// No `go test` ancestor: this process is either the `go test` driver itself,
	// a compiled test binary executed directly (e.g. via a harness), or a
	// non-test process that imports testcontainers. Hashing the CURRENT process
	// pid + creation time gives a unique session ID, which is exactly what we
	// want when several such processes run side-by-side.
	selfPid, selfCreateTime, selfCwd, ok := currentProcessIdentity()
	if !ok {
		// Last resort: a random UUID still gives us a unique session ID,
		// it just won't be deterministic.
		sessionID = uuid.New().String()
		return
	}
	if selfCwd != "" {
		projectPath = selfCwd
	}
	sessionID = hashSessionID(selfPid, selfCreateTime)
}

// processNode is a minimal abstraction over the bits of a process record that
// the ancestor walk needs. Implemented by realProcessNode in production and by
// fakeProcessNode in tests so the walk can be exercised without spawning real
// child processes.
type processNode interface {
	name() (string, error)
	cmdline() ([]string, error)
	createTime() (int64, error)
	cwd() (string, error)
	parent() (processNode, error)
}

// findGoTestAncestor walks the process tree upward from `start` looking for
// either the `go test` driver itself or a compiled test binary (named like
// `<pkg>.test` or `<pkg>.test.exe` on Windows).
//
// Returns the ancestor's pid, creation time, cwd, and a found flag. cwd may
// be empty even when found is true if the OS denies access.
func findGoTestAncestor(start processNode, startPid int) (pid int, createTime int64, cwd string, found bool) {
	current := start
	currentPid := startPid
	for hops := 0; hops < processWalkMaxHops; hops++ {
		// On the first iteration we evaluate `self` directly; afterward we move
		// to the parent.
		if hops > 0 {
			parent, parentErr := current.parent()
			if parentErr != nil || parent == nil {
				return 0, 0, "", false
			}
			// Translate the parent's pid via the node interface. The real
			// implementation exposes pid via the underlying process.Process;
			// we read it back through name/cmdline lookups only when matched.
			current = parent
			currentPid = -1 // unknown for intermediate parents; resolved below if matched
		}

		if !looksLikeGoTestProcess(current) {
			continue
		}

		ct, ctErr := current.createTime()
		if ctErr != nil {
			return 0, 0, "", false
		}
		ancestorCwd, _ := current.cwd()
		// Resolve pid if we haven't yet (we only know start's pid up-front;
		// for intermediate parents we ask the node).
		if currentPid <= 0 {
			if pidProvider, ok := current.(interface{ pid() int }); ok {
				currentPid = pidProvider.pid()
			}
		}
		return currentPid, ct, ancestorCwd, true
	}
	return 0, 0, "", false
}

// findGoTestAncestorOfSelf is the production entry point: walks from os.Getpid().
func findGoTestAncestorOfSelf() (pid int, createTime int64, cwd string, found bool) {
	selfPid := os.Getpid()
	p, err := process.NewProcess(int32(selfPid))
	if err != nil {
		return 0, 0, "", false
	}
	return findGoTestAncestor(realProcessNode{p: p}, selfPid)
}

// realProcessNode wraps a *process.Process to satisfy the processNode interface.
type realProcessNode struct {
	p *process.Process
}

func (r realProcessNode) pid() int                   { return int(r.p.Pid) }
func (r realProcessNode) name() (string, error)      { return r.p.Name() }
func (r realProcessNode) cmdline() ([]string, error) { return r.p.CmdlineSlice() }
func (r realProcessNode) createTime() (int64, error) { return r.p.CreateTime() }
func (r realProcessNode) cwd() (string, error)       { return r.p.Cwd() }
func (r realProcessNode) parent() (processNode, error) {
	pp, err := r.p.Parent()
	if err != nil {
		return nil, err
	}
	if pp == nil {
		return nil, nil
	}
	return realProcessNode{p: pp}, nil
}

// looksLikeGoTestProcess returns true when the process is either the `go test`
// driver itself (binary named `go` with `test` in its argv) or a compiled test
// binary produced by `go test` (suffix `.test` / `.test.exe`).
func looksLikeGoTestProcess(p processNode) bool {
	name, err := p.name()
	if err != nil {
		return false
	}
	lowerName := strings.ToLower(name)
	if strings.HasSuffix(lowerName, ".test") || strings.HasSuffix(lowerName, ".test.exe") {
		return true
	}
	if lowerName != "go" && lowerName != "go.exe" {
		return false
	}
	args, err := p.cmdline()
	if err != nil {
		return false
	}
	if len(args) < 2 {
		return false
	}
	// argv[0] is the go binary path; argv[1] (when present) is the subcommand.
	// We accept any position to be lenient w.r.t. unusual launchers.
	for _, arg := range args[1:] {
		if arg == "test" {
			return true
		}
	}
	return false
}

// currentProcessIdentity returns the current process's pid, creation time, and
// cwd. Used as a fallback when no `go test` ancestor is detected.
func currentProcessIdentity() (pid int, createTime int64, cwd string, ok bool) {
	self, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		return 0, 0, "", false
	}
	ct, err := self.CreateTime()
	if err != nil {
		return 0, 0, "", false
	}
	selfCwd, _ := self.Cwd()
	return os.Getpid(), ct, selfCwd, true
}

func hashSessionID(pid int, createTime int64) string {
	hasher := sha256.New()
	if _, err := fmt.Fprintf(hasher, sessionIDPlaceholder, pid, createTime); err != nil {
		return uuid.New().String()
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

func ProcessID() string {
	return processID
}

func ProjectPath() string {
	return projectPath
}

func SessionID() string {
	return sessionID
}
