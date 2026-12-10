//go:build !windows

package scheduler

func symlinkPrivilegeNotHeld(error) bool { return false }
