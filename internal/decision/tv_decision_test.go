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
