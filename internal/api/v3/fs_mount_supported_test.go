package v3

import "testing"

func TestNewMovieMoveMountCheckerSupported(t *testing.T) {
	t.Parallel()
	requireMovieMoveMountChecker(t, t.TempDir())
}
