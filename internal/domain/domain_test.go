package domain_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
)

func TestQualityRegistryAndDefinitions(t *testing.T) {
	all := domain.AllQualities()
	if len(all) != 30 {
		t.Fatalf("expected 30 canonical qualities, got %d", len(all))
	}

	// Mutating returned slice must not affect registry.
	all[0].Name = "Tampered"
	if q, ok := domain.QualityByID(0); !ok || q.Name != "Unknown" {
		t.Fatalf("registry mutated via AllQualities(): %+v, ok=%v", q, ok)
	}

	// IDs 11 and 13 are unused in Radarr Quality.cs.
	for _, unused := range []int{11, 13, 99, -1} {
		if _, ok := domain.QualityByID(unused); ok {
			t.Fatalf("expected quality ID %d to be absent", unused)
		}
	}

	cases := []struct {
		id         int
		name       string
		source     domain.QualitySource
		resolution int
		modifier   domain.QualityModifier
	}{
		{0, "Unknown", domain.QualitySourceUnknown, 0, domain.QualityModifierNone},
		{3, "WEBDL-1080p", domain.QualitySourceWEBDL, 1080, domain.QualityModifierNone},
		{7, "Bluray-1080p", domain.QualitySourceBluray, 1080, domain.QualityModifierNone},
		{10, "Raw-HD", domain.QualitySourceTV, 1080, domain.QualityModifierRawHD},
		{19, "Bluray-2160p", domain.QualitySourceBluray, 2160, domain.QualityModifierNone},
		{22, "BR-DISK", domain.QualitySourceBluray, 1080, domain.QualityModifierBRDisk},
		{23, "DVD-R", domain.QualitySourceDVD, 480, domain.QualityModifierRemux},
		{24, "WORKPRINT", domain.QualitySourceWorkprint, 0, domain.QualityModifierNone},
		{28, "DVDSCR", domain.QualitySourceDVD, 480, domain.QualityModifierScreener},
		{29, "REGIONAL", domain.QualitySourceDVD, 480, domain.QualityModifierRegional},
		{30, "Remux-1080p", domain.QualitySourceBluray, 1080, domain.QualityModifierRemux},
		{31, "Remux-2160p", domain.QualitySourceBluray, 2160, domain.QualityModifierRemux},
	}

	for _, tc := range cases {
		q, ok := domain.QualityByID(tc.id)
		if !ok {
			t.Fatalf("missing quality id %d", tc.id)
		}
		if q.Name != tc.name || q.Source != tc.source || q.Resolution != tc.resolution || q.Modifier != tc.modifier {
			t.Fatalf("quality %d mismatch: got %+v, want %+v", tc.id, q, tc)
		}
		found, ok := domain.FindQuality(tc.source, tc.resolution, tc.modifier)
		if !ok || found.ID != tc.id {
			t.Fatalf("FindQuality(%s, %d, %s) got (%+v, %v), want id %d", tc.source, tc.resolution, tc.modifier, found, ok, tc.id)
		}
	}

	defs := domain.DefaultQualityDefinitions()
	if len(defs) != 30 {
		t.Fatalf("expected 30 default quality definitions, got %d", len(defs))
	}
	for _, d := range defs {
		if d.Quality.ID == domain.QualityRemux2160p.ID && d.MaxSize != nil {
			t.Fatalf("expected Remux-2160p MaxSize nil (unlimited), got %v", *d.MaxSize)
		}
		if d.Quality.ID == domain.QualityWEBDL1080p.ID && (d.MaxSize == nil || *d.MaxSize != 100) {
			t.Fatalf("expected WEBDL-1080p MaxSize 100, got %v", d.MaxSize)
		}
	}
}

func TestRevisionComparison(t *testing.T) {
	v1 := domain.Revision{Version: 1}
	v2 := domain.Revision{Version: 2, IsRepack: true}
	v1Real1 := domain.Revision{Version: 1, Real: 1}

	if v2.Compare(v1) <= 0 {
		t.Fatalf("expected v2 > v1")
	}
	if v1Real1.Compare(v2) <= 0 {
		t.Fatalf("expected REAL v1 > v2")
	}
	if v1.Compare(domain.NewRevision()) != 0 {
		t.Fatalf("expected v1 == NewRevision()")
	}
}

