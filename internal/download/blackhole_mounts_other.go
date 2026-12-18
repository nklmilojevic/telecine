//go:build !linux

package download

// systemMountInfo says nothing where the system keeps no mountinfo.
func systemMountInfo() ([]byte, error) {
	return nil, nil
}
