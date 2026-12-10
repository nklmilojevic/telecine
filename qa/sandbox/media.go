package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	fixtureMtimeOffset = 5 * time.Minute
	sampleSRTContent   = "1\n00:00:00,500 --> 00:00:02,500\nWelcome to Lumon Industries.\n"
)

// MediaFixtures holds pre-generated real ffmpeg MKV files for materializing downloads.
// featurePath is a valid ~11-minute H.264/AAC MKV (passes Telecine's 600s sample threshold);
// samplePath is a valid 3-second H.264/AAC MKV (triggers Telecine's sample detector).
type MediaFixtures struct {
	featurePath string
	samplePath  string
}

// GenerateMediaFixtures runs ffmpeg once on startup to produce a genuine 3-second
// 640x360 H.264 + AAC MKV and stream-copies it into an 11-minute feature fixture
// so real ffprobe inside Telecine probes authentic codecs, resolution, and runtime.
func GenerateMediaFixtures(ctx context.Context, fixtureDir string) (*MediaFixtures, error) {
	if err := os.MkdirAll(fixtureDir, 0o750); err != nil {
		return nil, fmt.Errorf("create fixture dir: %w", err)
	}

	samplePath := filepath.Join(fixtureDir, "sample-3s.mkv")
	featurePath := filepath.Join(fixtureDir, "feature.mkv")

	cmdSample := exec.CommandContext(ctx, "ffmpeg",
		"-v", "error",
		"-y",
		"-f", "lavfi", "-i", "testsrc=duration=3:size=640x360:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "42", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "32k",
		samplePath,
	)
	if out, err := cmdSample.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg generate 3s mkv: %w: %s", err, strings.TrimSpace(string(out)))
	}

	// Stream-copy loop (~0.1s, no re-encode) so ffprobe reports ~669s duration,
	// exceeding Telecine's 600s Radarr DetectSample threshold for full movies/episodes.
	cmdFeature := exec.CommandContext(ctx, "ffmpeg",
		"-v", "error",
		"-y",
		"-stream_loop", "219",
		"-i", samplePath,
		"-c", "copy",
		featurePath,
	)
	if out, err := cmdFeature.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg generate feature mkv: %w: %s", err, strings.TrimSpace(string(out)))
	}

	return &MediaFixtures{
		featurePath: featurePath,
		samplePath:  samplePath,
	}, nil
}

// WriteFeatureMKV copies the feature MKV to dstPath and backdates mtime by 5 minutes.
func (m *MediaFixtures) WriteFeatureMKV(dstPath string) (int64, error) {
	return copyFileWithPastMtime(m.featurePath, dstPath)
}

// WriteSampleMKV copies the 3-second sample MKV to dstPath and backdates mtime by 5 minutes.
func (m *MediaFixtures) WriteSampleMKV(dstPath string) (int64, error) {
	return copyFileWithPastMtime(m.samplePath, dstPath)
}

// MaterializeRelease creates completed download files under targetDir.
// For season packs (explicitly flagged or release title containing ".S01."), it writes:
//   - S01E01.mkv
//   - S01E01.en.srt
//   - S01E02E03.mkv
//   - Sample/S01E01.sample.mkv
//
// Otherwise it writes <releaseName>.mkv. All files get mtime 5 minutes in the past.
func (m *MediaFixtures) MaterializeRelease(targetDir, releaseName string, seasonPack bool) (int64, error) {
	if err := os.MkdirAll(targetDir, 0o750); err != nil {
		return 0, fmt.Errorf("mkdir %q: %w", targetDir, err)
	}

	isPack := seasonPack || isSeasonPackTitle(releaseName)
	var total int64

	if isPack {
		files := []struct {
			relPath  string
			isSample bool
			isSRT    bool
		}{
			{relPath: "S01E01.mkv"},
			{relPath: "S01E01.en.srt", isSRT: true},
			{relPath: "S01E02E03.mkv"},
			{relPath: filepath.Join("Sample", "S01E01.sample.mkv"), isSample: true},
		}
		for _, f := range files {
			dst := filepath.Join(targetDir, f.relPath)
			switch {
			case f.isSRT:
				n, err := writeBytesWithPastMtime(dst, []byte(sampleSRTContent))
				if err != nil {
					return 0, err
				}
				total += n
			case f.isSample:
				n, err := m.WriteSampleMKV(dst)
				if err != nil {
					return 0, err
				}
				total += n
			default:
				n, err := m.WriteFeatureMKV(dst)
				if err != nil {
					return 0, err
				}
				total += n
			}
		}
		setPastMtime(targetDir)
		setPastMtime(filepath.Join(targetDir, "Sample"))
		return total, nil
	}

	cleanName := sanitizePathComponent(releaseName)
	if cleanName == "" {
		cleanName = "release"
	}
	if !strings.HasSuffix(strings.ToLower(cleanName), ".mkv") {
		cleanName += ".mkv"
	}
	n, err := m.WriteFeatureMKV(filepath.Join(targetDir, cleanName))
	if err != nil {
		return 0, err
	}
	setPastMtime(targetDir)
	return n, nil
}

func isSeasonPackTitle(title string) bool {
	lower := strings.ToLower(title)
	return strings.Contains(lower, ".s01.") || strings.Contains(lower, " s01 ")
}

func sanitizePathComponent(name string) string {
	cleaned := strings.TrimSpace(name)
	cleaned = strings.ReplaceAll(cleaned, "/", "_")
	cleaned = strings.ReplaceAll(cleaned, "\\", "_")
	cleaned = strings.ReplaceAll(cleaned, "..", "_")
	return cleaned
}

func copyFileWithPastMtime(srcPath, dstPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return 0, fmt.Errorf("mkdir parent %q: %w", dstPath, err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return 0, fmt.Errorf("open fixture %q: %w", srcPath, err)
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, fmt.Errorf("create %q: %w", dstPath, err)
	}

	n, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("copy to %q: %w", dstPath, copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close %q: %w", dstPath, closeErr)
	}

	setPastMtime(dstPath)
	return n, nil
}

func writeBytesWithPastMtime(dstPath string, data []byte) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return 0, fmt.Errorf("mkdir parent %q: %w", dstPath, err)
	}
	if err := os.WriteFile(dstPath, data, 0o644); err != nil {
		return 0, fmt.Errorf("write %q: %w", dstPath, err)
	}
	setPastMtime(dstPath)
	return int64(len(data)), nil
}

func setPastMtime(path string) {
	past := time.Now().Add(-fixtureMtimeOffset)
	_ = os.Chtimes(path, past, past)
}

// MediaFileEntry represents one regular file under mediaDir for GET /_qa/files.
type MediaFileEntry struct {
	RelPath string `json:"relPath"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Inode   uint64 `json:"inode"`
}

// WalkMediaFiles walks rootDir and returns metadata (including Unix inode) for all regular files.
func WalkMediaFiles(rootDir string) ([]MediaFileEntry, error) {
	files := make([]MediaFileEntry, 0)
	if _, err := os.Stat(rootDir); os.IsNotExist(err) {
		return files, nil
	}

	err := filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return statErr
		}
		rel, relErr := filepath.Rel(rootDir, p)
		if relErr != nil {
			return relErr
		}
		var inode uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
			inode = st.Ino
		}
		files = append(files, MediaFileEntry{
			RelPath: filepath.ToSlash(rel),
			Path:    p,
			Size:    info.Size(),
			Inode:   inode,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].RelPath < files[j].RelPath
	})
	return files, nil
}
