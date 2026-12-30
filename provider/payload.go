package provider

import (
	"math"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// Medialore has no API of its own for scrobbling. It accepts playback events
// from media servers as webhooks, so the plugin speaks the Jellyfin webhook
// dialect (shemanaev/jellyfin-plugin-webhooks, "Default" template), which
// Medialore reads in src/integrations/webhooks/jellyfin.py.
const (
	eventPlay  = "Play"
	eventPause = "Pause"
	eventStop  = "Stop"
	// eventConnectionCheck is not a Jellyfin event. Medialore authenticates
	// the token, then ignores the unknown event and answers 200.
	eventConnectionCheck = "SiloConnectionCheck"

	ticksPerSecond = 10_000_000
	deviceName     = "Silo"
)

type jellyfinPayload struct {
	Event   string           `json:"Event"`
	Item    *jellyfinItem    `json:"Item,omitempty"`
	Series  *jellyfinSeries  `json:"Series,omitempty"`
	Session *jellyfinSession `json:"Session,omitempty"`
}

type jellyfinItem struct {
	ID                string            `json:"Id,omitempty"`
	Type              string            `json:"Type"`
	Name              string            `json:"Name,omitempty"`
	ProductionYear    int32             `json:"ProductionYear,omitempty"`
	SeriesName        string            `json:"SeriesName,omitempty"`
	ParentIndexNumber *int32            `json:"ParentIndexNumber,omitempty"`
	IndexNumber       *int32            `json:"IndexNumber,omitempty"`
	RunTimeTicks      int64             `json:"RunTimeTicks,omitempty"`
	ProviderIDs       map[string]string `json:"ProviderIds"`
	UserData          jellyfinUserData  `json:"UserData"`
}

type jellyfinUserData struct {
	Played                bool  `json:"Played"`
	PlaybackPositionTicks int64 `json:"PlaybackPositionTicks"`
}

type jellyfinSeries struct {
	Name        string            `json:"Name,omitempty"`
	ProviderIDs map[string]string `json:"ProviderIds"`
}

type jellyfinSession struct {
	DeviceName string            `json:"DeviceName"`
	Client     string            `json:"Client"`
	PlayState  jellyfinPlayState `json:"PlayState"`
}

type jellyfinPlayState struct {
	PositionTicks int64 `json:"PositionTicks"`
	IsPaused      bool  `json:"IsPaused"`
}

// providerIDs maps Silo external id namespaces to Jellyfin ProviderIds keys.
func providerIDs(ids map[string]string) map[string]string {
	out := map[string]string{}
	for namespace, key := range map[string]string{"tmdb": "Tmdb", "imdb": "Imdb", "tvdb": "Tvdb"} {
		if value := strings.TrimSpace(ids[namespace]); value != "" {
			out[key] = value
		}
	}
	return out
}

func seconds(value float64) int64 {
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0
	}
	return int64(math.Round(value * ticksPerSecond))
}

// buildScrobblePayload turns a Silo scrobble event into a Jellyfin webhook
// payload. It returns a reason instead when Medialore could not use it.
func buildScrobblePayload(event *pluginv1.WatchSyncEvent) (*jellyfinPayload, string) {
	media := event.GetMedia()
	if media == nil {
		return nil, "the playback event has no media"
	}

	payload := &jellyfinPayload{}
	switch event.GetOperation() {
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_START:
		payload.Event = eventPlay
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_PAUSE:
		payload.Event = eventPause
	case pluginv1.WatchSyncOperation_WATCH_SYNC_OPERATION_SCROBBLE_STOP:
		payload.Event = eventStop
	default:
		return nil, "Medialore accepts playback start, pause, and stop events only"
	}

	position := seconds(event.GetPositionSeconds())
	runtime := seconds(event.GetDurationSeconds())
	item := &jellyfinItem{
		ID:           media.GetMediaItemId(),
		Name:         media.GetTitle(),
		RunTimeTicks: runtime,
		ProviderIDs:  providerIDs(media.GetExternalIds()),
	}

	switch media.GetMediaType() {
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE:
		item.Type = "Movie"
		item.ProductionYear = media.GetYear()
		if item.ProviderIDs["Tmdb"] == "" && item.ProviderIDs["Imdb"] == "" {
			return nil, "the movie has no TMDB or IMDb id"
		}
	case pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE:
		item.Type = "Episode"
		item.SeriesName = media.GetSeriesTitle()
		season, episode := media.GetSeasonNumber(), media.GetEpisodeNumber()
		item.ParentIndexNumber = &season
		item.IndexNumber = &episode
		// Medialore matches an episode by its own TVDB or IMDb id.
		if item.ProviderIDs["Tvdb"] == "" && item.ProviderIDs["Imdb"] == "" {
			return nil, "the episode has no TVDB or IMDb episode id"
		}
		payload.Series = &jellyfinSeries{
			Name:        media.GetSeriesTitle(),
			ProviderIDs: providerIDs(media.GetSeriesExternalIds()),
		}
	default:
		return nil, "Medialore scrobbles movies and episodes only"
	}

	// Medialore counts a Stop as a finished watch when UserData.Played is set
	// and no resume position is left, as Jellyfin reports a played-through
	// item. Silo's completed flag is authoritative for that.
	finished := payload.Event == eventStop && event.GetCompleted()
	item.UserData.Played = finished
	if !finished {
		item.UserData.PlaybackPositionTicks = position
	}

	payload.Item = item
	payload.Session = &jellyfinSession{
		DeviceName: deviceName,
		Client:     deviceName,
		PlayState: jellyfinPlayState{
			PositionTicks: position,
			IsPaused:      payload.Event == eventPause,
		},
	}
	return payload, ""
}
