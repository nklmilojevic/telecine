package scheduler

import (
	"testing"

	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

func TestHistoryRecordPreservesEpisodeIDs(t *testing.T) {
	for _, input := range []string{
		`{"episodeIds":"[2,3]","downloadClientId":"4"}`,
		`{"episodeIds":[2,3],"downloadClientId":"4"}`,
	} {
		got, err := historyRecordFromSQLC(sqlc.History{DataJson: input})
		if err != nil {
			t.Fatal(err)
		}
		if got.Data["episodeIds"] != "[2,3]" || got.Data["downloadClientId"] != "4" {
			t.Fatalf("history data from %s = %#v", input, got.Data)
		}
	}
}
