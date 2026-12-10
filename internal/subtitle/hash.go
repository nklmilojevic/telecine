package subtitle

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
)

const openSubtitlesHashChunkSize = 64 * 1024 // 64 KiB

// ComputeOpenSubtitlesHash computes the standard 64-bit OpenSubtitles moviehash
// (file size + sum of little-endian uint64 words in the first and last 64 KiB).
func ComputeOpenSubtitlesHash(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, fmt.Errorf("open video for moviehash: %w", err)
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return "", 0, fmt.Errorf("stat video for moviehash: %w", err)
	}
	size := stat.Size()
	if size < openSubtitlesHashChunkSize {
		return "", size, nil
	}

	hash := uint64(size)
	buf := make([]byte, openSubtitlesHashChunkSize)

	if _, err := io.ReadFull(f, buf); err != nil {
		return "", size, fmt.Errorf("read head chunk for moviehash: %w", err)
	}
	hash += sumUint64LE(buf)

	if _, err := f.Seek(size-openSubtitlesHashChunkSize, io.SeekStart); err != nil {
		return "", size, fmt.Errorf("seek tail chunk for moviehash: %w", err)
	}
	if _, err := io.ReadFull(f, buf); err != nil {
		return "", size, fmt.Errorf("read tail chunk for moviehash: %w", err)
	}
	hash += sumUint64LE(buf)

	return fmt.Sprintf("%016x", hash), size, nil
}

func sumUint64LE(b []byte) uint64 {
	var sum uint64
	for i := 0; i+8 <= len(b); i += 8 {
		sum += binary.LittleEndian.Uint64(b[i : i+8])
	}
	return sum
}
