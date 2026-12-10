//go:build !unix && !windows

package scheduler

func scanTargetFileIdentity(_ string) string {
	return ""
}
