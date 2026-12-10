package decision_test

import (
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/decision"
	"github.com/nklmilojevic/telecine/internal/domain"
)

const mib = int64(1024 * 1024)

func defaultRadarrProfile(allowed ...domain.Quality) domain.QualityProfile {
	all := []domain.Quality{
		domain.QualityUnknown,
		domain.QualityCAM,
		domain.QualityTelecine,
		domain.QualityDVDSCR,
		domain.QualityRegional,
		domain.QualitySDTV,
		domain.QualityDVD,
		domain.QualityDVDR,
		domain.QualityHDTV720p,
		domain.QualityHDTV1080p,
		domain.QualityHDTV2160p,
		domain.QualityWEBDL480p,
		domain.QualityWEBDL720p,
		domain.QualityWEBDL1080p,
		domain.QualityWEBDL2160p,
		domain.QualityBluray480p,
		domain.QualityBluray576p,
		domain.QualityBluray720p,
		domain.QualityBluray1080p,
		domain.QualityBluray2160p,
		domain.QualityBRDISK,
		domain.QualityRAWHD,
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

func makeTestProfile() domain.QualityProfile {
	p := defaultRadarrProfile(
		domain.QualityWEBDL720p,
		domain.QualityBluray720p,
		domain.QualityWEBDL1080p,
		domain.QualityBluray1080p,
	)
	p.ID = 1
	p.Name = "HD-1080p"
	p.UpgradeAllowed = true
	p.Cutoff = domain.QualityBluray1080p.ID
	p.Language = domain.LanguageEnglish
	return p
}

func makeHDRFormat(id int64) domain.CustomFormat {
	return domain.CustomFormat{
		ID:   id,
		Name: "HDR",
		Specifications: []domain.CustomFormatSpecification{
			{
				Spec: domain.ReleaseTitleSpecification{
					Name:    "HDR",
					Pattern: `\bHDR(10)?\b`,
				},
			},
		},
	}
}

func makeAtmosFormat(id int64) domain.CustomFormat {
	return domain.CustomFormat{
		ID:   id,
		Name: "Atmos",
		Specifications: []domain.CustomFormatSpecification{
			{
				Spec: domain.ReleaseTitleSpecification{
					Name:    "Atmos",
					Pattern: `\bAtmos\b`,
				},
			},
		},
	}
}

func baseEvalContext(now time.Time, movie *domain.Movie, profile domain.QualityProfile) decision.EvalContext {
	ctx := decision.DefaultEvalContext()
	ctx.Now = now
	ctx.Movie = movie
	ctx.QualityProfile = profile
	ctx.DelayProfile = decision.DelayProfile{
		ID:                1,
		EnableUsenet:      true,
		EnableTorrent:     true,
		PreferredProtocol: domain.ProtocolUsenet,
	}
	return ctx
}

func TestEngineEvaluate_EndToEndUpgradeAndPrioritize(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	hdr := makeHDRFormat(1)
	atmos := makeAtmosFormat(2)

	profile := makeTestProfile()
	profile.Cutoff = domain.QualityBluray1080p.ID
	profile.CutoffFormatScore = 200
	profile.MinUpgradeFormatScore = 50
	profile.FormatItems = []domain.ProfileFormatItem{
		{FormatID: hdr.ID, FormatName: hdr.Name, Score: 100},
		{FormatID: atmos.ID, FormatName: atmos.Name, Score: 100},
	}

	released := now.AddDate(0, -3, 0)
	fileID := int64(10)
	movie := &domain.Movie{
		ID:                  42,
		TMDBID:              603,
		Title:               "The Matrix",
		Year:                1999,
		Runtime:             136,
		Monitored:           true,
		MinimumAvailability: domain.MovieStatusReleased,
		PhysicalRelease:     &released,
		OriginalLanguage:    domain.LanguageEnglish,
		QualityProfileID:    profile.ID,
		MovieFileID:         &fileID,
	}

	ctx := baseEvalContext(now, movie, profile)
	ctx.CustomFormats = []domain.CustomFormat{hdr, atmos}
	ctx.ExistingFile = &domain.MovieFile{
		ID:           fileID,
		MovieID:      movie.ID,
		Quality:      domain.NewQualityModel(domain.QualityWEBDL1080p, domain.Revision{Version: 1}),
		Languages:    []domain.Language{domain.LanguageEnglish},
		DateAdded:    now.Add(-24 * time.Hour),
		ReleaseGroup: "GROUP",
		Size:         8000 * mib,
	}

	releases := []domain.ReleaseInfo{
		{
			GUID:        "rel-lower",
			Title:       "The.Matrix.1999.720p.WEBDL.x264-GROUP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        4000 * mib,
		},
		{
			GUID:        "rel-bluray-plain",
			Title:       "The.Matrix.1999.1080p.BluRay.x264-GROUP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        10000 * mib,
		},
		{
			GUID:        "rel-bluray-hdr",
			Title:       "The.Matrix.1999.1080p.BluRay.HDR.x264-GROUP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        11000 * mib,
		},
		{
			GUID:        "rel-bluray-hdr-atmos-proper",
			Title:       "The.Matrix.1999.1080p.BluRay.PROPER.HDR.Atmos.x264-GROUP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-2 * time.Hour),
			Size:        12000 * mib,
		},
	}

	eng := decision.NewEngine()
	decisions := eng.Evaluate(releases, ctx)
	if len(decisions) != 4 {
		t.Fatalf("expected 4 decisions, got %d", len(decisions))
	}

	if decisions[0].Approved {
		t.Fatalf("expected 720p WEBDL to be rejected against existing 1080p WEBDL")
	}

	for i := 1; i < 4; i++ {
		if !decisions[i].Approved {
			t.Fatalf("expected decision[%d] (%s) to be approved, got rejections: %+v",
				i, releases[i].GUID, decisions[i].Rejections)
		}
	}
	if decisions[3].Candidate.CustomFormatScore != 200 {
		t.Fatalf("expected CF score 200 for HDR+Atmos, got %d", decisions[3].Candidate.CustomFormatScore)
	}

	ranked := decision.Prioritize(decisions, profile, ctx.DelayProfile)
	if ranked[0].Candidate.Release.GUID != "rel-bluray-hdr-atmos-proper" {
		t.Fatalf("expected PROPER HDR+Atmos first, got %s", ranked[0].Candidate.Release.GUID)
	}
	if ranked[1].Candidate.Release.GUID != "rel-bluray-hdr" {
		t.Fatalf("expected HDR second, got %s", ranked[1].Candidate.Release.GUID)
	}
	if ranked[2].Candidate.Release.GUID != "rel-bluray-plain" {
		t.Fatalf("expected plain Bluray third, got %s", ranked[2].Candidate.Release.GUID)
	}
}

func TestEngineEvaluate_UpgradeDisallowedAndCustomFormatEqualQuality(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	hdr := makeHDRFormat(1)

	profile := makeTestProfile()
	profile.UpgradeAllowed = false
	profile.Cutoff = domain.QualityBluray1080p.ID
	profile.CutoffFormatScore = 200
	profile.MinUpgradeFormatScore = 50
	profile.FormatItems = []domain.ProfileFormatItem{
		{FormatID: hdr.ID, FormatName: hdr.Name, Score: 100},
	}

	released := now.AddDate(0, -2, 0)
	fileID := int64(1)
	movie := &domain.Movie{
		ID:                  1,
		Title:               "Inception",
		Year:                2010,
		Runtime:             148,
		Monitored:           true,
		MinimumAvailability: domain.MovieStatusReleased,
		PhysicalRelease:     &released,
		OriginalLanguage:    domain.LanguageEnglish,
		MovieFileID:         &fileID,
	}

	ctx := baseEvalContext(now, movie, profile)
	ctx.CustomFormats = []domain.CustomFormat{hdr}
	ctx.ExistingFile = &domain.MovieFile{
		ID:        1,
		MovieID:   1,
		Quality:   domain.NewQualityModel(domain.QualityWEBDL1080p, domain.Revision{Version: 1}),
		DateAdded: now,
		Size:      8000 * mib,
	}

	rel := []domain.ReleaseInfo{
		{
			GUID:        "cf-upgrade",
			Title:       "Inception.2010.1080p.WEB-DL.HDR.x264-GRP",
			Protocol:    domain.ProtocolUsenet,
			PublishDate: now.Add(-time.Hour),
			Size:        9000 * mib,
		},
	}

	eng := decision.NewEngine()
	disallowed := eng.Evaluate(rel, ctx)
	if disallowed[0].Approved {
		t.Fatalf("expected CF upgrade to be rejected when UpgradeAllowed is false")
	}

	// Enable upgrades and verify equal-quality CF score delta is accepted.
	ctx.QualityProfile.UpgradeAllowed = true
	allowed := eng.Evaluate(rel, ctx)
	if !allowed[0].Approved {
		t.Fatalf("expected CF upgrade to be approved when UpgradeAllowed is true, got %+v", allowed[0].Rejections)
	}

	// Raise MinUpgradeFormatScore above CF gain (100 < 150) and verify rejection.
	ctx.QualityProfile.MinUpgradeFormatScore = 150
	belowInc := eng.Evaluate(rel, ctx)
	if belowInc[0].Approved {
		t.Fatalf("expected CF upgrade below MinUpgradeFormatScore to be rejected")
	}
}

func TestEngineEvaluate_CutoffReachedAndBlocklistAndTorrentSeeders(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	profile := makeTestProfile()
	profile.Cutoff = domain.QualityWEBDL1080p.ID

	released := now.AddDate(0, -1, 0)
	fileID := int64(2)
	movie := &domain.Movie{
		ID:                  7,
		Title:               "Dune",
		Year:                2021,
		Runtime:             155,
		Monitored:           true,
		MinimumAvailability: domain.MovieStatusReleased,
		PhysicalRelease:     &released,
		OriginalLanguage:    domain.LanguageEnglish,
		MovieFileID:         &fileID,
	}

	ctx := baseEvalContext(now, movie, profile)
	ctx.ExistingFile = &domain.MovieFile{
		ID:        2,
		MovieID:   7,
		Quality:   domain.NewQualityModel(domain.QualityWEBDL1080p, domain.Revision{Version: 1}),
		DateAdded: now,
		Size:      9000 * mib,
	}

	eng := decision.NewEngine()

	// Cutoff already met on disk -> higher quality rejected.
	resCutoff := eng.Evaluate([]domain.ReleaseInfo{{
		Title:       "Dune.2021.1080p.BluRay.x264-GRP",
		Protocol:    domain.ProtocolUsenet,
		PublishDate: now.Add(-time.Hour),
		Size:        12000 * mib,
	}}, ctx)
	if resCutoff[0].Approved {
		t.Fatalf("expected rejection when cutoff already met")
	}

	// Without existing file, test blocklist and torrent seeders.
	movie.MovieFileID = nil
	ctx.ExistingFile = nil
	ctx.Indexers = map[int64]domain.IndexerConfig{
		5: {
			ID:       5,
			Kind:     domain.IndexerKindTorznab,
			Settings: domain.TorznabSettings{MinimumSeeders: 10},
		},
	}
	ctx.Blocklist = []domain.BlocklistItem{
		{
			MovieID:         7,
			Protocol:        domain.ProtocolTorrent,
			TorrentInfoHash: "DEADBEEF",
		},
	}

	lowSeeds := 3
	okSeeds := 25
	res := eng.Evaluate([]domain.ReleaseInfo{
		{
			GUID:        "blocklisted",
			Title:       "Dune.2021.1080p.BluRay.x264-GRP",
			Protocol:    domain.ProtocolTorrent,
			IndexerID:   5,
			InfoHash:    "deadbeef",
			Seeders:     &okSeeds,
			PublishDate: now.Add(-time.Hour),
			Size:        10000 * mib,
		},
		{
			GUID:        "low-seeds",
			Title:       "Dune.2021.1080p.BluRay.x264-GRP2",
			Protocol:    domain.ProtocolTorrent,
			IndexerID:   5,
			InfoHash:    "cafe1234",
			Seeders:     &lowSeeds,
			PublishDate: now.Add(-time.Hour),
			Size:        10000 * mib,
		},
		{
			GUID:        "good-torrent",
			Title:       "Dune.2021.1080p.BluRay.x264-GRP3",
			Protocol:    domain.ProtocolTorrent,
			IndexerID:   5,
			InfoHash:    "abcd9999",
			Seeders:     &okSeeds,
			PublishDate: now.Add(-time.Hour),
			Size:        10000 * mib,
		},
	}, ctx)

	if res[0].Approved {
		t.Fatalf("expected blocklisted infohash to be rejected")
	}
	if res[1].Approved {
		t.Fatalf("expected low-seed torrent to be rejected")
	}
	if !res[2].Approved {
		t.Fatalf("expected healthy torrent to be approved, got %+v", res[2].Rejections)
	}
}

func TestEngineEvaluate_DelayProfileAndAvailabilityAndPriorityGrouping(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	profile := makeTestProfile()

	futureRelease := now.AddDate(0, 0, 10)
	movie := &domain.Movie{
		ID:                  9,
		Title:               "Blade Runner 2049",
		Year:                2017,
		Runtime:             164,
		Monitored:           true,
		MinimumAvailability: domain.MovieStatusReleased,
		PhysicalRelease:     &futureRelease,
		OriginalLanguage:    domain.LanguageEnglish,
	}

	ctx := baseEvalContext(now, movie, profile)
	ctx.DelayProfile.UsenetDelay = 360 // 6 hours
	ctx.DelayProfile.BypassIfHighestQuality = true
	zeroSpace := int64(0)
	ctx.FreeSpaceBytes = &zeroSpace

	eng := decision.NewEngine()

	// Release rejected at PriorityDefault (Availability + Delay) should NOT invoke Disk checks.
	rel := []domain.ReleaseInfo{{
		Title:       "Blade.Runner.2049.2017.1080p.WEB-DL.x264-GRP",
		Protocol:    domain.ProtocolUsenet,
		PublishDate: now.Add(-10 * time.Minute),
		Size:        10000 * mib,
	}}
	res := eng.Evaluate(rel, ctx)
	if res[0].Approved || res[0].TemporarilyRejected {
		t.Fatalf("expected permanent availability rejection + temporary delay rejection (not TemporarilyRejected overall)")
	}
	for _, r := range res[0].Rejections {
		if r.Code == decision.RejectionMinimumFreeSpace {
			t.Fatalf("disk spec should not run when PriorityDefault rejects")
		}
	}

	// Make movie available, check temporary delay rejection, then bypass via highest quality (Bluray1080p).
	past := now.AddDate(0, 0, -5)
	movie.PhysicalRelease = &past
	avail := 50000 * mib
	ctx.FreeSpaceBytes = &avail

	delayed := eng.Evaluate(rel, ctx)
	if delayed[0].Approved || !delayed[0].TemporarilyRejected {
		t.Fatalf("expected TemporarilyRejected=true for young non-highest release, got %+v", delayed[0])
	}

	bypassed := eng.Evaluate([]domain.ReleaseInfo{{
		Title:       "Blade.Runner.2049.2017.1080p.BluRay.x264-GRP",
		Protocol:    domain.ProtocolUsenet,
		PublishDate: now.Add(-10 * time.Minute),
		Size:        12000 * mib,
	}}, ctx)
	if !bypassed[0].Approved {
		t.Fatalf("expected highest allowed quality to bypass delay, got %+v", bypassed[0].Rejections)
	}
}

func TestSpecifications_HardcodeSubsSampleAndRequiredFlags(t *testing.T) {
	ctx := decision.DefaultEvalContext()
	ctx.Indexers = map[int64]domain.IndexerConfig{
		3: {
			ID:   3,
			Kind: domain.IndexerKindTorznab,
			Settings: domain.TorznabSettings{
				RequiredFlags: []domain.IndexerFlag{domain.IndexerFlagGFreeleech},
			},
		},
	}

	hcSpec := decision.HardcodeSubsSpecification{}
	if r := hcSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{Title: "Movie.2024.1080p.HC.WEBRip-GRP"},
	}, ctx); r == nil {
		t.Fatalf("expected HC release to be rejected when AllowHardcodedSubs=false")
	}

	ctx.MediaManagement.WhitelistedHardcodedSubs = []string{"generic"}
	if r := hcSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{Title: "Movie.2024.1080p.HC.WEBRip-GRP"},
	}, ctx); r != nil {
		t.Fatalf("expected whitelisted HC release to pass, got %+v", r)
	}

	sampleSpec := decision.NotSampleSpecification{}
	if r := sampleSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{Title: "Movie.2024.SAMPLE.1080p.mkv", Size: 20 * mib},
	}, ctx); r == nil {
		t.Fatalf("expected small sample release to be rejected")
	}
	if r := sampleSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{Title: "Sample.Movie.2024.1080p.mkv", Size: 2000 * mib},
	}, ctx); r != nil {
		t.Fatalf("expected full-size movie with 'Sample' in title to pass, got %+v", r)
	}

	flagSpec := decision.RequiredIndexerFlagsSpecification{}
	if r := flagSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{IndexerID: 3, IndexerFlags: domain.IndexerFlagGScene},
	}, ctx); r == nil {
		t.Fatalf("expected missing required freeleech flag to be rejected")
	}
	if r := flagSpec.IsSatisfiedBy(decision.Candidate{
		Release: domain.ReleaseInfo{IndexerID: 3, IndexerFlags: domain.IndexerFlagGFreeleech},
	}, ctx); r != nil {
		t.Fatalf("expected matching required flag to pass, got %+v", r)
	}
}

