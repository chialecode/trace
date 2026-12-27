package companionclient

import (
	"context"
	"errors"
	"net/http"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

func (s *TransferStats) logFailure(ctx context.Context, area string, err error) {
	s.logTransferFailure(ctx, companionapi.MobileLogEvent{Area: area}, err)
}

func (s *TransferStats) logTransferFailure(ctx context.Context, event companionapi.MobileLogEvent, err error) {
	if err == nil || ctx.Err() == context.Canceled || KindOf(err) == KindCanceled {
		return
	}
	var ce *Error
	if errors.As(err, &ce) && ce.Status > 0 {
		event.Status = ce.Status
	}
	if event.Stage == "" {
		event.Stage = "request"
		if event.Status >= 400 {
			event.Stage = "response"
		}
	}
	event.Kind = string(KindOf(err))
	if !companionapi.ValidMobileLogEvents([]companionapi.MobileLogEvent{event}) {
		event.Kind = "other"
		if !companionapi.ValidMobileLogEvents([]companionapi.MobileLogEvent{event}) {
			return
		}
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	for i, prev := range s.events {
		prev.Unix, prev.Count = 0, 0
		if prev == event {
			s.events[i].Count = min(9999, s.events[i].Count+1)
			return
		}
	}
	if len(s.events) < companionapi.MaxMobileLogEvents {
		event.Unix, event.Count = time.Now().Unix(), 1
		s.events = append(s.events, event)
	}
}

// Only accept diagnostic codes from the protocol's fixed vocabulary.
func mediaFailureStage(h http.Header) string {
	stage := h.Get(companionapi.HeaderMediaFailure)
	if stage != "" && companionapi.ValidMobileLogStage(stage) {
		return stage
	}
	return "response"
}

func (s *TransferStats) takeEvents(limit int) []companionapi.MobileLogEvent {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	n := min(len(s.events), limit)
	events := append([]companionapi.MobileLogEvent(nil), s.events[:n]...)
	s.events = s.events[n:]
	return events
}

// UploadSessionLogs sends only bounded, typed events over the current paired connection.
func (c *Client) UploadSessionLogs(ctx context.Context, proxy *MediaProxy) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	events := []companionapi.MobileLogEvent{{Unix: time.Now().Unix(), Area: "session", Kind: "connected"}}
	var sentMedia, sentRetries int64
	for ctx.Err() == nil {
		events = append(events, proxy.stats.takeEvents(companionapi.MaxMobileLogEvents-len(events))...)
		events = append(events, c.stats.takeEvents(companionapi.MaxMobileLogEvents-len(events))...)
		api, media := c.TransferSnapshot(), proxy.TransferSnapshot()
		retries := api.RetriedRequests + media.RetriedRequests
		if len(events) > 0 || media.MediaBytes != sentMedia || retries != sentRetries {
			batch := companionapi.MobileLogBatch{Events: events, Requests: api.TotalRequests + media.TotalRequests, Retries: retries, MediaBytes: media.MediaBytes, RangeResumes: media.RangeResumes}
			sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := c.DoJSON(sendCtx, http.MethodPost, companionapi.PathMobileLogs, batch, nil)
			cancel()
			if err == nil {
				events = nil
				sentMedia = media.MediaBytes
				sentRetries = retries
			} else if KindOf(err) != KindUnreachable {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
