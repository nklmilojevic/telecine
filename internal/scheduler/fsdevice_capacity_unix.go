//go:build unix && !linux && !darwin && !ios

package scheduler

func defaultSameStorageDevice(srcPath, dstPath string) (bool, error) {
	return defaultSameFilesystem(srcPath, dstPath)
}
