# Medialore watch-provider plugin for Silo

Scrobbles what you watch in [Silo](https://github.com/Silo-Server/silo-server) to a self-hosted [Medialore](https://github.com/xinput/medialore) instance, through Silo's `watch_sync_provider.v1` plugin contract.

## What it does

- Sends live playback **start**, **pause** and **stop** events for movies and episodes.
- While something plays, Medialore shows it in its Now Playing banner, with Silo as the device.
- When Silo counts playback as finished, the stop is recorded in Medialore's watch history: a movie is marked completed, an episode is added to its season.
- An unfinished stop keeps its resume position. Medialore tracks the title as in progress and does not log a watch.

The plugin does not import anything from Medialore and does not export watch history in bulk. It forwards live playback only.

## How it talks to Medialore

Medialore has no API for scrobbling. It accepts playback events from media servers as webhooks, so the plugin sends the same payloads as Jellyfin's webhook plugin to your Medialore Jellyfin webhook, `POST <server>/webhook/jellyfin/<token>`. Medialore needs no change or extra setting.

| Silo event | Sent to Medialore |
| --- | --- |
| Playback start | `Play` |
| Playback pause | `Pause` |
| Playback stop, finished | `Stop` with `UserData.Played = true` and no resume position |
| Playback stop, unfinished | `Stop` with `UserData.Played = false` and the resume position |

Titles are matched by their external ids:

- **Movies** need a TMDB or IMDb id.
- **Episodes** need the episode's own TVDB or IMDb id. Medialore finds the show, season and episode from it.
- Silo rejects an event without a usable id with a message, and does not retry it.

Medialore's own rules apply as for Jellyfin. For example, a stop that comes much sooner after the start than the remaining runtime counts as an aborted start, not a watch.

A start or pause that Silo delivers more than 10 minutes late is skipped, so an old title does not reappear in the Now Playing banner. A late stop is always sent.

## Setup

1. In Medialore, open **Settings → Integrations** and copy the **Token**.
2. Download the binary for your Silo server's platform from the [latest release](https://github.com/xinput/silo-plugin-watchprovider-medialore/releases/latest) (`plugin-linux-amd64`, `plugin-linux-arm64`, `plugin-darwin-arm64`, `plugin-freebsd-amd64` or `plugin-freebsd-arm64`). Check it against `checksums.txt`.
3. In Silo, upload the binary as a plugin.
4. In the profile's watch-provider settings, connect **Medialore** with your Medialore server URL (for example `https://medialore.example.com`) and the token.

Silo checks the URL and token when you connect. Each profile can connect to its own Medialore server and user.

The server URL must be the one Silo can reach. If Medialore answers with a redirect, for example from `http` to `https`, enter the final URL.

Regenerating the token in Medialore disconnects the plugin. Connect again with the new token.

## Errors

| Medialore answers | Result in Silo |
| --- | --- |
| 2xx | Event applied |
| 401 or 403 | The connection's token is invalid; reconnect |
| 404 or a redirect | The server URL is wrong; reconnect |
| 400 | Event rejected, not retried |
| 429 | Connection paused for the time Medialore gives, then retried |
| 5xx or no answer | Event retried later |

## Development

Requires Go (see `go.mod`).

```sh
go test ./...
go vet ./...
golangci-lint run ./...
go run . manifest   # print the manifest the host reads
make build-all      # binaries for every platform in dist/
```

## Releases

Every pull request merged into `main` that passes CI makes a release: the Release workflow bumps the patch version in `manifest.json`, tags `vX.Y.Z`, builds the binaries and publishes them with `checksums.txt` and grouped release notes. Do not bump the version by hand for a patch release. A minor or major release sets the new version in `manifest.json` in its pull request.

Releases are not signed with Silo's release workflow, which only serves plugins in the Silo-Server and Silo-Community organizations, so the plugin is not in Silo's catalog. Install it by uploading the binary.

## License

[AGPL-3.0-only](LICENSE)
