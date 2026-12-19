package importer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/fsjournal"
	"github.com/nklmilojevic/telecine/internal/mediainfo"
)

const (
	// DefaultReadinessAge is the minimum time since last modification before a download file is considered settled.
	DefaultReadinessAge = 10 * time.Second
	// DefaultSampleMinDuration is the default minimum video duration below which heuristic samples are rejected.
	DefaultSampleMinDuration = 120 * time.Second
)

var (
	// ErrDownloadNotReady indicates the download still contains partial markers or recently modified files.
	ErrDownloadNotReady = errors.New("download is not ready for import")
	// ErrSourceNotFound indicates the requested source path itself does not exist on disk.
	ErrSourceNotFound = errors.New("source path not found")
	// ErrNoVideoFiles indicates no recognized video files were found in the source path.
	ErrNoVideoFiles = errors.New("no video files found")
	// ErrSampleOnly indicates only sample video files were found.
	ErrSampleOnly = errors.New("only sample video files found")
)

var videoExtensions = map[string]struct{}{
	".mkv":  {},
	".mp4":  {},
	".m4v":  {},
	".avi":  {},
	".ts":   {},
	".m2ts": {},
	".mov":  {},
	".wmv":  {},
	".webm": {},
	".mpg":  {},
	".mpeg": {},
	".flv":  {},
	".vob":  {},
	".ogm":  {},
	".ogv":  {},
	".divx": {},
	".xvid": {},
	".mk3d": {},
	".wtv":  {},
	".asf":  {},
	".rm":   {},
	".rmvb": {},
	".3gp":  {},
	".m2v":  {},
	".iso":  {},
	".img":  {},
}

var partialSuffixes = []string{
	".!qb",
	".part",
	".downloading",
}

// IsVideoFile reports whether path has a recognized video container extension.
func IsVideoFile(p string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(p)))
	_, ok := videoExtensions[ext]
	return ok
}

