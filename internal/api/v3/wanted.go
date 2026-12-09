package v3

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/nklmilojevic/telecine/internal/customformat"
	"github.com/nklmilojevic/telecine/internal/decision"
)

func (s *Server) registerWantedRoutes() {
	s.mux.HandleFunc("GET /api/v3/wanted/missing", s.handleWantedMissing)
	s.mux.HandleFunc("GET /api/v3/wanted/cutoff", s.handleWantedCutoff)
}

func (s *Server) handleWantedMissing(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	monitored := parseBoolQuery(r, "monitored", true)

	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	now := s.nowFn().UTC()
	out := make([]MovieResource, 0)
	for _, m := range snap.movies {
		if m.Monitored != monitored {
			continue
		}
		if _, hasFile := snap.movieFiles[m.ID]; hasFile {
			continue
		}
		out = append(out, movieToResource(m, nil, nil, 0, false, now))
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "sortTitle"
	}
	sortMovieResources(out, paging.SortKey, paging.SortDirection)
	writeJSON(w, http.StatusOK, paginateSlice(out, paging))
}

func (s *Server) handleWantedCutoff(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	monitored := parseBoolQuery(r, "monitored", true)

	snap, err := s.loadLibrarySnapshot(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), s.redactor)
		return
	}

	cfEval := customformat.NewEvaluator()
	now := s.nowFn().UTC()
	out := make([]MovieResource, 0)

	for _, m := range snap.movies {
		if m.Monitored != monitored {
			continue
		}
		mf, hasFile := snap.movieFiles[m.ID]
		if !hasFile {
			continue
		}
		prof, hasProf := snap.profiles[m.QualityProfileID]
		if !hasProf {
			continue
		}

		matchedCFs, cerr := cfEval.Calculate(snap.formats, customformat.NewInputFromMovieFile(m, mf))
		if cerr != nil {
			matchedCFs = nil
		}
		if !decision.CutoffNotMet(prof, mf.Quality, matchedCFs, nil) {
			continue
		}
		cfScore := customformat.Score(prof, matchedCFs)
		mfCopy := mf
		out = append(out, movieToResource(m, &mfCopy, matchedCFs, cfScore, true, now))
	}

	paging := parsePagingParams(r)
	if paging.SortKey == "" {
		paging.SortKey = "sortTitle"
	}
	sortMovieResources(out, paging.SortKey, paging.SortDirection)
	writeJSON(w, http.StatusOK, paginateSlice(out, paging))
}

func sortMovieResources(items []MovieResource, sortKey, sortDir string) {
	desc := sortDir == "descending"
	key := strings.ToLower(strings.TrimSpace(sortKey))
	slices.SortStableFunc(items, func(a, b MovieResource) int {
		var c int
		switch key {
		case "year":
			c = cmp.Compare(a.Year, b.Year)
		case "added":
			c = strings.Compare(a.Added, b.Added)
		case "status":
			c = strings.Compare(a.Status, b.Status)
		case "releasedate":
			c = strings.Compare(derefStr(a.ReleaseDate), derefStr(b.ReleaseDate))
		case "physicalrelease":
			c = strings.Compare(derefStr(a.PhysicalRelease), derefStr(b.PhysicalRelease))
		case "digitalrelease":
			c = strings.Compare(derefStr(a.DigitalRelease), derefStr(b.DigitalRelease))
		case "incinemas":
			c = strings.Compare(derefStr(a.InCinemas), derefStr(b.InCinemas))
		default: // "sortTitle", "title", "movieMetadata.title", "movies.sortTitle"
			c = strings.Compare(strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle))
			if c == 0 {
				c = strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title))
			}
		}
		if c == 0 {
			c = cmp.Compare(a.ID, b.ID)
		}
		if desc {
			return -c
		}
		return c
	})
}
