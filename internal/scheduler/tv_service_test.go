package scheduler

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/importer"
)

func TestValidateTVImportFreeSpaceUsesImporterDestination(t *testing.T) {
	seriesDir := t.TempDir()
	seasonDir := filepath.Join(seriesDir, "Season 01")
	if err := os.Mkdir(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	series := domain.Series{ID: 1, Path: seriesDir, SeasonFolder: false}
	assessment := importer.EpisodeCandidateAssessment{
		SourcePath:      filepath.Join(t.TempDir(), "Example.S01E01.mkv"),
		DestinationPath: filepath.Join(seasonDir, "Example - S01E01.mkv"),
		Episodes:        []domain.Episode{{ID: 1, SeasonNumber: 1, EpisodeNumber: 1}},
		EpisodeFile:     domain.EpisodeFile{Size: 10},
	}
	var probed []string
	svc := &Service{freeSpaceProvider: func(path string) (int64, error) {
		probed = append(probed, path)
		return 9, nil
	}}
	validate := func(c importer.EpisodeCandidateAssessment) error {
		return svc.validateTVImportFreeSpace(series, seriesDir, tvMediaManagementSettings{}, importer.TransferModeCopy, domain.ProtocolTorrent, false, []importer.EpisodeCandidateAssessment{c}, nil)
	}
	if err := validate(assessment); !errors.Is(err, ErrInsufficientDiskSpace) || len(probed) != 1 || probed[0] != seasonDir {
		t.Fatalf("probed %v, error %v; want insufficient space at %q", probed, err, seasonDir)
	}
	probed = nil
	assessment.DestinationNoOp = true
	if err := validate(assessment); err != nil || len(probed) != 0 {
		t.Fatalf("importer no-op probed %v, error %v; want no disk check", probed, err)
	}
}

func TestGrabbedEpisodeIDsFromHistoryUsesPackRowsForMatchingSeries(t *testing.T) {
	seriesID, otherSeriesID := int64(1), int64(2)
	first, second, third, unrelated := int64(11), int64(12), int64(13), int64(21)
	key := downloadCompletionKey{mediaType: domain.MediaTypeSeries, mediaID: seriesID}
	grabbed := domain.HistoryEvent{EventType: domain.HistoryEventGrabbed}
	pack := grabbed
	pack.Data = map[string]string{"episodeIds": "[11,12,13]"}
	history := []historyRecord{
		{HistoryEvent: grabbed, SeriesID: &seriesID, EpisodeID: &second},
		{HistoryEvent: grabbed, SeriesID: &seriesID, EpisodeID: &third},
		{HistoryEvent: grabbed, SeriesID: &otherSeriesID, EpisodeID: &unrelated},
		{HistoryEvent: pack, SeriesID: &seriesID, EpisodeID: &first},
	}
	for _, tc := range []struct {
		name    string
		records []historyRecord
		want    []int64
	}{
		{"pack rows", history, []int64{first, second, third}},
		{"individual rows only", history[:3], []int64{second, third}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := grabbedEpisodeIDsFromHistory(key, tc.records)
			if len(ids) != len(tc.want) {
				t.Fatalf("approved episodes = %v, want %v", ids, tc.want)
			}
			for _, id := range tc.want {
				if _, ok := ids[id]; !ok {
					t.Fatalf("missing approved episode %d in %v", id, ids)
				}
			}
		})
	}
}

func TestCompletedTVUpgradeChecksUnapprovedEpisodeInMultiEpisodeFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	series := domain.Series{ID: 1, Title: "Example", Path: dir, QualityProfileID: 1}
	existingID := int64(42)
	approved := domain.Episode{ID: 1, SeasonNumber: 1, EpisodeNumber: 1}
	unapproved := domain.Episode{ID: 2, SeasonNumber: 1, EpisodeNumber: 2, EpisodeFileID: &existingID}
	existing := domain.EpisodeFile{ID: existingID, Quality: domain.QualityModel{Quality: domain.QualityBluray1080p}}
	candidate := importer.EpisodeCandidateAssessment{
		SourcePath:  filepath.Join(t.TempDir(), "Example.S01E01E02.mkv"),
		Episodes:    []domain.Episode{unapproved},
		EpisodeFile: domain.EpisodeFile{Quality: domain.QualityModel{Quality: domain.QualityWEBDL720p}},
	}
	existing.Path = filepath.Join(dir, "Example - S01E02.mkv")
	candidate.ExistingFiles = []domain.EpisodeFile{existing}
	grabbed := map[int64]struct{}{approved.ID: {}}
	candidate.DestinationPath = existing.Path
	candidate.DestinationNoOp = true
	if got := unapprovedGrabCandidates([]importer.EpisodeCandidateAssessment{candidate}, grabbed); len(got) != 0 {
		t.Fatal("a candidate the importer will not transfer does not need upgrade validation")
	}
	candidate.Episodes = []domain.Episode{approved, unapproved}
	candidate.DestinationPath = filepath.Join(dir, "Example - S01E01-E02.mkv")
	candidate.DestinationNoOp = false
	toValidate := unapprovedGrabCandidates([]importer.EpisodeCandidateAssessment{candidate}, grabbed)
	if len(toValidate) != 1 || len(toValidate[0].Episodes) != 1 || toValidate[0].Episodes[0].ID != unapproved.ID {
		t.Fatalf("upgrade candidates = %+v, want unapproved episode %d", toValidate, unapproved.ID)
	}
	state := tvDecisionState{profiles: map[int64]domain.QualityProfile{1: {
		UpgradeAllowed: true,
		Items: []domain.QualityProfileItem{
			{Quality: &domain.QualityWEBDL720p, Allowed: true},
			{Quality: &domain.QualityBluray1080p, Allowed: true},
		},
	}}}
	var rejected *tvUpgradeRejectedError
	if err := (&Service{}).validateCompletedTVUpgradeCandidates(series, state, "Example.S01E01E02", tvMediaManagementSettings{}, toValidate); !errors.As(err, &rejected) {
		t.Fatalf("completed TV upgrade error = %v, want rejection of the downgrade", err)
	}
}
