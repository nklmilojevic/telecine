package scheduler

import "strings"

func normalizeWindowsVolumeGUID(rawGUID string) string {
	trimmed := strings.TrimSpace(rawGUID)
	if vol := extractWindowsVolumeIdentity(trimmed); vol != "" {
		return vol
	}
	return strings.TrimRight(strings.ToLower(trimmed), `\`)
}

func extractWindowsVolumeIdentity(finalPath string) string {
	lower := strings.ToLower(finalPath)
	if strings.HasPrefix(lower, `\\?\volume{`) {
		if end := strings.IndexByte(lower, '}'); end > 0 {
			return lower[:end+1]
		}
	}
	if strings.HasPrefix(lower, `\\?\unc\`) {
		return extractWindowsUNCShare(`\\` + finalPath[len(`\\?\UNC\`):])
	}
	return ""
}

func extractWindowsUNCShare(uncPath string) string {
	if !strings.HasPrefix(uncPath, `\\`) {
		return ""
	}
	rest := strings.TrimPrefix(uncPath, `\\`)
	parts := strings.Split(rest, `\`)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return "unc:" + strings.ToLower(parts[0]) + "/" + strings.ToLower(parts[1])
}