// HasPartialMarker reports whether filename indicates an incomplete download.
func HasPartialMarker(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, suffix := range partialSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// VideoCandidate represents a probed, non-sample video file eligible for import.
type VideoCandidate struct {
	Path      string
	Size      int64
	ModTime   time.Time
	MediaInfo *domain.MediaInfo
}

// SkippedImportFile records a file encountered during download scanning/import that was not imported.
type SkippedImportFile struct {
	Path   string
	Reason string
	// identity is, for a sample, the file the scan classified: its stat
	// identity before it was probed, still the file at Path after. Zero
	// when that could not be verified.
	identity fileIdentity
}

// DownloadScanResult captures accepted video candidates, non-video files, and skipped samples.
type DownloadScanResult struct {
	Videos         []VideoCandidate
	NonVideoFiles  []string
	SkippedSamples []SkippedImportFile
	// PassedOver lists the entries the scan does not look at, each as
	// itself, never resolved: temp and backup files, everything in a
	// hold-shaped folder (a folder there it cannot list as one entry), and
	// entries that resolve outside the download.
	PassedOver []string
}

// ScanDownloadCandidates discovers video files in sourcePath, verifies containment in allowedBaseDir,
// checks readiness (partial markers and modification age), probes candidates, and filters samples.
func ScanDownloadCandidates(
	ctx context.Context,
	prober mediainfo.Prober,
	allowedBaseDir string,
	resolvedSource string,
	movieRuntimeMinutes int,
	readinessAge time.Duration,
	sampleMinDuration time.Duration,
	now time.Time,
) ([]VideoCandidate, error) {
	scanRes, err := scanDownload(ctx, prober, allowedBaseDir, resolvedSource, movieRuntimeMinutes, readinessAge, sampleMinDuration, now)
	return scanRes.Videos, err
}

// scanDownload is ScanDownloadCandidates with the samples it rejected,
// which it also returns with ErrSampleOnly.
func scanDownload(
	ctx context.Context,
	prober mediainfo.Prober,
	allowedBaseDir string,
	resolvedSource string,
	movieRuntimeMinutes int,
	readinessAge time.Duration,
	sampleMinDuration time.Duration,
	now time.Time,
) (DownloadScanResult, error) {
	scanRes, err := scanDownloadMedia(ctx, prober, allowedBaseDir, resolvedSource, movieRuntimeMinutes, readinessAge, sampleMinDuration, now)
	if err != nil {
		// A scan that found only samples still names them.
		return scanRes, err
	}
	sort.SliceStable(scanRes.Videos, func(i, j int) bool {
		if scanRes.Videos[i].Size != scanRes.Videos[j].Size {
			return scanRes.Videos[i].Size > scanRes.Videos[j].Size
		}
		return scanRes.Videos[i].Path < scanRes.Videos[j].Path
	})
	return scanRes, nil
}

func scanDownloadMedia(
	ctx context.Context,
	prober mediainfo.Prober,
	allowedBaseDir string,
	resolvedSource string,
	runtimeMinutes int,
	readinessAge time.Duration,
	sampleMinDuration time.Duration,
	now time.Time,
) (DownloadScanResult, error) {
	info, err := os.Stat(resolvedSource)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DownloadScanResult{}, fmt.Errorf("%w: stat source %q: %w", ErrSourceNotFound, resolvedSource, err)
		}
		return DownloadScanResult{}, fmt.Errorf("stat source %q: %w", resolvedSource, err)
	}

	type rawCandidate struct {
		path    string
		size    int64
		modTime time.Time
	}

	var candidates []rawCandidate
	var nonVideos, passedOver []string
	// hold is the outermost hold-shaped directory the walk is inside, if
	// any: WalkDir finishes a directory before its next sibling, so one
	// path covers every nested entry.
	var hold string
	// Two entries, such as a file and a symlink to it, can resolve to one
	// path; it is listed once.
	listed := make(map[string]bool)
	// The download as its entries resolve, for telling them inside it.
	scanRoot, err := resolvePathWithMissingTail(resolvedSource)
	if err != nil {
		return DownloadScanResult{}, fmt.Errorf("resolve source %q: %w", resolvedSource, err)
	}

	if !info.IsDir() {
		if HasPartialMarker(filepath.Base(resolvedSource)) {
			return DownloadScanResult{}, fmt.Errorf("%w: partial marker on %q", ErrDownloadNotReady, resolvedSource)
		}
		parentDir := filepath.Dir(resolvedSource)
		if filepath.Clean(parentDir) != filepath.Clean(allowedBaseDir) {
			if err := checkDirForPartialMarkers(ctx, allowedBaseDir, parentDir); err != nil {
				return DownloadScanResult{}, err
			}
		}
		if !IsVideoFile(resolvedSource) {
			return DownloadScanResult{}, fmt.Errorf("%w: %q", ErrNoVideoFiles, resolvedSource)
		}
		if readinessAge > 0 && now.Sub(info.ModTime()) < readinessAge {
			return DownloadScanResult{}, fmt.Errorf("%w: %q modified %s ago (< %s)", ErrDownloadNotReady, resolvedSource, now.Sub(info.ModTime()).Round(time.Millisecond), readinessAge)
		}
		candidates = append(candidates, rawCandidate{
			path:    resolvedSource,
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	} else {
		err := filepath.WalkDir(resolvedSource, func(entryPath string, d fs.DirEntry, walkErr error) error {
			if hold != "" && !isWithinDir(hold, entryPath) {
				hold = ""
			}
			if walkErr != nil {
				if hold != "" && d != nil && d.IsDir() && errors.Is(walkErr, fs.ErrPermission) {
					// What the service cannot list in a hold is passed over
					// unseen as one entry, which is no regular file, so it
					// never passes for one an import left.
					passedOver = append(passedOver, filepath.Clean(entryPath))
					return fs.SkipDir
				}
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}

			// A passed-over entry is recorded as itself, before anything
			// resolves it: a symlink in a hold proves nothing about the file
			// it names, nor may it stop the import beside the hold.
			if hold != "" {
				if !d.IsDir() {
					passedOver = append(passedOver, filepath.Clean(entryPath))
				}
				return nil
			}

			// Enforce containment on every entry, catching symlinks pointing outside allowedBaseDir.
			resolvedEntry, cerr := EnsureContained(allowedBaseDir, entryPath)
			if cerr != nil {
				return cerr
			}

			name := d.Name()
			if d.IsDir() {
				if fsjournal.IsHoldDir(name) {
					// A name proves nothing: what a hold holds is passed
					// over, never skipped unseen, so a proof of the download
					// still accounts for it.
					hold = filepath.Clean(entryPath)
					return nil
				}
				if isUnpackingDirName(name) {
					return fmt.Errorf("%w: unpacking directory %q", ErrDownloadNotReady, entryPath)
				}
				return nil
			}

			if HasPartialMarker(name) {
				return fmt.Errorf("%w: partial marker %q", ErrDownloadNotReady, entryPath)
			}
			// An entry that resolves outside this download, as a symlink
			// into a sibling download, is not one of its files: it is
			// passed over as itself, so no import takes or removes the file
			// it names.
			if !isWithinDir(scanRoot, resolvedEntry) {
				passedOver = append(passedOver, filepath.Clean(entryPath))
				return nil
			}

			if strings.HasSuffix(name, fsjournal.TempFileSuffix) || strings.HasSuffix(name, BackupFileSuffix) {
				passedOver = append(passedOver, filepath.Clean(entryPath))
				return nil
			}
			if listed[filepath.Clean(resolvedEntry)] {
				return nil
			}
			listed[filepath.Clean(resolvedEntry)] = true

			if !IsVideoFile(resolvedEntry) {
				nonVideos = append(nonVideos, filepath.Clean(resolvedEntry))
				return nil
			}

			finfo, statErr := os.Stat(resolvedEntry)
			if statErr != nil {
				return statErr
			}
			if readinessAge > 0 && now.Sub(finfo.ModTime()) < readinessAge {
				return fmt.Errorf("%w: %q modified %s ago (< %s)", ErrDownloadNotReady, resolvedEntry, now.Sub(finfo.ModTime()).Round(time.Millisecond), readinessAge)
			}
			candidates = append(candidates, rawCandidate{
				path:    resolvedEntry,
				size:    finfo.Size(),
				modTime: finfo.ModTime(),
			})
			return nil
		})
		if err != nil {
			return DownloadScanResult{}, err
		}
	}

	if len(candidates) == 0 {
		return DownloadScanResult{NonVideoFiles: nonVideos, PassedOver: passedOver}, ErrNoVideoFiles
	}

	var accepted []VideoCandidate
	var skippedSamples []SkippedImportFile
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return DownloadScanResult{}, err
		}
		// The file as it is before it is probed: a sample is recorded by
		// this identity, and only if the probed file is still it.
		before, beforeErr := os.Lstat(cand.path)
		var mi *domain.MediaInfo
		var isSample bool
		if prober != nil {
			probed, err := prober.Probe(ctx, cand.path)
			if err != nil {
				return DownloadScanResult{}, fmt.Errorf("probe candidate %q: %w", cand.path, err)
			}
			mi = probed
			isSample = IsSample(cand.path, mi, runtimeMinutes, sampleMinDuration)
		} else {
			isSample = HasSampleName(cand.path)
		}
		if isSample {
			skippedSamples = append(skippedSamples, SkippedImportFile{
				Path:     cand.path,
				Reason:   "sample file",
				identity: classifiedIdentity(cand.path, before, beforeErr),
			})
			continue
		}
		accepted = append(accepted, VideoCandidate{
			Path:      cand.path,
			Size:      cand.size,
			ModTime:   cand.modTime,
			MediaInfo: mi,
		})
	}

	sort.Strings(nonVideos)
	sort.SliceStable(accepted, func(i, j int) bool {
		return accepted[i].Path < accepted[j].Path
	})

	if len(accepted) == 0 {
		if len(skippedSamples) > 0 {
			return DownloadScanResult{
				NonVideoFiles:  nonVideos,
				SkippedSamples: skippedSamples,
				PassedOver:     passedOver,
			}, ErrSampleOnly
		}
		return DownloadScanResult{NonVideoFiles: nonVideos, PassedOver: passedOver}, ErrNoVideoFiles
	}

	return DownloadScanResult{
		Videos:         accepted,
		NonVideoFiles:  nonVideos,
		SkippedSamples: skippedSamples,
		PassedOver:     passedOver,
	}, nil
}