func TestLanguageRegistry(t *testing.T) {
	all := domain.AllLanguages()
	if len(all) != 61 {
		t.Fatalf("expected 61 canonical languages (-2, -1, 0..58), got %d", len(all))
	}

	all[0].Name = "Corrupted"
	if l, ok := domain.LanguageByID(0); !ok || l.Name != "Unknown" {
		t.Fatalf("language registry mutated: %+v", l)
	}

	if orig, ok := domain.LanguageByID(-2); !ok || orig != domain.LanguageOriginal {
		t.Fatalf("expected Original language for -2, got %+v, ok=%v", orig, ok)
	}
	if anyLang, ok := domain.LanguageByID(-1); !ok || anyLang != domain.LanguageAny {
		t.Fatalf("expected Any language for -1, got %+v, ok=%v", anyLang, ok)
	}
	if irish, ok := domain.LanguageByID(58); !ok || irish.Name != "Irish" || irish.ISO6391 != "ga" {
		t.Fatalf("expected Irish for 58, got %+v, ok=%v", irish, ok)
	}
	if ptbr, ok := domain.LanguageByName("  portuguese (brazil) "); !ok || ptbr.ID != 30 {
		t.Fatalf("LanguageByName failed for Portuguese (Brazil): %+v, ok=%v", ptbr, ok)
	}
	if en, ok := domain.LanguageByISO6391("EN"); !ok || en.ID != 1 {
		t.Fatalf("LanguageByISO6391 failed for EN: %+v, ok=%v", en, ok)
	}
}

func TestCustomFormatSpecificationsRoundTrip(t *testing.T) {
	cf := domain.CustomFormat{
		ID:                              42,
		Name:                            "HDR Remux Original",
		IncludeCustomFormatWhenRenaming: true,
		Specifications: []domain.CustomFormatSpecification{
			{Spec: domain.ReleaseTitleSpecification{Name: "DV", Required: true, Pattern: `\b(DV|Dolby\.?Vision)\b`}},
			{Spec: domain.ReleaseGroupSpecification{Name: "Framestor", Pattern: `^FraMeSToR$`}},
			{Spec: domain.EditionSpecification{Name: "IMAX", Pattern: `IMAX`}},
			{Spec: domain.SourceSpecification{Name: "Bluray", Source: domain.QualitySourceBluray}},
			{Spec: domain.ResolutionSpecification{Name: "2160p", Resolution: 2160}},
			{Spec: domain.QualityModifierSpecification{Name: "Remux", Modifier: domain.QualityModifierRemux}},
			{Spec: domain.NewOriginalLanguageSpecification("OrigLang", false, false, true)},
			{Spec: domain.IndexerFlagSpecification{Name: "Internal", Flag: domain.IndexerFlagGInternal}},
			{Spec: domain.SizeSpecification{Name: "Large", Min: 10.5, Max: 120.0}},
			{Spec: domain.YearSpecification{Name: "Modern", Min: 2015, Max: 2026}},
		},
	}

	for i, s := range cf.Specifications {
		if err := s.Spec.Validate(); err != nil {
			t.Fatalf("spec %d (%s) failed validation: %v", i, s.Spec.SpecType(), err)
		}
	}

	encoded, err := json.Marshal(cf)
	if err != nil {
		t.Fatalf("marshal CustomFormat: %v", err)
	}

	var decoded domain.CustomFormat
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal CustomFormat: %v", err)
	}

	if decoded.ID != cf.ID || decoded.Name != cf.Name || len(decoded.Specifications) != len(cf.Specifications) {
		t.Fatalf("decoded CustomFormat mismatch: %+v", decoded)
	}

	langSpec, ok := decoded.Specifications[6].Spec.(domain.LanguageSpecification)
	if !ok || !langSpec.IsOriginalLanguage() || !langSpec.Required {
		t.Fatalf("expected LanguageSpecification with OriginalLanguage, got %#v", decoded.Specifications[6].Spec)
	}

	// Invalid specification cases.
	invalidSpecs := []domain.CustomFormatSpec{
		domain.ReleaseTitleSpecification{Name: "Empty"},
		domain.SourceSpecification{Name: "Bad", Source: "vhs"},
		domain.ResolutionSpecification{Name: "Bad", Resolution: 999},
		domain.QualityModifierSpecification{Name: "Bad", Modifier: "invalid"},
		domain.LanguageSpecification{Name: "Bad", LanguageID: 9999},
		domain.IndexerFlagSpecification{Name: "Zero", Flag: 0},
		domain.SizeSpecification{Name: "Bad", Min: 10, Max: 5},
		domain.YearSpecification{Name: "Bad", Min: 2020, Max: 2010},
	}
	for _, spec := range invalidSpecs {
		if err := spec.Validate(); err == nil {
			t.Fatalf("expected validation error for %T", spec)
		}
	}

	// Unknown implementation fails JSON decode.
	var badSpec domain.CustomFormatSpecification
	if err := json.Unmarshal([]byte(`{"implementation":"BogusSpec"}`), &badSpec); err == nil {
		t.Fatalf("expected error for unknown implementation")
	}
}

