package organizer_test

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/nklmilojevic/telecine/internal/organizer"
)

func TestTheLongestBuiltPathIsOneTheKernelAccepts(t *testing.T) {
	var b strings.Builder
	for b.Len() < organizer.MaxFilePathBytes {
		part := "/" + strings.Repeat("a", min(200, organizer.MaxFilePathBytes-b.Len()-1))
		if b.Len()+len(part) > organizer.MaxFilePathBytes || len(part) == 1 {
			break
		}
		b.WriteString(part)
	}
	path := b.String()
	if len(path) != organizer.MaxFilePathBytes {
		t.Fatalf("built a %d-byte path, want %d", len(path), organizer.MaxFilePathBytes)
	}
	if _, err := os.Lstat(path); errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("a %d-byte path is too long for the kernel: %v", len(path), err)
	}
	if _, err := os.Lstat(path + "a"); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("a %d-byte path = %v, want ENAMETOOLONG: the budget is not at the limit", len(path)+1, err)
	}
}
