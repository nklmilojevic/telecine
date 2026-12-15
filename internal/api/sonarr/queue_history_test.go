package sonarr

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"
)

func TestPostCommandLocationIncludesURLBaseAndPaginateSliceOverflowGuard(t *testing.T) {
	t.Parallel()

	// Finding #16: Location header includes normalized urlBase across prefix formats (including //media).
	for _, tc := range []struct {
		prefix   string
		reqPath  string
		wantBase string
	}{
		{prefix: "/sonarr", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "sonarr", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "sonarr/", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "/sonarr/", reqPath: "/sonarr/api/v3/command", wantBase: "/sonarr"},
		{prefix: "//media", reqPath: "/media/api/v3/command", wantBase: "/media"},
	} {
		h := newSonarrTestHarness(t, tc.prefix)
		rec := h.doRaw(t, http.MethodPost, tc.reqPath, map[string]any{
			"name": "RssSync",
		}, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("prefix=%q: POST %s status=%d body=%s", tc.prefix, tc.reqPath, rec.Code, rec.Body.String())
		}
		var cmd CommandResource
		if err := json.Unmarshal(rec.Body.Bytes(), &cmd); err != nil {
			t.Fatalf("decode cmd: %v", err)
		}
		wantLoc := fmt.Sprintf("%s/api/v3/command/%d", tc.wantBase, cmd.ID)
		if gotLoc := rec.Header().Get("Location"); gotLoc != wantLoc {
			t.Fatalf("prefix=%q: Location header = %q, want %q", tc.prefix, gotLoc, wantLoc)
		}
	}

	// Finding #17: paginateSlice handles page = math.MaxInt without integer overflow.
	res := paginateSlice([]int{1, 2, 3}, PagingParams{Page: math.MaxInt, PageSize: 20})
	if res.TotalRecords != 3 || len(res.Records) != 0 {
		t.Fatalf("paginateSlice(MaxInt) unexpected result: %+v", res)
	}
	emptyRes := paginateSlice([]int{}, PagingParams{Page: math.MaxInt, PageSize: 20})
	if emptyRes.TotalRecords != 0 || len(emptyRes.Records) != 0 {
		t.Fatalf("paginateSlice(empty, MaxInt) unexpected result: %+v", emptyRes)
	}
}
