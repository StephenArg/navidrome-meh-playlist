# Navidrome Meh Playlist plugin

A pure Navidrome WASM plugin. No Navidrome patch and no sidecar service.

Every 10 minutes it:

1. Looks for a playlist named `Meh` (configurable).
2. Reads the tracks in that playlist using Navidrome's internal Subsonic API.
3. Searches the plugin's assigned library mounts for each file.
4. Renames `song.flac` to `song.flac.meh` (same for mp3/ogg/etc.).
5. Records the song's artist, album and title in `mehList.txt` at the root of its library.
6. Removes successfully processed entries from the `Meh` playlist.

Navidrome's filesystem watcher will then see the original supported audio file disappear and update the library.

Every 72 hours it also starts a full Navidrome library scan, as a backstop in case the filesystem watcher misses a change. This needs the configured user to be a Navidrome admin (see [Requirements](#requirements)).

## Important matching behavior

The current Navidrome plugin API does not expose a directly usable filesystem path for an arbitrary song. The plugin therefore matches each queued track to the mounted library filesystem using:

- exact byte size; and
- original file extension (`flac`, `mp3`, etc.).

It **refuses to rename anything** unless there is exactly one matching file across the libraries available to the configured user/plugin. This avoids guessing when two files happen to have the same size and extension.

Files that already end in `<extension>.meh` are detected, so a playlist entry left behind after a prior partial run can be cleaned up safely.

## Requirements

- Navidrome with the current WASM plugin system enabled.
- The plugin must be assigned the library/libraries containing your music.
- **Allow write access** must be enabled for the plugin.
- The Navidrome process itself must have OS/container write permission to those music files, and to the library root so it can create `mehList.txt`. If your Docker Compose mount is `/music:ro`, the plugin cannot rename files; it must be writable for this feature.
- A Navidrome user whose playlist should be monitored. The same user must be granted access to this plugin.
- For the 72-hour full scan, that user must be a Navidrome **admin**, because Navidrome only lets admins start a scan. With a non-admin user, playlist processing still works, but the scheduled scan fails and logs an error each time.

## Build

### Option A: TinyGo installed locally

```bash
make
```

This creates:

```text
navidrome-meh-playlist.ndp
```

### Option B: build with Docker

From this directory:

```bash
./build-with-docker.sh
```

This uses `tinygo/tinygo:latest` for compilation. You still need the `zip` command on the host.

## Install with Dockerized Navidrome

If your Navidrome data directory is bind-mounted, copy the `.ndp` into its plugin directory. For example:

```bash
mkdir -p /srv/navidrome/data/plugins
cp navidrome-meh-playlist.ndp /srv/navidrome/data/plugins/
```

With `Plugins.AutoReload=true`, Navidrome should notice it; otherwise restart Navidrome.

Your existing Navidrome image remains unchanged, so normal upgrades remain:

```bash
docker compose pull
docker compose down
docker compose up -d
```

## Configure in Navidrome

Open **Settings → Plugins → Meh Playlist** and:

1. Set **Subsonic Username** to the user that owns/uses the `Meh` playlist.
2. Leave **Playlist Name to Check** as `Meh`, or change it.
3. Under user permissions, grant that same user access to the plugin (or allow all users).
4. Under library permissions, select the library/libraries containing the files.
5. Enable **Allow write access**.
6. Enable the plugin.

Create a normal Navidrome playlist named exactly `Meh` for that user.

## Usage

Add a track to `Meh` from the Navidrome WebUI or any Subsonic/OpenSubsonic client.

On the next 10-minute run:

```text
Artist/Album/song.flac
        ->
Artist/Album/song.flac.meh
```

The plugin then removes the processed queue entry from `Meh`.

## mehList.txt

Each time the plugin renames a song, it appends one line to `mehList.txt` in the root of the library that holds the file. Each line is tab-separated:

```text
Artist	Album	Title
```

This gives you a record of everything you've hidden. If the plugin can't write to `mehList.txt`, it undoes the rename and leaves the song in the playlist, so it tries again on the next run. Songs that were already `.meh` when the plugin found them don't get a new line.

## Logs

Useful messages include:

```text
Meh: "Song" by "Artist" -> /libraries/1/Artist/Album/song.flac.meh
Meh poll complete: queued=1 processed=1
Triggered scheduled full Navidrome library scan
```

If matching is ambiguous, it logs a warning and does not touch any file.

## Restore a song

Rename the file manually by removing only the final `.meh`:

```bash
mv 'song.flac.meh' 'song.flac'
```

Navidrome should detect the restored audio file on a subsequent filesystem update/scan.

The song's line in `mehList.txt` is only a record, so you can delete it or leave it.

## Notes

- Both schedules are hard-coded: the playlist check runs on `*/10 * * * *` (every 10 minutes) and the full library scan runs `@every 72h`.
- An empty `Meh` playlist is cheap: the plugin returns before walking any music directories.
- A non-empty queue requires a filesystem walk of the assigned accessible libraries to safely locate the queued file(s). The scan only retains matching size/extension buckets in memory.
- On very large or slow network-mounted libraries, that filesystem walk may approach Navidrome's plugin callback timeout. If that happens, use a cached/chunked resolver version rather than increasing the polling interval.
- This plugin intentionally does not expose an HTTP route or modify Navidrome's WebUI; those are not supported extension points in the upstream plugin system today.

## License

[MIT](LICENSE)