func checkDirForPartialMarkers(ctx context.Context, allowedBaseDir, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		entryPath := filepath.Join(dir, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			if _, cerr := EnsureContained(allowedBaseDir, entryPath); cerr != nil {
				return cerr
			}
		}
		if entry.IsDir() && isUnpackingDirName(entry.Name()) {
			return fmt.Errorf("%w: unpacking directory %q", ErrDownloadNotReady, entryPath)
		}
		if !entry.IsDir() && HasPartialMarker(entry.Name()) {
			return fmt.Errorf("%w: partial marker %q", ErrDownloadNotReady, entryPath)
		}
	}
	return nil
}

func isUnpackingDirName(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	return strings.HasPrefix(upper, "_UNPACK_") || strings.HasPrefix(upper, "_FAILED_")
}

// classifiedIdentity is the stat identity of the file at path that a scan
// classified, before (from an lstat taken before it was probed, or the
// error of that lstat): zero unless it was a regular file and the file at
// path is still it after the probe, by inode, size and modification time,
// as the file journal pins a file.
func classifiedIdentity(path string, before os.FileInfo, beforeErr error) fileIdentity {
	if beforeErr != nil || !before.Mode().IsRegular() {
		return fileIdentity{}
	}
	id := fileIdentity{Size: before.Size(), ModTimeUnix: before.ModTime().UTC().UnixNano(), SysID: statSysID(before)}
	after, err := os.Lstat(path)
	if err != nil || id.SysID == "" || !fsjournal.Identity(id).Describes(after) {
		return fileIdentity{}
	}
	return id
}

