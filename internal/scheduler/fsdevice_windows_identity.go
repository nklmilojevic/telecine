package scheduler

import "strings"

func extractWindowsVolumeIdentity(finalPath string) string {
	lower := strings.ToLower(finalPath)
	if strings.HasPrefix(lower, `\\?\volume{`) {
		if end := strings.IndexByte(lower, '}'); end > 0 {
			return lower[:end+1]
		}
	}
	return ""
}
