//go:build unix

package sqlitesnap

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenLiveReadOnlyPreservesSHMDeadManLock(t *testing.T) {
	const sourceEnv = "TELECINE_TEST_SHM_SOURCE"
	if src := os.Getenv(sourceEnv); src != "" {
		db, _, unregister, err := OpenLiveReadOnly(src)
		if err != nil {
			t.Fatal(err)
		}
		defer unregister()
		defer func() { _ = db.Close() }()
		var name string
		if err := db.QueryRow(`SELECT name FROM items`).Scan(&name); err != nil || name != "committed" {
			t.Fatalf("read live WAL: name=%q err=%v", name, err)
		}
		fmt.Println("ready")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	}

	src := filepath.Join(t.TempDir(), "live.db")
	writer := seedWALTestDB(t, src, []string{"committed"})
	t.Cleanup(func() { _ = writer.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOpenLiveReadOnlyPreservesSHMDeadManLock$")
	cmd.Env = append(os.Environ(), sourceEnv+"="+src)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("live reader subprocess: %v", err)
		}
	}()
	output := bufio.NewReader(stdout)
	if line, err := output.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("live reader did not become ready: %q (%v)", line, err)
	}

	shm, err := os.Open(src + "-shm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = writer.Close()
		_ = shm.Close()
	})
	// SQLite's Unix WAL DMS byte is 128. F_GETLK observes the reader's
	// shared lock without acquiring one and ignores this process's writer lock.
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart, Start: 128, Len: 1}
	if err := syscall.FcntlFlock(shm.Fd(), syscall.F_GETLK, &lock); err != nil {
		t.Fatalf("query SQLite SHM dead-man lock: %v", err)
	}
	if lock.Type != syscall.F_RDLCK || int(lock.Pid) != cmd.Process.Pid {
		t.Fatalf("want live reader's shared SHM dead-man lock, got type=%d pid=%d", lock.Type, lock.Pid)
	}
}

func TestSnapshotConsistentPreservesSameProcessWriterSHM(t *testing.T) {
	src := filepath.Join(t.TempDir(), "writer.db")
	writer := seedWALTestDB(t, src, []string{"committed"})
	shm, err := os.Open(src + "-shm")
	if err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	// Keep the descriptor open until the writer closes to preserve POSIX locks.
	defer func() { _ = shm.Close() }()
	defer func() { _ = writer.Close() }()
	before, err := io.ReadAll(shm)
	if err != nil || len(before) == 0 {
		t.Fatalf("read initialized SHM: size=%d err=%v", len(before), err)
	}
	dst := filepath.Join(t.TempDir(), "snapshot.db")
	if err := SnapshotConsistent(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	after := make([]byte, len(before))
	if _, err := shm.ReadAt(after, 0); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("live preview changed the writer's SHM, err=%v", err)
	}
	if got := readItemNames(t, dst, "ro"); len(got) != 1 || got[0] != "committed" {
		t.Fatalf("live snapshot did not capture the committed row: %v", got)
	}
}
