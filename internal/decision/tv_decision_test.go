package decision_test

import (
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
)

func defaultSonarrProfile(allowed ...domain.Quality) domain.QualityProfile {
	all := []domain.Quality{
		domain.QualityUnknown,
		domain.QualitySDTV,
		domain.QualityWEBDL480p,
		domain.QualityDVD,
		domain.QualityHDTV720p,
		domain.QualityHDTV1080p,
		domain.QualityHDTV2160p,
		domain.QualityRAWHD,
		domain.QualityWEBDL720p,
		domain.QualityWEBDL1080p,
		domain.QualityWEBDL2160p,
		domain.QualityBluray720p,
		domain.QualityBluray1080p,
		domain.QualityBluray2160p,
	}
	if len(allowed) == 0 {
		allowed = all
	}
	allowedSet := make(map[int]bool, len(allowed))
	for _, q := range allowed {
		allowedSet[q.ID] = true
	}
	items := make([]domain.QualityProfileItem, 0, len(all))
	for _, q := range all {
		if !allowedSet[q.ID] {
			qc := q
			items = append(items, domain.QualityProfileItem{Quality: &qc, Allowed: false})
		}
	}
	for _, q := range allowed {
		qc := q
		items = append(items, domain.QualityProfileItem{Quality: &qc, Allowed: true})
	}
	return domain.QualityProfile{
		Items:    items,
		Language: domain.LanguageAny,
	}
}

func f64Ptr(v float64) *float64 { return &v }
func i64Ptr(v int64) *int64     { return &v }

