# silo-plugin-watchprovider-medialore

Silo `watch_sync_provider.v1` plugin (Go) that scrobbles live playback to Medialore.

- Talks to Medialore's Silo webhook: `POST /webhook/silo/<token>` (one event, answers `applied`/`duplicate`), `GET` same URL (token check, username). Medialore's side: `src/integrations/webhooks/silo.py` in `xinput/medialore`. Keep `provider/payload.go` in step with it.
- Scrobbles, sends watched marks (`event: "watched"`), and imports watched state and resume points from `GET /webhook/silo/<token>/state?kind=watched|progress` (Medialore: `src/integrations/silo_state.py`). Imports are deltas with no cursor: Medialore lists everything each time.
- Contract reference: `github.com/Silo-Server/silo-plugin-sdk` (version in `go.mod`), proto `proto/silo/plugin/v1/watch_sync_provider.proto`.
- Validate: `gofmt -l .`, `go vet ./...`, `go test ./...`, `golangci-lint run ./...`, `go run . manifest`.
- Releases are automatic on merge to `main` (patch bump in `manifest.json`). Never bump the version by hand for a patch.
- Every change on a branch with a PR; docs-only changes may go straight to `main`.
