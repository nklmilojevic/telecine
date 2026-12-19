package invariants

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/nklmilojevic/telecine/internal/fsjournal"
)

// transientSuffixes end the names transfer.go and sidecar_promotion.go give
// temp copies, backups and staged sidecars, including truncated long names.
var transientSuffixes = []string{".telecine.tmp", ".telecine.bak", ".telecine.sidecar-stage"}

// transientPatterns are the generated dotfile names: source holds
// (fsjournal/paths.go, and importer/legacy_cleanup_record.go for the holds
// of legacy cleanup records) and legacy movie move staging
// (importer/legacy_movie_move.go), and the private folder a blackhole
// removal moves entries into to delete them (download/blackhole_remove.go),
// which a crash, or an entry it had to keep, leaves behind. The temp files
// of the pre-journal subtitle writer are fsjournal's to name.
var transientPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^\.telecine-(source|moving|dest|removing)-[0-9a-f]{16}$`),
}

// sidecarBackupDir holds long-name sidecar backups (episode_importer.go). The
// importer keeps the directory; only what is inside it is left over.
const sidecarBackupDir = ".telecine-sidecar-backups"

// IsTransientName reports whether a file or directory name is one telecine
// creates only for the duration of an operation: temp copies, backups,
// staged sidecars, source holds, move staging and subtitle temp files.
func IsTransientName(name string) bool {
	for _, suffix := range transientSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	for _, re := range transientPatterns {
		if re.MatchString(name) {
			return true
		}
	}
	return fsjournal.IsLegacySubtitleTempName(name)
}

// rootScan is what a walk of the managed directories found.
type rootScan struct {
	roots     []string
	missing   []string // registered root folders that do not exist
	files     []string // every regular file, including those inside transient directories
	transient []string // outermost transient entries
}

func (r rootScan) insideTransient(p string) bool {
	for _, t := range r.transient {
		if strings.HasPrefix(p, t+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (r rootScan) leftovers() []Violation {
	out := make([]Violation, 0, len(r.transient)+len(r.missing))
	for _, p := range r.transient {
		out = append(out, Violation{I4RecoveryComplete, p, "transient file left under a managed root"})
	}
	for _, p := range r.missing {
		out = append(out, Violation{I4RecoveryComplete, p, "registered root folder is missing, so it was not inspected"})
	}
	return out
}

// managedRoots are the directories to inspect. Registered root folders must
// exist; the others (extra roots, recycle bins, download directories) may not
// have been created yet.
type managedRoots struct {
	paths      []string
	registered map[string]bool
}

// configuredRoots returns the extra roots plus every root folder, recycle bin
// and local download directory recorded in the database, cleaned, resolved
// and deduplicated.
func configuredRoots(ctx context.Context, db *sql.DB, extra []string) (managedRoots, error) {
	folders, err := queryStrings(ctx, db, `SELECT path FROM root_folders`)
	if err != nil {
		return managedRoots{}, fmt.Errorf("list root folders: %w", err)
	}
	bins, err := recycleBins(ctx, db)
	if err != nil {
		return managedRoots{}, err
	}
	downloads, err := downloadRoots(ctx, db)
	if err != nil {
		return managedRoots{}, err
	}
	// Roots are taken as given: an explicit root or a registered root folder
	// may legitimately end in whitespace. Download directories are trimmed
	// where they are read, as the scheduler trims them.
	normalize := func(r string) string {
		r = filepath.Clean(r)
		// A root may itself be a symlink to the library; follow it once.
		// Symlinks below the root are never followed.
		if resolved, err := filepath.EvalSymlinks(r); err == nil {
			r = resolved
		}
		return r
	}
	out := managedRoots{registered: make(map[string]bool)}
	for _, r := range folders {
		if r != "" {
			out.registered[normalize(r)] = true
		}
	}
	for _, r := range slices.Concat(extra, folders, bins, downloads) {
		if r != "" {
			out.paths = append(out.paths, normalize(r))
		}
	}
	slices.Sort(out.paths)
	out.paths = slices.Compact(out.paths)
	return out, nil
}

// downloadRoots are the local download directories the scheduler uses that
// are known without asking a client: remote path mappings' local paths and
// the directories of Transmission and blackhole clients.
func downloadRoots(ctx context.Context, db *sql.DB) ([]string, error) {
	mappings, err := queryStrings(ctx, db, `SELECT local_path FROM remote_path_mappings`)
	if err != nil {
		return nil, fmt.Errorf("list remote path mappings: %w", err)
	}
	// The scheduler trims these before use (collectAllowedDirs), so a
	// directory saved with surrounding whitespace is the trimmed one.
	var out []string
	for _, p := range mappings {
		out = append(out, strings.TrimSpace(p))
	}
	settings, err := queryStrings(ctx, db, `SELECT settings_json FROM download_clients`)
	if err != nil {
		return nil, fmt.Errorf("list download clients: %w", err)
	}
	for _, raw := range settings {
		var s struct {
			Directory   string `json:"directory"`
			WatchFolder string `json:"watchFolder"`
		}
		if json.Unmarshal([]byte(raw), &s) != nil {
			continue
		}
		out = append(out, strings.TrimSpace(s.Directory), strings.TrimSpace(s.WatchFolder))
	}
	return out, nil
}

func queryStrings(ctx context.Context, db *sql.DB, q string) ([]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func recycleBins(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT value_json FROM settings WHERE key IN ('mediamanagement', 'tv_mediamanagement')`)
	if err != nil {
		return nil, fmt.Errorf("read media management settings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("scan media management settings: %w", err)
		}
		var mm struct {
			RecycleBinPath *string `json:"recycleBinPath"`
			RecycleBin     *string `json:"recycleBin"`
		}
		if json.Unmarshal([]byte(raw), &mm) != nil {
			continue
		}
		for _, p := range []*string{mm.RecycleBinPath, mm.RecycleBin} {
			if p != nil && strings.TrimSpace(*p) != "" {
				out = append(out, strings.TrimSpace(*p))
			}
		}
	}
	return out, rows.Err()
}

func scanRoots(ctx context.Context, db *sql.DB, extra []string) (rootScan, error) {
	roots, err := configuredRoots(ctx, db, extra)
	if err != nil {
		return rootScan{}, err
	}
	scan := rootScan{roots: roots.paths}
	seen := make(map[string]struct{})
	for _, root := range roots.paths {
		// A registered root that does not resolve to a directory, including a
		// symlink whose target vanished, was not inspected.
		if roots.registered[root] {
			if info, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
				scan.missing = append(scan.missing, root)
				continue
			}
		}
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p == root && errors.Is(err, fs.ErrNotExist) {
					return fs.SkipDir
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, dup := seen[p]; dup {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			seen[p] = struct{}{}
			transient := IsTransientName(d.Name()) || filepath.Base(filepath.Dir(p)) == sidecarBackupDir
			if p != root && transient && !scan.insideTransient(p) {
				scan.transient = append(scan.transient, p)
			}
			if d.Type().IsRegular() {
				scan.files = append(scan.files, p)
			}
			return nil
		})
		if err != nil {
			return rootScan{}, fmt.Errorf("scan root %q: %w", root, err)
		}
	}
	return scan, nil
}

// hashFile hashes a regular file. It never follows a symlink and never blocks
// on a FIFO: it checks the entry first, opens without blocking and verifies
// the opened file is the entry it checked.
func hashFile(p string) (string, error) {
	before, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not a regular file", p)
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return "", fmt.Errorf("%q changed while opening it", p)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