func TestEpisodeEngineEvaluateReleases_EndToEndSeasonPackAndPrioritize(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	hdr := makeHDRFormat(1)

	profile := defaultSonarrProfile(
		domain.QualityHDTV720p,
		domain.QualityWEBDL720p,
		domain.QualityWEBDL1080p,
		domain.QualityBluray1080p,
	)
	profile.ID = 1
	profile.Name = "HD-1080p"
	profile.UpgradeAllowed = true
	profile.Cutoff = domain.QualityBluray1080p.ID
	profile.CutoffFormatScore = 200
	profile.MinUpgradeFormatScore = 50
	profile.FormatItems = []domain.ProfileFormatItem{
		{FormatID: hdr.ID, FormatName: hdr.Name, Score: 100},
	}

	aired := now.Add(-10 * 24 * time.Hour)
	future := now.Add(48 * time.Hour)
	series := domain.Series{
		ID:               42,
		Title:            "Severance",
		CleanTitle:       "severance",
		Year:             2022,
		Runtime:          50,
		SeriesType:       domain.SeriesTypeStandard,
		Monitored:        true,
		QualityProfileID: profile.ID,
		OriginalLanguage: domain.LanguageEnglish,
		Seasons: []domain.Season{
			{ID: 1, SeriesID: 42, SeasonNumber: 1, Monitored: true},
			{ID: 2, SeriesID: 42, SeasonNumber: 2, Monitored: true},
		},
	}

	episodes := []domain.Episode{
		{ID: 101, SeriesID: 42, SeasonNumber: 1, EpisodeNumber: 1, Monitored: true, AirDateUTC: &aired, Runtime: 50},
		{ID: 102, SeriesID: 42, SeasonNumber: 1, EpisodeNumber: 2, Monitored: true, AirDateUTC: &aired, Runtime: 50},
		{ID: 201, SeriesID: 42, SeasonNumber: 2, EpisodeNumber: 1, Monitored: true, AirDateUTC: &aired, Runtime: 50},
		{ID: 202, SeriesID: 42, SeasonNumber: 2, EpisodeNumber: 2, Monitored: true, AirDateUTC: &future, Runtime: 50},
	}

	ctx := decision.DefaultEpisodeDecisionContext()
	ctx.Now = now
	ctx.Profile = profile
	ctx.CustomFormats = []domain.CustomFormat{hdr}
	ctx.SeriesList = []domain.Series{series}
	ctx.EpisodesBySeries = map[int64][]domain.Episode{42: episodes}
	ctx.DelayProfiles = []decision.DelayProfile{{
		ID:                1,
		EnableUsenet:      true,
		EnableTorrent:     true,
		PreferredProtocol: domain.ProtocolUsenet,
	}}
	ctx.QualityDefinitions = map[int]domain.QualityDefinition{
		domain.QualityHDTV720p.ID:    {Quality: domain.QualityHDTV720p, MinSize: 2, MaxSize: f64Ptr(100)},
		domain.QualityWEBDL720p.ID:   {Quality: domain.QualityWEBDL720p, MinSize: 2, MaxSize: f64Ptr(100)},
		domain.QualityWEBDL1080p.ID:  {Quality: domain.QualityWEBDL1080p, MinSize: 2, MaxSize: f64Ptr(100)},
		domain.QualityBluray1080p.ID: {Quality: domain.QualityBluray1080p, MinSize: 2, MaxSize: f64Ptr(150)},
	}

	releases := []domain.ReleaseInfo{
		{
			GUID:        "s01-pack-hdr",
			Title:       "Severance.S01.1080p.WEB-DL.HDR.x264-GRP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        4000 * mib,
		},
		{
			GUID:        "s01-pack-plain",
			Title:       "Severance.S01.1080p.WEB-DL.x264-GRP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        3800 * mib,
		},
		{
			GUID:        "s01e01-single",
			Title:       "Severance.S01E01.1080p.WEB-DL.HDR.x264-GRP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        2000 * mib,
		},
		{
			GUID:        "s02-pack-unaired",
			Title:       "Severance.S02.1080p.WEB-DL.x264-GRP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        4000 * mib,
		},
	}

	eng := decision.NewEpisodeEngine()
	decisions := eng.EvaluateReleases(ctx, releases)
	if len(decisions) != 4 {
		t.Fatalf("expected 4 decisions, got %d", len(decisions))
	}

	for i := 0; i < 3; i++ {
		if !decisions[i].Approved {
			t.Fatalf("expected decision[%d] (%s) approved, got %+v", i, releases[i].GUID, decisions[i].Rejections)
		}
	}
	if decisions[0].RemoteEpisode.CustomFormatScore != 100 {
		t.Fatalf("expected CF score 100 on HDR season pack, got %d", decisions[0].RemoteEpisode.CustomFormatScore)
	}
	if decisions[3].Approved {
		t.Fatalf("expected S02 pack with unaired episode to be rejected")
	}
	if decisions[3].Rejections[0].Code != decision.RejectionFullSeasonNotAired {
		t.Fatalf("expected RejectionFullSeasonNotAired, got %+v", decisions[3].Rejections)
	}

	ranked := decision.PrioritizeEpisodeDecisions(decisions[:3], profile, ctx.DelayProfiles)
	if ranked[0].RemoteEpisode.Release.GUID != "s01-pack-hdr" {
		t.Fatalf("expected s01-pack-hdr first (CF 100 + FullSeason), got %s", ranked[0].RemoteEpisode.Release.GUID)
	}
	if ranked[1].RemoteEpisode.Release.GUID != "s01e01-single" {
		t.Fatalf("expected s01e01-single second (CF 100 > plain pack CF 0), got %s", ranked[1].RemoteEpisode.Release.GUID)
	}
	if ranked[2].RemoteEpisode.Release.GUID != "s01-pack-plain" {
		t.Fatalf("expected s01-pack-plain third, got %s", ranked[2].RemoteEpisode.Release.GUID)
	}
}

