package sqliteuri

import (
	"net/url"
	"path/filepath"
	"strings"
)

// File formats path and query parameters as a SQLite file: URI.
// It keeps an empty authority for paths with a leading double slash
// (//host/share -> file:////host/share) and preserves literal backslashes.
func File(path string, q url.Values) string {
	slashPath := filepath.ToSlash(path)
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		OmitHost: !strings.HasPrefix(slashPath, "/"),
		RawQuery: q.Encode(),
	}
	return u.String()
}
