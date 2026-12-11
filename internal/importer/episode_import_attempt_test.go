package importer

import "testing"

func TestEpisodeImportPlanRetry(t *testing.T) {
	plan := episodeImportPlan{
		EpisodeIDs: []int64{11, 12, 13},
		Videos:     map[string][]int64{"part-one.mkv": {11}},
		Unmatched:  []string{"part-two.mkv"},
	}
	receipts := map[string][]int64{"part-one.mkv": {11}, "part-three.mkv": {13}}
	for _, tc := range []struct {
		name      string
		videos    map[string][]int64
		wantError bool
	}{
		{name: "missing committed part and newly recognized remaining part", videos: map[string][]int64{"part-two.mkv": {12}}},
		{name: "a missing part arrives on retry", videos: map[string][]int64{"late.mkv": {12}}},
		{name: "metadata resolves a previously unknown episode", videos: map[string][]int64{"part-two.mkv": {14}}},
		{name: "reobserved commit agrees", videos: map[string][]int64{"part-three.mkv": {13}}},
		{name: "reobserved commit changes target", videos: map[string][]int64{"part-three.mkv": {12}}, wantError: true},
		{name: "displaces a planned source", videos: map[string][]int64{"part-two.mkv": {11}}, wantError: true},
		{name: "displaces a source committed since the first scan", videos: map[string][]int64{"part-two.mkv": {13}}, wantError: true},
		{name: "two sources resolve to the same episode", videos: map[string][]int64{"part-two.mkv": {12}, "late.mkv": {12}}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := plan.checkRetry(receipts, tc.videos); (err != nil) != tc.wantError {
				t.Fatalf("checkRetry error = %v, want error: %t", err, tc.wantError)
			}
		})
	}
}