func TestEpisodeEngineEvaluateAll_PriorityShortCircuitAndDeletedFile(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	profile := defaultSonarrProfile()
	profile.UpgradeAllowed = true
	profile.Cutoff = domain.QualityBluray1080p.ID
	series := &domain.Series{
		ID:        1,
		Title:     "Show",
		Path:      "/tv/Show",
		Runtime:   30,
		Monitored: true,
	}

	ctx := decision.DefaultEpisodeDecisionContext()
	ctx.Now = now
	ctx.Profile = profile
	ctx.SkipRedownload = true
	zeroSpace := int64(0)
	ctx.FreeSpaceBytes = &zeroSpace
	ctx.MissingEpisodeFileIDs = map[int64]bool{99: true}

	eng := decision.NewEpisodeEngine()

	// Unmonitored episode rejects at PriorityDefault and skips PriorityDisk (FreeSpace / DeletedFile).
	resDefaultReject := eng.EvaluateAll(ctx, []decision.RemoteEpisode{{
		Series:            series,
		ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())},
		Episodes:          []domain.Episode{{ID: 1, Monitored: false, EpisodeFileID: i64Ptr(99)}},
		EpisodeFiles:      []domain.EpisodeFile{{ID: 99, Quality: domain.NewQualityModel(domain.QualitySDTV, domain.NewRevision())}},
		Release:           domain.ReleaseInfo{Size: 500 * mib, PublishDate: now.Add(-time.Hour)},
	}})
	if resDefaultReject[0].Approved || resDefaultReject[0].TemporarilyRejected {
		t.Fatalf("expected permanent PriorityDefault rejection, got %+v", resDefaultReject[0])
	}
	for _, r := range resDefaultReject[0].Rejections {
		if r.Code == decision.RejectionMinimumFreeSpace {
			t.Fatalf("disk spec should not run after PriorityDefault rejection")
		}
	}

	// Monitored episode with ample free space but missing file on disk rejects temporarily via DeletedEpisodeFileSpecification.
	avail := 50000 * mib
	ctx.FreeSpaceBytes = &avail
	resDeleted := eng.EvaluateAll(ctx, []decision.RemoteEpisode{{
		Series:            series,
		ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())},
		Episodes:          []domain.Episode{{ID: 1, Monitored: true, EpisodeFileID: i64Ptr(99)}},
		EpisodeFiles:      []domain.EpisodeFile{{ID: 99, Quality: domain.NewQualityModel(domain.QualitySDTV, domain.NewRevision())}},
		Release:           domain.ReleaseInfo{Size: 500 * mib, PublishDate: now.Add(-time.Hour)},
	}})
	if resDeleted[0].Approved || !resDeleted[0].TemporarilyRejected {
		t.Fatalf("expected TemporarilyRejected=true for deleted file on disk, got %+v", resDeleted[0])
	}

	// Ambiguous scene mapping rejects temporarily.
	resMixed := eng.Evaluate(ctx, decision.RemoteEpisode{
		Series:             series,
		ParsedEpisodeInfo:  &domain.ParsedEpisodeInfo{Quality: domain.NewQualityModel(domain.QualityHDTV720p, domain.NewRevision())},
		Episodes:           []domain.Episode{{ID: 2, Monitored: true}},
		SceneMappingOrigin: "mixed:scene",
		Release:            domain.ReleaseInfo{Size: 500 * mib, PublishDate: now.Add(-time.Hour)},
	})
	if resMixed.Approved || !resMixed.TemporarilyRejected || resMixed.Rejections[0].Code != decision.RejectionAmbiguousNumbering {
		t.Fatalf("expected temporary RejectionAmbiguousNumbering, got %+v", resMixed)
	}
}