func TestProfileQualityIndex_UnlistedQualityRejectedAndRankedBelowIndexZero(t *testing.T) {
	q1080 := domain.QualityBluray1080p
	profile := domain.QualityProfile{
		ID:     10,
		Name:   "Bluray-1080p-Only",
		Cutoff: q1080.ID,
		Items: []domain.QualityProfileItem{
			{Quality: &q1080, Allowed: true},
		},
		Language: domain.LanguageAny,
	}

	if idx, grp := decision.ProfileQualityIndex(profile, q1080.ID, false); idx != 0 || grp != 0 {
		t.Fatalf("expected listed item at (0, 0), got (%d, %d)", idx, grp)
	}
	if idx, grp := decision.ProfileQualityIndex(profile, domain.QualityCAM.ID, false); idx != -1 || grp != 0 {
		t.Fatalf("expected unlisted CAM at (-1, 0), got (%d, %d)", idx, grp)
	}
	if idx, grp := decision.ProfileQualityIndex(profile, domain.QualityUnknown.ID, false); idx != -1 || grp != 0 {
		t.Fatalf("expected unlisted Unknown at (-1, 0), got (%d, %d)", idx, grp)
	}

	if cmp := decision.CompareProfileQuality(profile, domain.QualityCAM, q1080, false); cmp >= 0 {
		t.Fatalf("expected unlisted CAM to rank below index 0 quality, got %d", cmp)
	}
	if cmp := decision.CompareProfileQualityID(profile, domain.QualityUnknown.ID, q1080.ID, false); cmp >= 0 {
		t.Fatalf("expected unlisted Unknown ID to rank below index 0 quality ID, got %d", cmp)
	}

	ctx := decision.DefaultEvalContext()
	ctx.QualityProfile = profile
	spec := decision.QualityAllowedByProfileSpecification{}

	for _, unlisted := range []domain.Quality{domain.QualityCAM, domain.QualityUnknown} {
		cand := decision.Candidate{
			Parsed: domain.ParsedMovieInfo{
				Quality: domain.NewQualityModel(unlisted, domain.NewRevision()),
			},
		}
		rej := spec.IsSatisfiedBy(cand, ctx)
		if rej == nil || rej.Code != decision.RejectionQualityNotWanted {
			t.Fatalf("expected unlisted quality %s to be rejected with %s when Items[0].Allowed=true, got %+v",
				unlisted.Name, decision.RejectionQualityNotWanted, rej)
		}
	}

	listedCand := decision.Candidate{
		Parsed: domain.ParsedMovieInfo{
			Quality: domain.NewQualityModel(q1080, domain.NewRevision()),
		},
	}
	if rej := spec.IsSatisfiedBy(listedCand, ctx); rej != nil {
		t.Fatalf("expected listed quality at index 0 to be allowed, got %+v", rej)
	}

	dListed := decision.Decision{Candidate: listedCand}
	dUnlisted := decision.Decision{
		Candidate: decision.Candidate{
			Parsed: domain.ParsedMovieInfo{
				Quality: domain.NewQualityModel(domain.QualityCAM, domain.NewRevision()),
			},
		},
	}
	if cmp := decision.CompareDecisions(dListed, dUnlisted, ctx); cmp <= 0 {
		t.Fatalf("expected index 0 quality decision to prioritize above unlisted quality, got %d", cmp)
	}
}
