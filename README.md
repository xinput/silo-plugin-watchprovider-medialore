# Medialore watch-provider plugin for Silo

Syncs what you watch between [Silo](https://github.com/Silo-Server/silo-server) and a self-hosted [Medialore](https://github.com/xinput/medialore) instance, through Silo's `watch_sync_provider.v1` plugin contract.

## What it does

- Sends live playback **start**, **pause** and **stop** events for movies and episodes.
- While something plays, Medialore shows it in its Now Playing banner, with Silo as the device.
- When Silo counts playback as finished, the stop is recorded in Medialore's watch history: a movie is marked completed, an episode is added to its season.
- An unfinished stop keeps its resume position. Medialore tracks the title as in progress and does not log a watch.

It also covers the profile's sync toggles in Silo:

- **Import watched history** (Gesehen-Verlauf importieren): Silo marks every movie and episode Medialore has logged as watched, dated by the last play. Silo skips titles it already has, and never unmarks a title Medialore does not list.
- **Import paused progress** (Pausierten Fortschritt importieren): Silo takes Medialore's resume points when they are newer than its own. Medialore records them from Silo, Jellyfin and Plex, so a movie stopped in Jellyfin resumes at the same spot in Silo.
- **Send watched changes** (Gesehen-Änderungen senden): a title marked watched in Silo is logged in Medialore. Silo never sends "unwatched".

Silo imports on its hourly sync or on **Sync now**. Only titles Medialore tracks under a TMDB or TVDB id are imported; episodes are matched by their series id and season and episode numbers.

## How it talks to Medialore

The plugin posts each event to Medialore's Silo webhook, `POST <server>/webhook/silo/<token>`, as one JSON object. Medialore documents the format in `src/integrations/webhooks/silo.py`.

- **Finished or not:** Medialore trusts Silo's decision. A stop that Silo counts as finished logs the watch; an unfinished stop or a start marks the title in progress; a pause changes only the Now Playing banner.
- **Watch date:** each event carries the time it happened in Silo, so a stop delivered late is still dated when you watched.
- **Watched marks:** sent as a `watched` event. Medialore skips a mark within 3 hours of a play it already logged, such as the one a finished stop logged.
- **Retries:** each event carries Silo's event id. Medialore ignores an id it already applied and answers `duplicate`, which Silo records as no change, so a retry never logs a second watch.

Titles are matched by their external ids:

- **Movies** need a TMDB or IMDb id.
- **Episodes** need the episode's own TVDB or IMDb id. Medialore finds the show, season and episode from it.
- Silo rejects an event without a usable id with a message, and does not retry it.

A start or pause that Silo delivers more than 10 minutes late is skipped, so an old title does not reappear in the Now Playing banner. A late stop is always sent.

## Requirements

A Medialore release with the Silo webhook ([xinput/medialore#21](https://github.com/xinput/medialore/pull/21)). An older Medialore answers 404, and connecting fails with "Medialore Silo webhook not found".

Importing and watched marks need a Medialore release with the Silo state endpoint, `GET <server>/webhook/silo/<token>/state` ([xinput/medialore#22](https://github.com/xinput/medialore/pull/22)). With an older one, the import fails with "Medialore has no Silo import endpoint".

## Setup

1. In Medialore, open **Settings → Integrations** and copy the **Token**.
2. Download the binary for your Silo server's platform from the [latest release](https://github.com/xinput/silo-plugin-watchprovider-medialore/releases/latest) (`plugin-linux-amd64`, `plugin-linux-arm64`, `plugin-darwin-arm64`, `plugin-freebsd-amd64` or `plugin-freebsd-arm64`). Check it against `checksums.txt`.
3. In Silo, upload the binary as a plugin.
4. In the profile's watch-provider settings, connect **Medialore** with your Medialore server URL (for example `https://medialore.example.com`) and the token.

Silo checks the URL and token when you connect and shows the Medialore username. Each profile can connect to its own Medialore server and user. Medialore's Settings → Integrations → Silo tab shows the server URL to enter.

The server URL must be the one Silo can reach. If Medialore answers with a redirect, for example from `http` to `https`, enter the final URL.

Regenerating the token in Medialore disconnects the plugin. Connect again with the new token.

## Errors

| Medialore answers | Result in Silo |
| --- | --- |
| 2xx `applied` | Event applied |
| 2xx `duplicate` | No change (Medialore already applied this event) |
| 401 or 403 | The connection's token is invalid; reconnect |
| 404 or a redirect | The server URL is wrong or Medialore is too old; reconnect |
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