func TestEpisodeProfileQuality_UnlistedRejectedRankedBelowZeroAndNoGroupSizeFallback(t *testing.T) {
	q1080 := domain.QualityWEBDL1080p
	profile := domain.QualityProfile{
		ID:     20,
		Name:   "WEBDL-1080p-Group-Only",
		Cutoff: 1001,
		Items: []domain.QualityProfileItem{
			{
				ID:      1001,
				Name:    "WEB 1080p",
				Allowed: true,
				Items: []domain.QualityProfileItem{
					{Quality: &q1080, Allowed: true},
				},
			},
		},
		Language: domain.LanguageAny,
	}

	ctx := decision.DefaultEpisodeDecisionContext()
	ctx.Profile = profile
	ctx.QualityProfileItemSizes = map[int]decision.QualitySizeBounds{
		// Very tight max size on group 1001; an unlisted quality must NOT inherit these bounds.
		1001: {MinSize: 0, MaxSize: f64Ptr(1), PreferredSize: f64Ptr(1)},
	}

	spec := decision.EpisodeQualityAllowedByProfileSpecification{}
	for _, unlisted := range []domain.Quality{domain.QualityCAM, domain.QualityUnknown} {
		re := decision.RemoteEpisode{
			ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{
				Quality: domain.NewQualityModel(unlisted, domain.NewRevision()),
			},
		}
		rej := spec.IsSatisfiedBy(re, ctx)
		if rej == nil || rej.Code != decision.RejectionQualityNotWanted {
			t.Fatalf("expected unlisted episode quality %s to be rejected when Items[0].Allowed=true, got %+v",
				unlisted.Name, rej)
		}
	}

	listedRE := decision.RemoteEpisode{
		ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{
			Quality: domain.NewQualityModel(q1080, domain.NewRevision()),
		},
	}
	if rej := spec.IsSatisfiedBy(listedRE, ctx); rej != nil {
		t.Fatalf("expected listed quality in group 0 to be allowed, got %+v", rej)
	}

	dListed := decision.EpisodeDecision{RemoteEpisode: listedRE}
	dUnlisted := decision.EpisodeDecision{
		RemoteEpisode: decision.RemoteEpisode{
			ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{
				Quality: domain.NewQualityModel(domain.QualityCAM, domain.NewRevision()),
			},
		},
	}
	if cmp := decision.CompareEpisodeDecisions(dListed, dUnlisted, ctx); cmp <= 0 {
		t.Fatalf("expected listed episode quality to rank above unlisted quality, got %d", cmp)
	}

	// Verify effectiveQualityBounds does not fall back to profile.Items[0] group bounds for an unlisted quality.
	sizeSpec := decision.EpisodeMaximumSizeSpecification{}
	series := &domain.Series{ID: 1, Runtime: 60}
	unlistedSized := decision.RemoteEpisode{
		Series: series,
		Episodes: []domain.Episode{
			{ID: 1, SeasonNumber: 1, EpisodeNumber: 1, Runtime: 60},
		},
		ParsedEpisodeInfo: &domain.ParsedEpisodeInfo{
			Quality: domain.NewQualityModel(domain.QualityCAM, domain.NewRevision()),
		},
		// 200 MiB exceeds group 1001's 1 MiB/min (60 MiB) max, but is well within default CAM max bounds.
		Release: domain.ReleaseInfo{Size: 200 * mib},
	}
	if rej := sizeSpec.IsSatisfiedBy(unlistedSized, ctx); rej != nil {
		t.Fatalf("unlisted quality must not inherit group 0 size bounds, got rejection %+v", rej)
	}
}

func TestSeriesTitleMatcher(t *testing.T) {
	ser := domain.Series{
		Title:         "Attack on Titan",
		CleanTitle:    "attackontitan",
		OriginalTitle: "Shingeki no Kyojin",
		AlternateTitles: []domain.SeriesAltTitle{
			{Title: "AoT", CleanTitle: "aot"},
			{Title: "SNK"},
		},
	}
	m := decision.NewSeriesTitleMatcher(ser)
	for _, wantMatch := range []string{"attackontitan", "shingekinokyojin", "aot", "snk"} {
		if !m.MatchesCleanTitle(wantMatch) {
			t.Fatalf("expected SeriesTitleMatcher to match %q", wantMatch)
		}
	}
	for _, wantMiss := range []string{"", "other", "attack"} {
		if m.MatchesCleanTitle(wantMiss) {
			t.Fatalf("expected SeriesTitleMatcher NOT to match %q", wantMiss)
		}
	}
}