// IsSample reports whether a probed video file appears to be a sample based on
// Radarr's DetectSample runtime thresholds and filename/parent heuristics.
func IsSample(filePath string, mi *domain.MediaInfo, movieRuntimeMinutes int, sampleMinDuration time.Duration) bool {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".flv", ".strm", ".iso", ".img", ".m2ts":
		return false
	}

	if mi == nil || mi.RuntimeSeconds <= 0 {
		return true
	}

	threshold := sampleMinDuration
	if threshold <= 0 {
		threshold = DefaultSampleMinDuration
	}

	// When using the default threshold and the movie has a known runtime, apply Radarr's
	// runtime-tiered minimums while still enforcing the 120s floor for sample-named files.
	if threshold == DefaultSampleMinDuration {
		minSec := 0
		if HasSampleName(filePath) {
			minSec = int(DefaultSampleMinDuration.Seconds())
		}
		if movieRuntimeMinutes > 0 {
			radarrMin := radarrMinimumRuntimeSeconds(movieRuntimeMinutes)
			if radarrMin > minSec {
				minSec = radarrMin
			}
		} else if minSec == 0 {
			minSec = int(DefaultSampleMinDuration.Seconds())
		}
		return mi.RuntimeSeconds < minSec
	}

	return time.Duration(mi.RuntimeSeconds)*time.Second < threshold
}

// HasSampleName reports whether the file stem or its parent has a sample token.
func HasSampleName(filePath string) bool {
	base := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	parent := filepath.Base(filepath.Dir(filePath))
	return containsSampleToken(base) || containsSampleToken(parent)
}

func containsSampleToken(s string) bool {
	fields := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	for _, tok := range fields {
		if tok == "sample" {
			return true
		}
	}
	return false
}

func radarrMinimumRuntimeSeconds(movieRuntimeMinutes int) int {
	switch {
	case movieRuntimeMinutes <= 3:
		return 15
	case movieRuntimeMinutes <= 10:
		return 90
	case movieRuntimeMinutes <= 30:
		return 300
	default:
		return 600
	}
}
