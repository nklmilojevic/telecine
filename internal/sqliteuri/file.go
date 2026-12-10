package sqliteuri

import (
	"net/url"
	"path/filepath"
	"strings"
)

// File formats path and query parameters as a SQLite file: URI.
// It drive-qualifies Windows paths (C:/... -> file:///C:/...), keeps an empty
// authority for UNC paths (//host/share -> file:////host/share), and preserves
// literal backslashes on Unix via filepath.ToSlash.
func File(path string, q url.Values) string {
	slashPath := filepath.ToSlash(path)
	if len(slashPath) >= 3 && slashPath[1] == ':' && slashPath[2] == '/' &&
		((slashPath[0] >= 'A' && slashPath[0] <= 'Z') || (slashPath[0] >= 'a' && slashPath[0] <= 'z')) {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		OmitHost: !strings.HasPrefix(slashPath, "/"),
		RawQuery: q.Encode(),
	}
	return u.String()
}