func TestMatchParsedEpisodesSeasonPacksAndRanges(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	ser := domain.Series{
		ID:                10,
		Title:             "Scene Shifted Show",
		SeriesType:        domain.SeriesTypeStandard,
		UseSceneNumbering: true,
	}
	// TVDB S02 is Scene S03; TVDB S03 is Scene S04; TVDB S01 has no scene mapping (canonical fallback).
	// TVDB S00 is a special (must not be matched when seasonNumbers is provided with SeasonNumber=0).
	eps := []domain.Episode{
		{ID: 1, SeriesID: 10, SeasonNumber: 0, EpisodeNumber: 1},
		{ID: 101, SeriesID: 10, SeasonNumber: 1, EpisodeNumber: 1},
		{ID: 102, SeriesID: 10, SeasonNumber: 1, EpisodeNumber: 2},
		{ID: 201, SeriesID: 10, SeasonNumber: 2, EpisodeNumber: 1, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: intPtr(1)},
		{ID: 202, SeriesID: 10, SeasonNumber: 2, EpisodeNumber: 2, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: intPtr(2)},
		{ID: 301, SeriesID: 10, SeasonNumber: 3, EpisodeNumber: 1, SceneSeasonNumber: intPtr(4), SceneEpisodeNumber: intPtr(1)},
		{ID: 302, SeriesID: 10, SeasonNumber: 3, EpisodeNumber: 2, SceneSeasonNumber: intPtr(4), SceneEpisodeNumber: intPtr(2)},
	}

	// Single season pack for Scene S03 must match the exact same TVDB S02 episodes as individual files S03E01/S03E02.
	packS03 := decision.MatchParsedEpisodes(ser, eps, &domain.ParsedEpisodeInfo{
		FullSeason:   true,
		SeasonNumber: 3,
	}, []int{3})
	indivS03 := decision.MatchParsedEpisodes(ser, eps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   3,
		EpisodeNumbers: []int{1, 2},
	}, []int{3})
	if len(packS03) != 2 || packS03[0].ID != 201 || packS03[1].ID != 202 {
		t.Fatalf("S03 pack got %+v, want [201, 202]", packS03)
	}
	if len(indivS03) != len(packS03) || indivS03[0].ID != packS03[0].ID || indivS03[1].ID != packS03[1].ID {
		t.Fatalf("S03 pack %+v != individual files %+v", packS03, indivS03)
	}

	// Multi-season pack S01 & S03 with parsed.SeasonNumber=0 must use seasonNumbers [1, 3]
	// (S01 via canonical fallback, S03 via scene mapping, NOT S00 specials and NOT TVDB S03).
	multiPack := decision.MatchParsedEpisodes(ser, eps, &domain.ParsedEpisodeInfo{
		FullSeason:   true,
		SeasonNumber: 0,
	}, []int{1, 3})
	wantMultiIDs := []int64{101, 102, 201, 202}
	if len(multiPack) != len(wantMultiIDs) {
		t.Fatalf("multi-season pack got %d eps (%+v), want %v", len(multiPack), multiPack, wantMultiIDs)
	}
	for i, wantID := range wantMultiIDs {
		if multiPack[i].ID != wantID {
			t.Fatalf("multiPack[%d].ID = %d, want %d", i, multiPack[i].ID, wantID)
		}
	}

	// Multi-episode range with scene precedence + canonical fallback preserves requested episode order.
	mixedEps := []domain.Episode{
		{ID: 501, SeriesID: 10, SeasonNumber: 5, EpisodeNumber: 1},
		{ID: 502, SeriesID: 10, SeasonNumber: 5, EpisodeNumber: 2},
		{ID: 503, SeriesID: 10, SeasonNumber: 4, EpisodeNumber: 9, SceneSeasonNumber: intPtr(5), SceneEpisodeNumber: intPtr(2)},
		{ID: 504, SeriesID: 10, SeasonNumber: 5, EpisodeNumber: 3},
	}
	gotRange := decision.MatchParsedEpisodes(ser, mixedEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   5,
		EpisodeNumbers: []int{3, 2, 1},
	}, []int{5})
	wantRangeIDs := []int64{504, 503, 501}
	if len(gotRange) != len(wantRangeIDs) {
		t.Fatalf("gotRange len=%d (%+v), want %v", len(gotRange), gotRange, wantRangeIDs)
	}
	for i, wantID := range wantRangeIDs {
		if gotRange[i].ID != wantID {
			t.Fatalf("gotRange[%d].ID = %d, want %d", i, gotRange[i].ID, wantID)
		}
	}

	// Partial scene mapping inside a season pack must apply canonical fallback per episode, not per season:
	// - Ep 601 (canonical S05E09 -> scene S06E01) claims scene S06E01 and wins over colliding canonical S06E01 (Ep 602).
	// - Ep 603 (canonical S06E02, unmapped) must still be included via per-episode canonical fallback.
	partialSeasonEps := []domain.Episode{
		{ID: 601, SeriesID: 10, SeasonNumber: 5, EpisodeNumber: 9, SceneSeasonNumber: intPtr(6), SceneEpisodeNumber: intPtr(1)},
		{ID: 602, SeriesID: 10, SeasonNumber: 6, EpisodeNumber: 1},
		{ID: 603, SeriesID: 10, SeasonNumber: 6, EpisodeNumber: 2},
	}
	packS06 := decision.MatchParsedEpisodes(ser, partialSeasonEps, &domain.ParsedEpisodeInfo{
		FullSeason:   true,
		SeasonNumber: 6,
	}, []int{6})
	indivS06 := decision.MatchParsedEpisodes(ser, partialSeasonEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   6,
		EpisodeNumbers: []int{1, 2},
	}, []int{6})
	wantS06IDs := []int64{601, 603}
	if len(packS06) != len(wantS06IDs) {
		t.Fatalf("partial scene S06 pack got %+v, want IDs %v", packS06, wantS06IDs)
	}
	if len(indivS06) != len(packS06) {
		t.Fatalf("indivS06 len=%d (%+v) != packS06 len=%d (%+v)", len(indivS06), indivS06, len(packS06), packS06)
	}
	for i, wantID := range wantS06IDs {
		if packS06[i].ID != wantID {
			t.Fatalf("packS06[%d].ID = %d, want %d", i, packS06[i].ID, wantID)
		}
		if indivS06[i].ID != packS06[i].ID {
			t.Fatalf("indivS06[%d].ID = %d != packS06[%d].ID = %d", i, indivS06[i].ID, i, packS06[i].ID)
		}
	}

	// An episode with only SceneSeasonNumber set (nil SceneEpisodeNumber) from a different canonical season
	// must NOT be included in a season pack, matching individual episode matching.
	incompleteSceneEps := []domain.Episode{
		{ID: 701, SeriesID: 10, SeasonNumber: 2, EpisodeNumber: 5, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: nil},
		{ID: 702, SeriesID: 10, SeasonNumber: 3, EpisodeNumber: 1},
	}
	packIncomplete := decision.MatchParsedEpisodes(ser, incompleteSceneEps, &domain.ParsedEpisodeInfo{
		FullSeason:   true,
		SeasonNumber: 3,
	}, []int{3})
	if len(packIncomplete) != 1 || packIncomplete[0].ID != 702 {
		t.Fatalf("season pack with incomplete scene mapping got %+v, want only ID 702", packIncomplete)
	}
	packIncompleteCanon := decision.MatchParsedEpisodesWithPreference(ser, incompleteSceneEps, &domain.ParsedEpisodeInfo{
		FullSeason:   true,
		SeasonNumber: 3,
	}, []int{3}, decision.PreferCanonicalNumbering)
	if len(packIncompleteCanon) != 1 || packIncompleteCanon[0].ID != 702 {
		t.Fatalf("canonical season pack with incomplete scene mapping got %+v, want only ID 702", packIncompleteCanon)
	}

	// Canonical-first multi-episode range matching resolves canonical collisions first and falls back to scene per number.
	canonRange := decision.MatchParsedEpisodesWithPreference(ser, mixedEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   5,
		EpisodeNumbers: []int{2, 1, 2},
	}, []int{5}, decision.PreferCanonicalNumbering)
	wantCanonRangeIDs := []int64{502, 501}
	if len(canonRange) != len(wantCanonRangeIDs) {
		t.Fatalf("canonRange len=%d (%+v), want %v", len(canonRange), canonRange, wantCanonRangeIDs)
	}
	for i, wantID := range wantCanonRangeIDs {
		if canonRange[i].ID != wantID {
			t.Fatalf("canonRange[%d].ID = %d, want %d", i, canonRange[i].ID, wantID)
		}
	}

	// Canonical-first absolute range matching for anime series.
	animeSer := domain.Series{
		ID:                11,
		Title:             "Anime Range Show",
		SeriesType:        domain.SeriesTypeAnime,
		UseSceneNumbering: true,
	}
	animeEps := []domain.Episode{
		{ID: 701, SeriesID: 11, SeasonNumber: 1, EpisodeNumber: 1, AbsoluteEpisodeNumber: intPtr(10)},
		{ID: 702, SeriesID: 11, SeasonNumber: 1, EpisodeNumber: 2, AbsoluteEpisodeNumber: intPtr(11), SceneAbsoluteEpisodeNumber: intPtr(10)},
		{ID: 703, SeriesID: 11, SeasonNumber: 1, EpisodeNumber: 3, AbsoluteEpisodeNumber: intPtr(12), SceneAbsoluteEpisodeNumber: intPtr(20)},
	}
	gotCanonAbs := decision.MatchParsedEpisodesWithPreference(animeSer, animeEps, &domain.ParsedEpisodeInfo{
		IsAbsoluteNumbering:    true,
		AbsoluteEpisodeNumbers: []int{10, 20},
	}, nil, decision.PreferCanonicalNumbering)
	wantCanonAbsIDs := []int64{701, 703}
	if len(gotCanonAbs) != len(wantCanonAbsIDs) {
		t.Fatalf("gotCanonAbs len=%d (%+v), want %v", len(gotCanonAbs), gotCanonAbs, wantCanonAbsIDs)
	}
	for i, wantID := range wantCanonAbsIDs {
		if gotCanonAbs[i].ID != wantID {
			t.Fatalf("gotCanonAbs[%d].ID = %d, want %d", i, gotCanonAbs[i].ID, wantID)
		}
	}
}

