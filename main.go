// Navidrome Meh Playlist plugin.
//
// Every 10 minutes, this plugin treats a Navidrome playlist ("Meh" by default)
// as an action queue. Each queued song is resolved to a file in an explicitly
// granted library mount and renamed from e.g. "song.flac" to
// "song.flac.meh". Successfully processed entries are then removed from the
// playlist.
//
// The plugin deliberately fails closed: Navidrome's Subsonic API does not give
// ordinary plugins a directly usable filesystem path, so songs are matched to
// mounted files by exact byte size + original extension. If that match is not
// unique, nothing is renamed.
package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/lifecycle"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
	"github.com/navidrome/navidrome/plugins/pdk/go/scheduler"
)

const (
	pollScheduleID = "meh-playlist-poll"
	pollCron       = "*/10 * * * *"

	fullScanScheduleID = "meh-full-scan"
	fullScanSchedule   = "@every 72h"

	cfgSubsonicUser = "subsonic_user"
	cfgPlaylistName = "playlist_name"

	defaultPlaylistName = "Meh"
)

type mehPlugin struct{}

func init() {
	lifecycle.Register(&mehPlugin{})
	scheduler.Register(&mehPlugin{})
}

var (
	_ lifecycle.InitProvider     = (*mehPlugin)(nil)
	_ scheduler.CallbackProvider = (*mehPlugin)(nil)
)

// OnInit only installs the recurring schedule. The first poll happens on the
// next 10-minute tick; this keeps plugin initialization cheap even for large
// libraries.
func (p *mehPlugin) OnInit() error {
	pdk.Log(pdk.LogInfo, "meh plugin initializing")

	if _, err := host.SchedulerScheduleRecurring(
		pollCron,
		"poll",
		pollScheduleID,
	); err != nil {
		return fmt.Errorf("schedule Meh playlist poll: %w", err)
	}

	if _, err := host.SchedulerScheduleRecurring(
		fullScanSchedule,
		"full-scan",
		fullScanScheduleID,
	); err != nil {
		return fmt.Errorf("schedule full scan: %w", err)
	}

	pdk.Log(pdk.LogInfo, "Meh playlist poll scheduled every 10 minutes")
	pdk.Log(pdk.LogInfo, "Navidrome full scan scheduled every 72 hours")

	return nil
}

func (p *mehPlugin) OnCallback(input scheduler.SchedulerCallbackRequest) error {
	switch input.ScheduleID {
	case pollScheduleID:
		if err := processMehPlaylist(); err != nil {
			return fmt.Errorf("process Meh playlist: %w", err)
		}

	case fullScanScheduleID:
		if err := triggerFullScan(); err != nil {
			return fmt.Errorf("trigger full scan: %w", err)
		}
	}

	return nil
}

type subsonicError struct {
	Code    int32  `json:"code"`
	Message string `json:"message"`
}

type playlistSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type playlistsResponse struct {
	SubsonicResponse struct {
		Status    string         `json:"status"`
		Error     *subsonicError `json:"error,omitempty"`
		Playlists struct {
			Playlist []playlistSummary `json:"playlist"`
		} `json:"playlists"`
	} `json:"subsonic-response"`
}