func TestQualitySourceValidRejectsSonarrRawVariants(t *testing.T) {
	// Radarr/canonical source validation must reject Sonarr-only raw source variants.
	for _, src := range []domain.QualitySource{domain.QualitySourceTVRaw, domain.QualitySourceBlurayRaw} {
		if src.Valid() {
			t.Fatalf("expected QualitySource(%q).Valid() == false", src)
		}
		if !src.ValidForCustomFormat() {
			t.Fatalf("expected QualitySource(%q).ValidForCustomFormat() == true", src)
		}
		spec := domain.SourceSpecification{Name: "Raw", Source: src}
		if err := spec.Validate(); err != nil {
			t.Fatalf("expected SourceSpecification(%q).Validate() to succeed, got %v", src, err)
		}
	}
	if domain.QualitySource("bogus").ValidForCustomFormat() {
		t.Fatalf("expected unknown source ValidForCustomFormat() == false")
	}
}

func TestProviderConfigsAndSettingsRoundTrip(t *testing.T) {
	idxCfg := domain.IndexerConfig{
		ID:       1,
		Kind:     domain.IndexerKindTorznab,
		Name:     "Prowlarr",
		Enabled:  true,
		Priority: 25,
		Settings: domain.TorznabSettings{
			BaseURL:        "http://prowlarr:9696/1/",
			APIPath:        "/api",
			APIKey:         "secret",
			Categories:     []int{2000, 2040},
			MinimumSeeders: 5,
		},
	}
	if err := idxCfg.Validate(); err != nil {
		t.Fatalf("valid indexer config failed: %v", err)
	}

	raw, err := json.Marshal(idxCfg.Settings)
	if err != nil {
		t.Fatalf("marshal indexer settings: %v", err)
	}
	decIdx, err := domain.UnmarshalIndexerSettings(idxCfg.Kind, raw)
	if err != nil {
		t.Fatalf("unmarshal indexer settings: %v", err)
	}
	got, ok := decIdx.(domain.TorznabSettings)
	if !ok || got.MinimumSeeders != 5 {
		t.Fatalf("expected TorznabSettings MinimumSeeders 5, got %#v (ok=%v)", decIdx, ok)
	}

	// Mismatched kind/settings must fail.
	badIdx := idxCfg
	badIdx.Kind = domain.IndexerKindNewznab
	if err := badIdx.Validate(); err == nil {
		t.Fatalf("expected error for mismatched indexer kind/settings")
	}

	dcCfg := domain.DownloadClientConfig{
		ID:       2,
		Kind:     domain.DownloadClientKindQBittorrent,
		Name:     "qBit",
		Enabled:  true,
		Priority: 1,
		Settings: domain.QBittorrentSettings{Host: "localhost", Port: 8080, Category: "movies"},
	}
	if err := dcCfg.Validate(); err != nil {
		t.Fatalf("valid download client config failed: %v", err)
	}

	notifCfg := domain.NotificationConfig{
		ID:      3,
		Kind:    domain.NotificationKindDiscord,
		Name:    "Discord",
		Enabled: true,
		Settings: domain.DiscordSettings{
			WebhookURL: "https://discord.com/api/webhooks/1/abc",
		},
	}
	if err := notifCfg.Validate(); err != nil {
		t.Fatalf("valid notification config failed: %v", err)
	}

	ilCfg := domain.ImportListConfig{
		ID:                  4,
		Kind:                domain.ImportListKindTMDB,
		Name:                "TMDB Popular",
		Enabled:             true,
		QualityProfileID:    1,
		RootFolderPath:      "/movies",
		MinimumAvailability: domain.MovieStatusReleased,
		Settings: domain.TMDBImportListSettings{
			Source: "popular",
		},
	}
	if err := ilCfg.Validate(); err != nil {
		t.Fatalf("valid import list config failed: %v", err)
	}
}

