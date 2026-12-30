package provider

import (
	"math"
	"strings"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Event names of Medialore's Silo webhook, POST /webhook/silo/<token>.
// Medialore reads them in src/integrations/webhooks/silo.py.
const (
	eventStart = "start"
	eventPause = "pause"
	eventStop  = "stop"
	// A title marked watched in Silo, outside live playback.
	eventWatched = "watched"
)

// siloEvent is one playback event in the format of Medialore's Silo
// webhook.
type siloEvent struct {
	EventID         string    `json:"event_id"`
	Event           string    `json:"event"`
	OccurredAt      string    `json:"occurred_at,omitempty"`
	Completed       bool      `json:"completed"`
	PositionSeconds float64   `json:"position_seconds,omitempty"`
	DurationSeconds float64   `json:"duration_seconds,omitempty"`
	Media           siloMedia `json:"media"`
}

type siloMedia struct {
	Type    string            `json:"type"`
	Title   string            `json:"title,omitempty"`
	Year    int32             `json:"year,omitempty"`
	IDs     map[string]string `json:"ids"`
	Series  *siloSeries       `json:"series,omitempty"`
	Season  *int32            `json:"season,omitempty"`
	Episode *int32            `json:"episode,omitempty"`
}

type siloSeries struct {
	Title string            `json:"title,omitempty"`
	IDs   map[string]string `json:"ids"`
}

// externalIDs keeps the id namespaces Medialore matches on.
func externalIDs(ids map[string]string) map[string]string {
	out := map[string]string{}
	for _, namespace := range []string{"tmdb", "imdb", "tvdb"} {
		if value := strings.TrimSpace(ids[namespace]); value != "" {
			out[namespace] = value
		}
	}
	return out
}

func finiteSeconds(value float64) float64 {
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return value
}

// buildScrobblePayload turns a Silo scrobble or mark-watched event into a
// Medialore webhook event. It returns a reason instead when Medialore could not use it.
func buildScrobblePayload(event *pluginv1.WatchSyncEvent) (*siloEvent, string) {
	media := event.GetMedia()
	if media == nil {
		return nil, "the playback event has no media"
	}
	if strings.TrimSpace(event.GetEventId()) == "" {
		return nil, "the playback event has no id"
	}

	payload := &siloEvent{
		EventID:         event.GetEventId(),
		PositionSeconds: finiteSeconds(event.GetPositionSeconds()),
		DurationSeconds: finiteSeconds(event.GetDurationSeconds()),
	}
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START:
		payload.Event = eventStart
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE:
		payload.Event = eventPause
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP:
		payload.Event = eventStop
		// Silo's completed flag is authoritative; Medialore trusts it.
		payload.Completed = event.GetCompleted()
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_MARK_WATCHED:
		payload.Event = eventWatched
		payload.Completed = true
	default:
		return nil, "Medialore accepts playback and mark-watched events only"
	}
	if occurred := event.GetOccurredAt(); occurred != nil && occurred.IsValid() {
		payload.OccurredAt = occurred.AsTime().UTC().Format(time.RFC3339)
	}

	payload.Media = siloMedia{
		Title: media.GetTitle(),
		IDs:   externalIDs(media.GetExternalIds()),
	}
	switch media.GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
		payload.Media.Type = "movie"
		payload.Media.Year = media.GetYear()
		if payload.Media.IDs["tmdb"] == "" && payload.Media.IDs["imdb"] == "" {
			return nil, "the movie has no TMDB or IMDb id"
		}
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
		payload.Media.Type = "episode"
		season, episode := media.GetSeasonNumber(), media.GetEpisodeNumber()
		payload.Media.Season = &season
		payload.Media.Episode = &episode
		payload.Media.Series = &siloSeries{
			Title: media.GetSeriesTitle(),
			IDs:   externalIDs(media.GetSeriesExternalIds()),
		}
		// Medialore matches an episode by its own TVDB or IMDb id.
		if payload.Media.IDs["tvdb"] == "" && payload.Media.IDs["imdb"] == "" {
			return nil, "the episode has no TVDB or IMDb episode id"
		}
	default:
		return nil, "Medialore scrobbles movies and episodes only"
	}
	return payload, ""
}
