package main

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestManifestAdvertisesWhatTheProviderDoes(t *testing.T) {
	t.Parallel()
	parsed, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	capabilities := parsed.GetCapabilities()
	if len(capabilities) != 1 || capabilities[0].GetId() != "medialore" {
		t.Fatalf("capabilities = %v", capabilities)
	}
	schemas := capabilities[0].GetConfigSchema()
	if len(schemas) != 1 || schemas[0].GetKey() != "medialore" || !schemas[0].GetRequired() {
		t.Fatalf("connection config schemas = %v", schemas)
	}
	d := capabilities[0].GetWatchSyncProvider()
	if !d.GetScrobblePlayback() {
		t.Fatal("scrobble_playback is off")
	}
	if !d.GetImportWatched() || !d.GetImportProgress() || !d.GetExportWatched() {
		t.Fatalf("manifest does not advertise watched import, progress import and watched export: %v", d)
	}
	// The provider sends no "unwatched" and syncs no favorites, watchlist,
	// ratings or dropped shows.
	if d.GetExportUnwatched() || d.GetImportRatings() || d.GetExportRatings() || d.GetImportWatchlist() ||
		d.GetExportWatchlist() || d.GetImportFavorites() || d.GetExportFavorites() || d.GetSyncDropped() {
		t.Fatalf("manifest advertises state the provider does not sync: %v", d)
	}
	media := map[pluginv1.WatchSyncMediaType]bool{}
	for _, mediaType := range d.GetSupportedMediaTypes() {
		media[mediaType] = true
	}
	if len(media) != 2 || !media[pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE] ||
		!media[pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_EPISODE] {
		t.Fatalf("supported media types = %v", d.GetSupportedMediaTypes())
	}
}

func TestManifestPresentationPointsAtThisRepo(t *testing.T) {
	t.Parallel()
	parsed, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if err := manifest.ValidateCatalogPresentation(parsed, "https://github.com/xinput/silo-plugin-watchprovider-medialore"); err != nil {
		t.Fatalf("presentation: %v", err)
	}
}
