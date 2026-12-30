# silo-plugin-watchprovider-medialore

Silo `watch_sync_provider.v1` plugin (Go) that scrobbles live playback to Medialore.

- Medialore has no scrobble API. The plugin posts Jellyfin-webhook payloads to `/webhook/jellyfin/<token>`; Medialore's side lives in `src/integrations/webhooks/jellyfin.py` of `xinput/medialore`. Keep `provider/payload.go` in step with it.
- Scrobble only: no import, no bulk export. Adding `export_watched` would replay history through `MarkPlayed`, which Medialore gates behind a user setting and may duplicate on redelivery.
- Contract reference: `github.com/Silo-Server/silo-plugin-sdk` (version in `go.mod`), proto `proto/silo/plugin/v1/watch_sync_provider.proto`.
- Validate: `gofmt -l .`, `go vet ./...`, `go test ./...`, `golangci-lint run ./...`, `go run . manifest`.
- Releases are automatic on merge to `main` (patch bump in `manifest.json`). Never bump the version by hand for a patch.
- Every change on a branch with a PR; docs-only changes may go straight to `main`.