func TestMatchParsedEpisodesPrefersSceneNumberOverCanonicalCollision(t *testing.T) {
	t.Parallel()

	intPtr := func(v int) *int { return &v }

	// Seasonal collision: canonical S02E01 has scene S03E05; another episode is canonical S03E05.
	ser := domain.Series{
		ID:                1,
		Title:             "Collision Show",
		SeriesType:        domain.SeriesTypeStandard,
		UseSceneNumbering: true,
	}
	seasonalEps := []domain.Episode{
		{ID: 10, SeriesID: 1, SeasonNumber: 2, EpisodeNumber: 1, SceneSeasonNumber: intPtr(3), SceneEpisodeNumber: intPtr(5)},
		{ID: 20, SeriesID: 1, SeasonNumber: 3, EpisodeNumber: 5},
		{ID: 30, SeriesID: 1, SeasonNumber: 3, EpisodeNumber: 6},
	}
	gotSeasonal := decision.MatchParsedEpisodes(ser, seasonalEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   3,
		EpisodeNumbers: []int{5},
	}, []int{3})
	if len(gotSeasonal) != 1 || gotSeasonal[0].ID != 10 {
		t.Fatalf("seasonal scene collision: got %+v, want only episode ID 10", gotSeasonal)
	}
	// Multi-episode: 5 resolves via scene (ID 10), 6 falls back to canonical (ID 30).
	gotMulti := decision.MatchParsedEpisodes(ser, seasonalEps, &domain.ParsedEpisodeInfo{
		SeasonNumber:   3,
		EpisodeNumbers: []int{5, 6},
	}, []int{3})
	if len(gotMulti) != 2 || gotMulti[0].ID != 10 || gotMulti[1].ID != 30 {
		t.Fatalf("seasonal mixed scene+canonical: got %+v, want IDs [10, 30]", gotMulti)
	}

	// Absolute collision: canonical abs 10 has scene abs 15; another episode is canonical abs 15.
	animeSer := domain.Series{
		ID:                2,
		Title:             "Collision Anime",
		SeriesType:        domain.SeriesTypeAnime,
		UseSceneNumbering: true,
	}
	absEps := []domain.Episode{
		{ID: 100, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 10, AbsoluteEpisodeNumber: intPtr(10), SceneAbsoluteEpisodeNumber: intPtr(15)},
		{ID: 200, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 15, AbsoluteEpisodeNumber: intPtr(15)},
		{ID: 300, SeriesID: 2, SeasonNumber: 1, EpisodeNumber: 16, AbsoluteEpisodeNumber: intPtr(16)},
	}
	gotAbs := decision.MatchParsedEpisodes(animeSer, absEps, &domain.ParsedEpisodeInfo{
		IsAbsoluteNumbering:    true,
		AbsoluteEpisodeNumbers: []int{15},
	}, nil)
	if len(gotAbs) != 1 || gotAbs[0].ID != 100 {
		t.Fatalf("absolute scene collision: got %+v, want only episode ID 100", gotAbs)
	}
	gotAbsMulti := decision.MatchParsedEpisodes(animeSer, absEps, &domain.ParsedEpisodeInfo{
		IsAbsoluteNumbering:    true,
		AbsoluteEpisodeNumbers: []int{15, 16},
	}, nil)
	if len(gotAbsMulti) != 2 || gotAbsMulti[0].ID != 100 || gotAbsMulti[1].ID != 300 {
		t.Fatalf("absolute mixed scene+canonical: got %+v, want IDs [100, 300]", gotAbsMulti)
	}
}