func TestTrackedDownloadStateMachine(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	td := domain.NewTrackedDownload("dl-1", 1, "Movie.2025.1080p", domain.ProtocolTorrent, now)

	// Cannot jump directly from queued to imported.
	if err := td.Transition(domain.TrackedDownloadStateImported); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("expected ErrInvalidStateTransition for queued -> imported, got %v", err)
	}

	steps := []domain.TrackedDownloadState{
		domain.TrackedDownloadStateDownloading,
		domain.TrackedDownloadStateImportBlocked,
		domain.TrackedDownloadStateImportPending,
		domain.TrackedDownloadStateImporting,
		domain.TrackedDownloadStateImported,
	}
	for _, next := range steps {
		if err := td.Transition(next); err != nil {
			t.Fatalf("unexpected error transitioning to %s: %v", next, err)
		}
	}
	if !td.State.IsTerminal() {
		t.Fatalf("expected imported to be terminal")
	}
	if err := td.Transition(domain.TrackedDownloadStateFailed); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("expected terminal imported -> failed to be rejected, got %v", err)
	}

	// Failure path sets error status.
	td2 := domain.NewTrackedDownload("dl-2", 1, "Bad.Release", domain.ProtocolUsenet, now)
	if err := td2.Transition(domain.TrackedDownloadStateFailed); err != nil {
		t.Fatalf("queued -> failed failed: %v", err)
	}
	if td2.Status != domain.TrackedDownloadStatusError {
		t.Fatalf("expected error status on failed, got %s", td2.Status)
	}
}

func TestCommandStateMachine(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cmd := domain.NewCommand("RssSync", "{}", "rss-sync", domain.CommandTriggerScheduled, 1, now)

	if err := cmd.Complete(now, "done"); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("expected queued -> completed to fail, got %v", err)
	}
	if err := cmd.Start(now.Add(time.Second)); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if cmd.StartedAt == nil {
		t.Fatalf("expected StartedAt to be populated")
	}
	if err := cmd.Complete(now.Add(2*time.Second), "synced 12 releases"); err != nil {
		t.Fatalf("Complete failed: %v", err)
	}
	if cmd.EndedAt == nil || !cmd.Status.IsTerminal() {
		t.Fatalf("expected EndedAt and terminal status, got %+v", cmd)
	}
	if err := cmd.Abort(now.Add(3*time.Second), "too late"); !errors.Is(err, domain.ErrInvalidStateTransition) {
		t.Fatalf("expected completed -> aborted to fail, got %v", err)
	}

	// Abort from queued is valid.
	cmd2 := domain.NewCommand("MoviesSearch", "{}", "movies-search", domain.CommandTriggerManual, 0, now)
	if err := cmd2.Abort(now.Add(time.Second), "cancelled"); err != nil {
		t.Fatalf("queued -> aborted failed: %v", err)
	}
	if cmd2.Status != domain.CommandStatusAborted || cmd2.Message != "cancelled" {
		t.Fatalf("unexpected aborted command state: %+v", cmd2)
	}
}
