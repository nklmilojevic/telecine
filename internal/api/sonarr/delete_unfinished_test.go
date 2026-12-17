package sonarr

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/config"
)

// The 202 of an unfinished delete names paths, which may hold a
// configured secret; it is redacted as error responses are.
func TestAnUnfinishedDeleteMessageIsRedacted(t *testing.T) {
	s := &Server{redactor: config.NewRedactor("tvdb-secret-value")}
	rec := httptest.NewRecorder()
	s.writeDeleteUnfinished(rec, errors.New(`removing "/tv/Show tvdb-secret-value/S01E01.mkv" waits for recovery`))
	var body struct {
		Message string `json:"message"`
	}
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Message == "" {
		t.Fatalf("response = %d %s; want 202 with a message", rec.Code, rec.Body)
	}
	if strings.Contains(body.Message, "tvdb-secret-value") {
		t.Fatalf("message %q names a configured secret", body.Message)
	}
}