type subsonicSong struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Album  string `json:"album"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Suffix string `json:"suffix"`
}

type playlistResponse struct {
	SubsonicResponse struct {
		Status   string         `json:"status"`
		Error    *subsonicError `json:"error,omitempty"`
		Playlist struct {
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Entry []subsonicSong `json:"entry"`
		} `json:"playlist"`
	} `json:"subsonic-response"`
}

type musicFolder struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
}

type musicFoldersResponse struct {
	SubsonicResponse struct {
		Status       string         `json:"status"`
		Error        *subsonicError `json:"error,omitempty"`
		MusicFolders struct {
			MusicFolder []musicFolder `json:"musicFolder"`
		} `json:"musicFolders"`
	} `json:"subsonic-response"`
}

type genericSubsonicResponse struct {
	SubsonicResponse struct {
		Status string         `json:"status"`
		Error  *subsonicError `json:"error,omitempty"`
	} `json:"subsonic-response"`
}

type fileCandidate struct {
	Path  string
	LibraryRoot string
	IsMeh bool
}

func processMehPlaylist() error {
	username, ok := pdk.GetConfig(cfgSubsonicUser)
	username = strings.TrimSpace(username)
	if !ok || username == "" {
		pdk.Log(pdk.LogWarn, "subsonic_user is not configured; skipping Meh poll")
		return nil
	}

	playlistName := defaultPlaylistName
	if v, ok := pdk.GetConfig(cfgPlaylistName); ok && strings.TrimSpace(v) != "" {
		playlistName = strings.TrimSpace(v)
	}

	playlistID, err := findPlaylistID(username, playlistName)
	if err != nil {
		return err
	}
	if playlistID == "" {
		pdk.Log(pdk.LogDebug, fmt.Sprintf("playlist %q not found; nothing to do", playlistName))
		return nil
	}

	pl, err := fetchPlaylist(username, playlistID)
	if err != nil {
		return err
	}
	if len(pl.Entry) == 0 {
		pdk.Log(pdk.LogDebug, fmt.Sprintf("playlist %q is empty", playlistName))
		return nil
	}

	// Only index size+extension buckets that are actually needed for this run.
	targets := make(map[string]struct{}, len(pl.Entry))
	for _, song := range pl.Entry {
		if song.Size <= 0 || strings.TrimSpace(song.Suffix) == "" {
			continue
		}
		targets[fileKey(song.Size, song.Suffix)] = struct{}{}
	}
	if len(targets) == 0 {
		pdk.Log(pdk.LogWarn, "Meh playlist has entries but none include usable size/suffix metadata")
		return nil
	}

	folders, err := fetchMusicFolders(username)
	if err != nil {
		return err
	}
	if len(folders) == 0 {
		return fmt.Errorf("no music folders are visible to user %q", username)
	}

	index := make(map[string][]fileCandidate)
	for _, folder := range folders {
		lib, err := host.LibraryGetLibrary(folder.ID)
		if err != nil {
			pdk.Log(pdk.LogWarn, fmt.Sprintf("cannot access library id=%d (%s): %v", folder.ID, folder.Name, err))
			continue
		}
		if lib == nil || strings.TrimSpace(lib.MountPoint) == "" {
			pdk.Log(pdk.LogWarn, fmt.Sprintf("library id=%d (%s) has no filesystem mount; assign it to the plugin", folder.ID, folder.Name))
			continue
		}

		if err := scanForTargets(
			lib.MountPoint,
			lib.MountPoint,
			targets,
			index,
		); err != nil {
			pdk.Log(pdk.LogWarn, fmt.Sprintf("failed to scan library id=%d (%s): %v", folder.ID, folder.Name, err))
		}
	}

	removeIndexes := make([]int, 0, len(pl.Entry))
	for i, song := range pl.Entry {
		processed, err := processSong(song, index)
		if err != nil {
			pdk.Log(pdk.LogWarn, fmt.Sprintf("Meh skipped %q by %q (id=%s): %v", song.Title, song.Artist, song.ID, err))
			continue
		}
		if processed {
			removeIndexes = append(removeIndexes, i)
		}
	}

	// Removing from the end avoids index shifts after each updatePlaylist call.
	sort.Sort(sort.Reverse(sort.IntSlice(removeIndexes)))
	for _, idx := range removeIndexes {
		if err := removePlaylistIndex(username, playlistID, idx); err != nil {
			pdk.Log(pdk.LogWarn, fmt.Sprintf("song was processed but could not remove Meh playlist index %d: %v", idx, err))
		}
	}

	pdk.Log(pdk.LogInfo, fmt.Sprintf("Meh poll complete: queued=%d processed=%d", len(pl.Entry), len(removeIndexes)))
	return nil
}

func processSong(song subsonicSong, index map[string][]fileCandidate) (bool, error) {
	if song.Size <= 0 {
		return false, fmt.Errorf("song has no usable byte size")
	}
	suffix := normalizeSuffix(song.Suffix)
	if suffix == "" {
		return false, fmt.Errorf("song has no file suffix")
	}

	cands := index[fileKey(song.Size, suffix)]
	var active []fileCandidate
	var alreadyMeh []fileCandidate
	for _, c := range cands {
		if c.IsMeh {
			alreadyMeh = append(alreadyMeh, c)
		} else {
			active = append(active, c)
		}
	}

	// Never guess when two files have the same exact size and container type.
	if len(active)+len(alreadyMeh) != 1 {
		return false, fmt.Errorf("filesystem match is not unique (active=%d, already-meh=%d, size=%d, suffix=%s)", len(active), len(alreadyMeh), song.Size, suffix)
	}

	if len(alreadyMeh) == 1 {
		pdk.Log(pdk.LogInfo, fmt.Sprintf("already Meh: %q by %q -> %s", song.Title, song.Artist, alreadyMeh[0].Path))
		return true, nil
	}

	source := active[0].Path
	destination := source + ".meh"

	info, err := os.Stat(source)
	if err != nil {
		// A duplicate playlist entry can hit this after the first occurrence was
		// renamed earlier in the same run. If the exact .meh destination exists
		// and still has the expected size, consider it processed.
		if os.IsNotExist(err) {
			if dstInfo, dstErr := os.Stat(destination); dstErr == nil && dstInfo.Mode().IsRegular() && dstInfo.Size() == song.Size {
				return true, nil
			}
		}
		return false, fmt.Errorf("stat source %q: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("source is not a regular file: %q", source)
	}
	if info.Size() != song.Size {
		return false, fmt.Errorf("source size changed before rename: %q", source)
	}

	if _, err := os.Stat(destination); err == nil {
		return false, fmt.Errorf("destination already exists: %q", destination)
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("check destination %q: %w", destination, err)
	}

	if err := os.Rename(source, destination); err != nil {
		return false, fmt.Errorf(
			"rename %q -> %q: %w (verify plugin library write access and Docker volume permissions)",
			source,
			destination,
			err,
		)
	}

	// Only consider the conversion successful if we can also record it.
	if err := appendToMehList(active[0].LibraryRoot, song); err != nil {
		// Restore the original filename so the log and filesystem stay consistent.
		if rollbackErr := os.Rename(destination, source); rollbackErr != nil {
			return false, fmt.Errorf(
				"song was renamed to .meh but logging failed (%v), " + "and rollback also failed: %w",
				err,
				rollbackErr,
			)
		}
	
		return false, fmt.Errorf(
			"could not append song to mehList.txt; rename was rolled back: %w",
			err,
		)
	}

	pdk.Log(
		pdk.LogInfo,
		fmt.Sprintf(
			"Meh: %q by %q -> %s",
			song.Title,
			song.Artist,
			destination,
		),
	)

	return true, nil
}

func findPlaylistID(username, name string) (string, error) {
	uri := "getPlaylists?u=" + url.QueryEscape(username)
	body, err := host.SubsonicAPICall(uri)
	if err != nil {
		return "", fmt.Errorf("getPlaylists: %w", err)
	}

	var resp playlistsResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return "", fmt.Errorf("parse getPlaylists response: %w", err)
	}
	if err := checkSubsonicStatus(resp.SubsonicResponse.Status, resp.SubsonicResponse.Error); err != nil {
		return "", fmt.Errorf("getPlaylists: %w", err)
	}

	var found string
	for _, pl := range resp.SubsonicResponse.Playlists.Playlist {
		if pl.Name != name {
			continue
		}
		if found != "" {
			return "", fmt.Errorf("more than one playlist is named %q; rename duplicates so the target is unambiguous", name)
		}
		found = pl.ID
	}
	return found, nil
}

func fetchPlaylist(username, playlistID string) (*struct {
	ID    string
	Name  string
	Entry []subsonicSong
}, error) {
	uri := "getPlaylist?id=" + url.QueryEscape(playlistID) + "&u=" + url.QueryEscape(username)
	body, err := host.SubsonicAPICall(uri)
	if err != nil {
		return nil, fmt.Errorf("getPlaylist: %w", err)
	}

	var resp playlistResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("parse getPlaylist response: %w", err)
	}
	if err := checkSubsonicStatus(resp.SubsonicResponse.Status, resp.SubsonicResponse.Error); err != nil {
		return nil, fmt.Errorf("getPlaylist: %w", err)
	}

	pl := resp.SubsonicResponse.Playlist
	return &struct {
		ID    string
		Name  string
		Entry []subsonicSong
	}{ID: pl.ID, Name: pl.Name, Entry: pl.Entry}, nil
}

func fetchMusicFolders(username string) ([]musicFolder, error) {
	uri := "getMusicFolders?u=" + url.QueryEscape(username)
	body, err := host.SubsonicAPICall(uri)
	if err != nil {
		return nil, fmt.Errorf("getMusicFolders: %w", err)
	}

	var resp musicFoldersResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return nil, fmt.Errorf("parse getMusicFolders response: %w", err)
	}
	if err := checkSubsonicStatus(resp.SubsonicResponse.Status, resp.SubsonicResponse.Error); err != nil {
		return nil, fmt.Errorf("getMusicFolders: %w", err)
	}
	return resp.SubsonicResponse.MusicFolders.MusicFolder, nil
}

func removePlaylistIndex(username, playlistID string, index int) error {
	uri := "updatePlaylist?playlistId=" + url.QueryEscape(playlistID) +
		"&songIndexToRemove=" + strconv.Itoa(index) +
		"&u=" + url.QueryEscape(username)
	body, err := host.SubsonicAPICall(uri)
	if err != nil {
		return fmt.Errorf("updatePlaylist: %w", err)
	}

	var resp genericSubsonicResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return fmt.Errorf("parse updatePlaylist response: %w", err)
	}
	return checkSubsonicStatus(resp.SubsonicResponse.Status, resp.SubsonicResponse.Error)
}

func checkSubsonicStatus(status string, apiErr *subsonicError) error {
	if status == "ok" {
		return nil
	}
	if apiErr != nil {
		return fmt.Errorf("Subsonic status=%q code=%d message=%q", status, apiErr.Code, apiErr.Message)
	}
	return fmt.Errorf("Subsonic status=%q", status)
}

func fileKey(size int64, suffix string) string {
	return strconv.FormatInt(size, 10) + ":" + normalizeSuffix(suffix)
}

func normalizeSuffix(s string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(s), "."))
}

// scanForTargets recursively scans one plugin library mount. It indexes normal
// audio files and files already renamed to "<original extension>.meh". Only
// target size+suffix buckets are retained, so memory use depends on the queue,
// not the size of the library.
func scanForTargets(
	root string,
	libraryRoot string,
	targets map[string]struct{},
	index map[string][]fileCandidate,
) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		full := filepath.Join(root, entry.Name())

		if entry.IsDir() {
			if err := scanForTargets(
				full,
				libraryRoot,
				targets,
				index,
			); err != nil {
				pdk.Log(
					pdk.LogWarn,
					fmt.Sprintf(
						"cannot read directory %q; skipping: %v",
						full,
						err,
					),
				)
			}
			continue
		}

		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}

		suffix, isMeh := candidateSuffix(entry.Name())
		if suffix == "" {
			continue
		}

		key := fileKey(info.Size(), suffix)
		if _, wanted := targets[key]; !wanted {
			continue
		}

		index[key] = append(
			index[key],
			fileCandidate{
				Path:        full,
				LibraryRoot: libraryRoot,
				IsMeh:       isMeh,
			},
		)
	}

	return nil
}

func candidateSuffix(name string) (suffix string, isMeh bool) {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".meh") {
		withoutMeh := name[:len(name)-len(".meh")]
		ext := normalizeSuffix(filepath.Ext(withoutMeh))
		return ext, true
	}
	return normalizeSuffix(filepath.Ext(name)), false
}

func triggerFullScan() error {
	username, ok := pdk.GetConfig(cfgSubsonicUser)
	username = strings.TrimSpace(username)

	if !ok || username == "" {
		return fmt.Errorf("subsonic_user is not configured")
	}

	uri := "startScan?fullScan=true&u=" + url.QueryEscape(username)

	body, err := host.SubsonicAPICall(uri)
	if err != nil {
		return fmt.Errorf("startScan: %w", err)
	}

	var resp genericSubsonicResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		return fmt.Errorf("parse startScan response: %w", err)
	}

	if err := checkSubsonicStatus(
		resp.SubsonicResponse.Status,
		resp.SubsonicResponse.Error,
	); err != nil {
		return fmt.Errorf("startScan: %w", err)
	}

	pdk.Log(pdk.LogInfo, "Triggered scheduled full Navidrome library scan")

	return nil
}

func appendToMehList(libraryRoot string, song subsonicSong) error {
	logPath := filepath.Join(libraryRoot, "mehList.txt")

	f, err := os.OpenFile(
		logPath,
		os.O_CREATE|os.O_APPEND|os.O_WRONLY,
		0644,
	)
	if err != nil {
		return fmt.Errorf("open %q: %w", logPath, err)
	}

	line := fmt.Sprintf(
		"%s\t%s\t%s\n",
		sanitizeLogField(song.Artist),
		sanitizeLogField(song.Album),
		sanitizeLogField(song.Title),
	)

	if _, err := f.WriteString(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("append %q: %w", logPath, err)
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("close %q: %w", logPath, err)
	}

	return nil
}

func sanitizeLogField(s string) string {
	s = strings.ReplaceAll(s, "\t", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func main() {}
