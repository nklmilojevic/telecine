package store_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/store/sqlc"
)

// One read gives the newest page of commands and every queued or running
// one, however old, newest first: a command cannot fall between a read of
// the page and a read of the active ones.
func TestListRecentAndActiveCommandsReadsThePageAndTheActiveOnesTogether(t *testing.T) {
	ctx := context.Background()
	s, _ := openTestStore(t)
	for i, status := range []domain.CommandStatus{
		domain.CommandStatusStarted, domain.CommandStatusCompleted, domain.CommandStatusQueued,
		domain.CommandStatusCompleted, domain.CommandStatusCompleted, domain.CommandStatusQueued,
	} {
		if _, err := s.WriteQueries().CreateCommand(ctx, sqlc.CreateCommandParams{
			Name:             "Cmd",
			BodyJson:         "{}",
			Status:           string(status),
			TriggerSource:    string(domain.CommandTriggerManual),
			DeduplicationKey: fmt.Sprintf("cmd-%d", i),
			QueuedAt:         "2026-12-18T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.ReadQueries().ListRecentAndActiveCommands(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got []int64
	for _, r := range rows {
		got = append(got, r.ID)
	}
	if want := []int64{6, 5, 3, 1}; !slices.Equal(got, want) {
		t.Fatalf("commands = %v, want the newest two and the older active ones %v", got, want)
	}
}
