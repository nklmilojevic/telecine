package importer

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/nklmilojevic/telecine/internal/domain"
)

var (
	// ErrPathTraversal indicates a path attempted directory traversal or symlink escape.
	ErrPathTraversal = errors.New("path traversal or symlink escape rejected")
	// ErrPathOutsideAllowedRoot indicates a resolved path lies outside permitted root directories.
	ErrPathOutsideAllowedRoot = errors.New("path lies outside allowed root directory")
)

// ApplyRemotePathMappings translates a download client's remote path to a local path
// using the longest matching prefix for host (case-insensitive).
func ApplyRemotePathMappings(host, remotePath string, mappings []domain.RemotePathMapping) string {
	normRemote := normalizeSlashPath(remotePath)
	if normRemote == "" {
		return ""
	}

	var (
		bestLen     = -1
		bestMapping *domain.RemotePathMapping
	)

	for i := range mappings {
		m := &mappings[i]
		if !strings.EqualFold(strings.TrimSpace(m.Host), strings.TrimSpace(host)) {
			continue
		}
		normPrefix := normalizeSlashPath(m.RemotePath)
		if normPrefix == "" {
			continue
		}
		if hasSlashPrefixBoundary(normRemote, normPrefix) && len(normPrefix) > bestLen {
			bestLen = len(normPrefix)
			bestMapping = m
		}
	}

	if bestMapping == nil {
		return filepath.Clean(filepath.FromSlash(normRemote))
	}

	normPrefix := normalizeSlashPath(bestMapping.RemotePath)
	rel := strings.TrimPrefix(normRemote, normPrefix)
	rel = strings.TrimPrefix(rel, "/")
	localBase := filepath.Clean(filepath.FromSlash(normalizeSlashPath(bestMapping.LocalPath)))
	if rel == "" {
		return localBase
	}
	return filepath.Clean(filepath.Join(localBase, filepath.FromSlash(rel)))
}

func normalizeSlashPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	slashed := strings.ReplaceAll(trimmed, "\\", "/")
	cleaned := path.Clean(slashed)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func hasSlashPrefixBoundary(target, prefix string) bool {
	if target == prefix {
		return true
	}
	if prefix == "/" {
		return strings.HasPrefix(target, "/")
	}
	return strings.HasPrefix(target, prefix+"/")
}

// EnsureContained resolves symlinks on baseDir and targetPath (including walking up to the
// deepest existing ancestor when targetPath does not yet exist) and verifies that targetPath
// contains no ".." traversal and resolves inside baseDir.
func EnsureContained(baseDir, targetPath string) (string, error) {
	if strings.TrimSpace(baseDir) == "" || strings.TrimSpace(targetPath) == "" {
		return "", fmt.Errorf("%w: empty baseDir or targetPath", ErrPathTraversal)
	}
	if hasDotDotSegment(baseDir) || hasDotDotSegment(targetPath) {
		return "", fmt.Errorf("%w: '..' segment in path %q", ErrPathTraversal, targetPath)
	}

	realBase, err := resolveBaseDir(baseDir)
	if err != nil {
		return "", err
	}

	resolvedTarget, err := resolvePathWithMissingTail(targetPath)
	if err != nil {
		return "", err
	}

	if !isWithinDir(realBase, resolvedTarget) {
		return "", fmt.Errorf("%w: %q resolved to %q which is outside %q", ErrPathOutsideAllowedRoot, targetPath, resolvedTarget, realBase)
	}
	return resolvedTarget, nil
}

// EnsureContainedInAny verifies that targetPath is contained in at least one directory in allowedDirs.
// Returns the resolved target path and the matched resolved base directory.
func EnsureContainedInAny(allowedDirs []string, targetPath string) (resolvedTarget string, matchedBase string, err error) {
	if len(allowedDirs) == 0 {
		return "", "", fmt.Errorf("%w: no allowed directories configured", ErrPathOutsideAllowedRoot)
	}
	if hasDotDotSegment(targetPath) {
		return "", "", fmt.Errorf("%w: '..' segment in path %q", ErrPathTraversal, targetPath)
	}

	var lastErr error
	for _, base := range allowedDirs {
		if strings.TrimSpace(base) == "" {
			continue
		}
		resolved, err := EnsureContained(base, targetPath)
		if err == nil {
			realBase, baseErr := resolveBaseDir(base)
			if baseErr != nil {
				lastErr = baseErr
				continue
			}
			return resolved, realBase, nil
		}
		if errors.Is(err, ErrPathTraversal) {
			return "", "", err
		}
		lastErr = err
	}
	if lastErr != nil {
		return "", "", lastErr
	}
	return "", "", fmt.Errorf("%w: %q outside all allowed directories", ErrPathOutsideAllowedRoot, targetPath)
}

func hasDotDotSegment(p string) bool {
	parts := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for _, seg := range parts {
		if seg == ".." {
			return true
		}
	}
	return false
}

func resolveBaseDir(baseDir string) (string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base directory %q: %w", baseDir, err)
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", fmt.Errorf("evaluate symlinks on base directory %q: %w", baseDir, err)
	}
	info, err := os.Stat(realBase)
	if err != nil {
		return "", fmt.Errorf("stat base directory %q: %w", realBase, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: base path %q is not a directory", ErrPathOutsideAllowedRoot, realBase)
	}
	return filepath.Clean(realBase), nil
}

func resolvePathWithMissingTail(targetPath string) (string, error) {
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("resolve target path %q: %w", targetPath, err)
	}

	cur := absTarget
	var tail []string

	for {
		info, lerr := os.Lstat(cur)
		if lerr == nil {
			// If cur is a symlink whose target cannot be resolved (dangling symlink),
			// reject it explicitly so it cannot conceal an escape attempt.
			resolved, serr := filepath.EvalSymlinks(cur)
			if serr != nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("%w: unresolvable symlink %q: %v", ErrPathTraversal, cur, serr)
				}
				return "", fmt.Errorf("evaluate symlinks on %q: %w", cur, serr)
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(lerr) {
			return "", fmt.Errorf("lstat %q: %w", cur, lerr)
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %q", targetPath)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isWithinDir(baseDir, targetPath string) bool {
	rel, err := filepath.Rel(baseDir, targetPath)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}
