package qa_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
