package qa_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// run-qa.sh deletes its work directory when it exits. Given the caller's
// directory, its parent or another directory that already holds files, it
// must refuse to run rather than delete them.
func TestRunQARefusesAWorkDirHoldingTheCallersFiles(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script, err := filepath.Abs("run-qa.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Held, so a run that does start fails fast at the sandbox instead of
	// running every journey before its cleanup.
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	addr, ok := held.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", held.Addr())
	}
	port := strconv.Itoa(addr.Port)

	for _, tc := range []struct{ name, workDir string }{
		{"current directory", "."},
		{"parent directory", ".."},
		{"current directory with a slash", "./"},
		{"existing directory with files", "data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			cwd := filepath.Join(parent, "cwd")
			sentinels := []string{
				filepath.Join(parent, "sentinel"),
				filepath.Join(cwd, "sentinel"),
				filepath.Join(cwd, "data", "sentinel"),
			}
			for _, s := range sentinels {
				if err := os.MkdirAll(filepath.Dir(s), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(s, []byte("keep"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", script)
			cmd.Dir = cwd
			cmd.Env = append(os.Environ(), "QA_WORK_DIR="+tc.workDir, "QA_CONTROL_PORT="+port, "QA_KEEP_WORK_DIR=")
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("run-qa.sh accepted QA_WORK_DIR=%q:\n%s", tc.workDir, out)
			}
			for _, s := range sentinels {
				if _, err := os.Stat(s); err != nil {
					t.Fatalf("QA_WORK_DIR=%q removed %s (%v):\n%s", tc.workDir, s, err, out)
				}
			}
		})
	}
}

// run-qa.sh deletes only a work dir it made itself with mktemp. A QA_WORK_DIR
// the caller names is kept however its path resolves, and the default
// scratch dir is removed when the run exits.
func TestRunQADeletesOnlyItsOwnScratchDir(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	script, err := filepath.Abs("run-qa.sh")
	if err != nil {
		t.Fatal(err)
	}
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Close() }()
	addr, ok := held.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", held.Addr())
	}
	// A run that starts fails fast at the sandbox, and its exit trap runs.
	run := func(t *testing.T, dir string, env ...string) []byte {
		t.Helper()
		cmd := exec.Command("bash", script)
		cmd.Dir = dir
		cmd.Env = append(append(os.Environ(), "QA_CONTROL_PORT="+strconv.Itoa(addr.Port), "QA_KEEP_WORK_DIR="), env...)
		out, _ := cmd.CombinedOutput()
		return out
	}

	for _, tc := range []struct {
		name, workDir string
		setup         func(t *testing.T, cwd string)
	}{
		{"through a missing directory", "missing/../data", func(*testing.T, string) {}},
		{"through a symlink", "link/../data", func(t *testing.T, cwd string) {
			if err := os.MkdirAll(filepath.Join(cwd, "elsewhere", "sub"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(cwd, "elsewhere", "sub"), filepath.Join(cwd, "link")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run("keeps QA_WORK_DIR "+tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			sentinel := filepath.Join(cwd, "data", "sentinel")
			if err := os.MkdirAll(filepath.Dir(sentinel), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, cwd)
			out := run(t, cwd, "QA_WORK_DIR="+tc.workDir)
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatalf("QA_WORK_DIR=%q removed %s (%v):\n%s", tc.workDir, sentinel, err, out)
			}
		})
	}

	t.Run("removes its mktemp dir", func(t *testing.T) {
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		out := run(t, t.TempDir(), "QA_WORK_DIR=", "TMPDIR="+tmp)
		left, err := filepath.Glob(filepath.Join(tmp, "telecine-qa-*"))
		if err != nil || len(left) != 0 {
			t.Fatalf("scratch dirs left after the run: %v (err=%v):\n%s", left, err, out)
		}
		if !strings.Contains(string(out), filepath.Join(tmp, "telecine-qa-")) {
			t.Fatalf("the run did not use a scratch dir under TMPDIR:\n%s", out)
		}
	})
}
