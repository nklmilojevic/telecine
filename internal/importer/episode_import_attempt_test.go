package importer

import "testing"

func TestEpisodeImportPlanRetry(t *testing.T) {
	plan := episodeImportPlan{
		EpisodeIDs: []int64{11, 12, 13},
		Videos:     map[string][]int64{"part-one.mkv": {11}},
		Unmatched:  []string{"part-two.mkv", "part-three.mkv"},
	}
	for _, tc := range []struct {
		name      string
		videos    map[string][]int64
		wantError bool
	}{
		{name: "missing committed part and newly recognized remaining part", videos: map[string][]int64{"part-two.mkv": {12}}},
		{name: "unseen source", videos: map[string][]int64{"unseen.mkv": {12}}, wantError: true},
		{name: "outside the frozen episode set", videos: map[string][]int64{"part-two.mkv": {99}}, wantError: true},
		{name: "displaces a planned source", videos: map[string][]int64{"part-two.mkv": {11}}, wantError: true},
		{name: "two sources resolve to the same episode", videos: map[string][]int64{"part-two.mkv": {12}, "part-three.mkv": {12}}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := plan.checkRetry(tc.videos); (err != nil) != tc.wantError {
				t.Fatalf("checkRetry error = %v, want error: %t", err, tc.wantError)
			}
		})
	}
}
