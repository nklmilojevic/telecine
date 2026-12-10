//go:build !unix || linux || darwin || freebsd || dragonfly

package v3

import "testing"

const wantMovieMoveMountChecker = true

func TestNewMovieMoveMountCheckerSupported(t *testing.T) {
	t.Parallel()
	requireMovieMoveMountChecker(t, t.TempDir())
}
