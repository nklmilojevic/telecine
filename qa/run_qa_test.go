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

// run-qa.sh neither exports nor echoes what follows READY: the sandbox
// names only its control API there, and the runner reads the rest of its
// state from /_qa/state. Whatever the line holds, even more than the
// kernel's limit for one environment entry or for all of exec's
// arguments, Node still starts.
func TestRunQAStartsTheRunnerWhateverTheReadyLineHolds(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	src, err := os.ReadFile("run-qa.sh")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write := func(rel, body string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("qa/run-qa.sh", string(src), 0o700)
	write("internal/webui/dist/index.html", "", 0o600)
	// go build writes a sandbox that prints a READY line over 1 MiB, with a
	// sentinel the run's output must not hold, then
	// waits to be stopped; node records that it ran and what it was given.
	write("stub/go", `#!/usr/bin/env bash
set -eu
out="$3"
mkdir -p "$(dirname "$out")"
case "$4" in
  ./qa/sandbox)
    printf '#!/usr/bin/env bash\n{ printf "READY {\\"sentinel\\":\\"qa-ready-payload-7c41\\",\\"missingFiles\\":\\""; head -c 1200000 /dev/zero | tr "\\\\0" a; printf "\\"}\\n"; }\nexec sleep 30\n' >"$out" ;;
  *) printf '#!/bin/sh\n' >"$out" ;;
esac
chmod +x "$out"
`, 0o700)
	ran := filepath.Join(root, "node-ran")
	write("stub/node", "#!/bin/sh\nenv | grep -c '^QA_READY_JSON=' >"+ran+" || true\n", 0o700)

	cmd := exec.Command("bash", filepath.Join(root, "qa", "run-qa.sh"))
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(root, "stub")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"QA_WORK_DIR=", "QA_KEEP_WORK_DIR=", "TMPDIR="+t.TempDir())
	out, err := cmd.CombinedOutput()
	echoed := strings.Contains(string(out), "qa-ready-payload-7c41")
	tail := string(out)
	if len(tail) > 2000 {
		tail = tail[len(tail)-2000:]
	}
	if err != nil {
		t.Fatalf("run-qa.sh failed: %v\n%s", err, tail)
	}
	got, err := os.ReadFile(ran)
	if err != nil {
		t.Fatalf("the runner did not start: %v\n%s", err, tail)
	}
	if strings.TrimSpace(string(got)) != "0" {
		t.Fatalf("the runner's environment holds QA_READY_JSON")
	}
	if echoed {
		t.Fatal("run-qa.sh echoed the READY payload")
	}
}
