package v3

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/nklmilojevic/telecine/internal/domain"
	"github.com/nklmilojevic/telecine/internal/scheduler"
)

type sseEventPayload struct {
	ID        int64                 `json:"id"`
	Type      scheduler.EventType   `json:"type"`
	Action    scheduler.EventAction `json:"action,omitempty"`
	Resource  any                   `json:"resource,omitempty"`
	Timestamp string                `json:"timestamp"`
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	var (
		ch    <-chan scheduler.Event
		unsub = func() {}
	)
	if s.eventBus != nil {
		ch, unsub = s.eventBus.Subscribe(64)
	}
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.Flush()

	ticker := time.NewTicker(s.sseKeepaliveInterval)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			_ = rc.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			payload := sseEventPayload{
				ID:        ev.ID,
				Type:      ev.Type,
				Action:    ev.Action,
				Resource:  translateEventResource(ev.Resource),
				Timestamp: formatTimeUTC(ev.Timestamp),
			}
			data, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\nid: %d\ndata: %s\n\n", ev.Type, ev.ID, data); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

func translateEventResource(res any) any {
	switch v := res.(type) {
	case domain.Command:
		return commandToResource(v)
	case *domain.Command:
		if v != nil {
			return commandToResource(*v)
		}
	case domain.MovieFile:
		return movieFileToResource(v, nil, nil, false)
	case *domain.MovieFile:
		if v != nil {
			return movieFileToResource(*v, nil, nil, false)
		}
	}
	return res
}
