package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QBittorrentClient drives qBittorrent through its Web API (v2) and maps the
// results onto the Transmission-shaped types the frontend already speaks.
type QBittorrentClient struct {
	baseURL string
	user    string
	pass    string
	client  *http.Client // carries the SID session cookie

	// Incremental sync/maindata state: torrent states (for counts) and the
	// global server_state (speeds, totals, free space).
	syncMu      sync.Mutex
	rid         int
	states      map[string]string
	serverState map[string]json.RawMessage
}

// qbHTTPError is a non-200 reply from the Web API.
type qbHTTPError struct {
	Status int
	Body   string
}

func (e *qbHTTPError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("qBittorrent: HTTP %d: %s", e.Status, e.Body)
	}
	return fmt.Sprintf("qBittorrent: HTTP %d", e.Status)
}

var errPortTestUnsupported = errors.New("qBittorrent has no port test")

// NewQBittorrentClient returns a client for the qBittorrent Web UI at baseURL
// (e.g. http://localhost:8080). It logs in lazily, on the first 403.
func NewQBittorrentClient(baseURL, user, pass string) *QBittorrentClient {
	jar, err := cookiejar.New(nil)
	if err != nil {
		panic(err) // cookiejar.New never fails with nil options
	}
	return &QBittorrentClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		user:    user,
		pass:    pass,
		client:  &http.Client{Timeout: 10 * time.Second, Jar: jar},
	}
}

func (c *QBittorrentClient) newRequest(method, path string, query url.Values, body []byte, contentType string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, c.baseURL+"/api/v2/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = query.Encode()
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// qBittorrent's CSRF protection rejects requests whose Referer/Origin
	// doesn't match its own host.
	req.Header.Set("Referer", c.baseURL)
	return req, nil
}

// request sends one Web API call. A 403 means there's no valid session
// cookie yet (or it expired), so log in and retry once.
func (c *QBittorrentClient) request(method, path string, query url.Values, body []byte, contentType string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		req, err := c.newRequest(method, path, query, body, contentType)
		if err != nil {
			return nil, err
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusForbidden && attempt == 0 {
			if err := c.login(); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, &qbHTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
		}
		return data, nil
	}
}

func (c *QBittorrentClient) login() error {
	form := url.Values{"username": {c.user}, "password": {c.pass}}
	req, err := c.newRequest(http.MethodPost, "auth/login", nil, []byte(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}

	// Before 5.2 a bad login is 200 "Fails."; since then it's 401.
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return errors.New("qBittorrent: IP banned after too many failed logins")
	case resp.StatusCode == http.StatusUnauthorized || strings.TrimSpace(string(data)) == "Fails.":
		return errors.New("qBittorrent: login failed, check QBITTORRENT_USER and QBITTORRENT_PASS")
	case resp.StatusCode/100 != 2:
		return &qbHTTPError{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
	}
	return nil
}

func (c *QBittorrentClient) getJSON(path string, query url.Values, v any) error {
	data, err := c.request(http.MethodGet, path, query, nil, "")
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func (c *QBittorrentClient) post(path string, form url.Values) error {
	_, err := c.request(http.MethodPost, path, nil, []byte(form.Encode()), "application/x-www-form-urlencoded")
	return err
}

type qbTorrent struct {
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	State      string  `json:"state"`
	Progress   float64 `json:"progress"`
	DLSpeed    int64   `json:"dlspeed"`
	UpSpeed    int64   `json:"upspeed"`
	Ratio      float64 `json:"ratio"`
	Size       int64   `json:"size"`
	Downloaded int64   `json:"downloaded"`
	Uploaded   int64   `json:"uploaded"`
	NumSeeds   int     `json:"num_seeds"`
	NumLeechs  int     `json:"num_leechs"`
	ETA        int     `json:"eta"`
	AddedOn    int64   `json:"added_on"`
	RatioLimit float64 `json:"ratio_limit"`
}

// qbStates maps qBittorrent torrent states onto Transmission's status codes
// (0 stopped, 2 checking, 3 queued download, 4 downloading, 5 queued seed,
// 6 seeding). qBittorrent 5 renamed paused* to stopped*; both are listed.
var qbStates = map[string]int{
	"pausedDL": 0, "pausedUP": 0, "stoppedDL": 0, "stoppedUP": 0,
	"error": 0, "missingFiles": 0, "unknown": 0,
	"checkingDL": 2, "checkingUP": 2, "checkingResumeData": 2,
	"queuedDL": 3, "queuedUP": 5,
	"downloading": 4, "stalledDL": 4, "forcedDL": 4, "metaDL": 4, "forcedMetaDL": 4, "allocating": 4,
	"uploading": 6, "stalledUP": 6, "forcedUP": 6,
}

// qbETAUnknown is the value qBittorrent reports for "no estimate".
const qbETAUnknown = 8640000

func (q *qbTorrent) toTorrent() Torrent {
	t := Torrent{
		ID:             q.Hash,
		Name:           q.Name,
		Status:         qbStates[q.State],
		PercentDone:    q.Progress,
		RateDownload:   q.DLSpeed,
		RateUpload:     q.UpSpeed,
		UploadRatio:    q.Ratio,
		SizeWhenDone:   q.Size,
		DownloadedEver: q.Downloaded,
		UploadedEver:   q.Uploaded,
		PeersConnected: q.NumSeeds + q.NumLeechs,
		ETA:            q.ETA,
		AddedDate:      q.AddedOn,
	}
	if q.State == "moving" {
		t.Status = 4
		if q.Progress >= 1 {
			t.Status = 6
		}
	}
	if q.ETA >= qbETAUnknown {
		t.ETA = -1
	}
	if msg := qbStateError(q.State); msg != "" {
		t.Error, t.ErrorString = 3, msg // 3: Transmission's "local error"
	}
	// ratio_limit: -2 follows the global limit, -1 is unlimited.
	switch q.RatioLimit {
	case -2:
		t.SeedRatioMode = 0
	case -1:
		t.SeedRatioMode = 2
	default:
		t.SeedRatioMode, t.SeedRatioLimit = 1, q.RatioLimit
	}
	return t
}

// qbStateError describes the states qBittorrent uses for a broken torrent;
// "" for any other state.
func qbStateError(state string) string {
	switch state {
	case "error":
		return "qBittorrent reported an error for this torrent"
	case "missingFiles":
		return "Torrent data files are missing"
	}
	return ""
}

// GetTorrents lists every torrent.
func (c *QBittorrentClient) GetTorrents() ([]Torrent, error) {
	var list []qbTorrent
	if err := c.getJSON("torrents/info", nil, &list); err != nil {
		return nil, err
	}
	torrents := make([]Torrent, len(list))
	for i := range list {
		torrents[i] = list[i].toTorrent()
	}
	return torrents, nil
}

type qbServerState struct {
	DLSpeed   int64 `json:"dl_info_speed"`
	UpSpeed   int64 `json:"up_info_speed"`
	DLData    int64 `json:"dl_info_data"`
	UpData    int64 `json:"up_info_data"`
	AllTimeDL int64 `json:"alltime_dl"` //nolint:misspell // qBittorrent field name
	AllTimeUL int64 `json:"alltime_ul"` //nolint:misspell // qBittorrent field name
	FreeSpace int64 `json:"free_space_on_disk"`
}

type qbSnapshot struct {
	server                qbServerState
	active, paused, total int
}

var qbActiveStates = map[string]bool{
	"downloading": true, "uploading": true, "forcedDL": true, "forcedUP": true, "metaDL": true, "forcedMetaDL": true,
}

// syncMain advances the sync/maindata stream. After the first full reply,
// qBittorrent only sends what changed, so polling this every second stays
// cheap even with thousands of torrents.
func (c *QBittorrentClient) syncMain() (qbSnapshot, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	var data struct {
		RID        int  `json:"rid"`
		FullUpdate bool `json:"full_update"`
		Torrents   map[string]struct {
			State *string `json:"state"`
		} `json:"torrents"`
		TorrentsRemoved []string                   `json:"torrents_removed"`
		ServerState     map[string]json.RawMessage `json:"server_state"`
	}
	if err := c.getJSON("sync/maindata", url.Values{"rid": {strconv.Itoa(c.rid)}}, &data); err != nil {
		c.rid = 0 // start over with a full update next time
		return qbSnapshot{}, err
	}

	if data.FullUpdate || c.states == nil {
		c.states = map[string]string{}
		c.serverState = map[string]json.RawMessage{}
	}
	c.rid = data.RID
	for hash, t := range data.Torrents {
		if t.State != nil {
			c.states[hash] = *t.State
		} else if _, ok := c.states[hash]; !ok {
			c.states[hash] = ""
		}
	}
	for _, hash := range data.TorrentsRemoved {
		delete(c.states, hash)
	}
	for k, v := range data.ServerState {
		c.serverState[k] = v
	}

	snap := qbSnapshot{total: len(c.states)}
	for _, state := range c.states {
		switch {
		case qbActiveStates[state]:
			snap.active++
		case strings.HasPrefix(state, "paused") || strings.HasPrefix(state, "stopped"):
			snap.paused++
		}
	}
	raw, err := json.Marshal(c.serverState)
	if err != nil {
		return qbSnapshot{}, err
	}
	if err := json.Unmarshal(raw, &snap.server); err != nil {
		return qbSnapshot{}, err
	}
	return snap, nil
}

// GetSessionStats reports speeds, counts and transfer totals. qBittorrent
// doesn't track files added, session count or active time, so those stay 0.
func (c *QBittorrentClient) GetSessionStats() (*SessionStats, error) {
	snap, err := c.syncMain()
	if err != nil {
		return nil, err
	}
	return &SessionStats{
		ActiveTorrentCount: snap.active,
		PausedTorrentCount: snap.paused,
		TorrentCount:       snap.total,
		DownloadSpeed:      snap.server.DLSpeed,
		UploadSpeed:        snap.server.UpSpeed,
		CurrentStats:       StatsDetail{DownloadedBytes: snap.server.DLData, UploadedBytes: snap.server.UpData},
		CumulativeStats:    StatsDetail{DownloadedBytes: snap.server.AllTimeDL, UploadedBytes: snap.server.AllTimeUL},
	}, nil
}

type qbPrefs struct {
	SavePath        string  `json:"save_path"`
	ListenPort      int     `json:"listen_port"`
	MaxRatio        float64 `json:"max_ratio"`
	MaxRatioEnabled bool    `json:"max_ratio_enabled"`
}

func (c *QBittorrentClient) prefs() (*qbPrefs, error) {
	var p qbPrefs
	if err := c.getJSON("app/preferences", nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetSessionInfo returns the version, save path, port and global ratio.
func (c *QBittorrentClient) GetSessionInfo() (*SessionInfo, error) {
	version, err := c.request(http.MethodGet, "app/version", nil, nil, "")
	if err != nil {
		return nil, err
	}
	p, err := c.prefs()
	if err != nil {
		return nil, err
	}
	info := &SessionInfo{
		Version:          "qBittorrent " + strings.TrimSpace(string(version)),
		DownloadDir:      p.SavePath,
		PeerPort:         p.ListenPort,
		SeedRatioLimit:   p.MaxRatio,
		SeedRatioLimited: p.MaxRatioEnabled,
	}
	if info.SeedRatioLimit < 0 { // -1 when disabled; don't show that as a ratio
		info.SeedRatioLimit = 0
	}
	return info, nil
}

// TestPort is unsupported: qBittorrent has no port check.
func (c *QBittorrentClient) TestPort() (bool, error) {
	return false, errPortTestUnsupported
}

// GetFreeSpace reports free space on qBittorrent's save path; path is
// ignored, since qBittorrent only reports it for that one location, and it
// doesn't report the disk's total size.
func (c *QBittorrentClient) GetFreeSpace(path string) (*FreeSpace, error) {
	snap, err := c.syncMain()
	if err != nil {
		return nil, err
	}
	if snap.server.FreeSpace < 0 {
		return nil, errors.New("qBittorrent hasn't measured free space yet")
	}
	return &FreeSpace{Path: path, SizeBytes: snap.server.FreeSpace}, nil
}

// GetDownloadDir returns the default save path.
func (c *QBittorrentClient) GetDownloadDir() (string, error) {
	p, err := c.prefs()
	if err != nil {
		return "", err
	}
	return p.SavePath, nil
}

// AddTorrent adds a magnet/URL or raw .torrent data.
func (c *QBittorrentClient) AddTorrent(magnetOrURL string, torrentData []byte) error {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	switch {
	case len(torrentData) > 0:
		fw, err := mw.CreateFormFile("torrents", "upload.torrent")
		if err != nil {
			return err
		}
		if _, err := fw.Write(torrentData); err != nil {
			return err
		}
	case magnetOrURL != "":
		if err := mw.WriteField("urls", magnetOrURL); err != nil {
			return err
		}
	default:
		return fmt.Errorf("no torrent data provided")
	}
	if err := mw.Close(); err != nil {
		return err
	}

	data, err := c.request(http.MethodPost, "torrents/add", nil, buf.Bytes(), mw.FormDataContentType())
	if err != nil {
		return err
	}
	// Older versions answer "Ok."/"Fails."; Web API 2.16+ answers JSON counts.
	var counts struct {
		Success int `json:"success_count"`
		Failure int `json:"failure_count"`
	}
	if strings.TrimSpace(string(data)) == "Fails." ||
		(json.Unmarshal(data, &counts) == nil && counts.Failure > 0 && counts.Success == 0) {
		return errors.New("qBittorrent rejected the torrent")
	}
	return nil
}

// hashAction POSTs hashes to torrents/<path>. qBittorrent 5 renamed
// pause/resume to stop/start; fallback is the pre-5 name, tried on a 404.
func (c *QBittorrentClient) hashAction(path, fallback, hashes string) error {
	err := c.post("torrents/"+path, url.Values{"hashes": {hashes}})
	var he *qbHTTPError
	if fallback != "" && errors.As(err, &he) && he.Status == http.StatusNotFound {
		err = c.post("torrents/"+fallback, url.Values{"hashes": {hashes}})
	}
	return err
}

// StartTorrent starts (resumes) a torrent.
func (c *QBittorrentClient) StartTorrent(id string) error {
	return c.hashAction("start", "resume", id)
}

// StopTorrent stops (pauses) a torrent.
func (c *QBittorrentClient) StopTorrent(id string) error {
	return c.hashAction("stop", "pause", id)
}

// ReannounceTorrent asks a torrent's trackers for peers now.
func (c *QBittorrentClient) ReannounceTorrent(id string) error {
	return c.hashAction("reannounce", "", id)
}

// ReannounceAll reannounces every torrent.
func (c *QBittorrentClient) ReannounceAll() error {
	return c.hashAction("reannounce", "", "all")
}

// RemoveTorrent deletes a torrent, and optionally its data.
func (c *QBittorrentClient) RemoveTorrent(id string, deleteData bool) error {
	return c.post("torrents/delete", url.Values{"hashes": {id}, "deleteFiles": {strconv.FormatBool(deleteData)}})
}

type qbPeer struct {
	IP         string  `json:"ip"`
	Port       int     `json:"port"`
	Client     string  `json:"client"`
	Progress   float64 `json:"progress"`
	DLSpeed    int64   `json:"dl_speed"`
	UpSpeed    int64   `json:"up_speed"`
	Flags      string  `json:"flags"`
	Connection string  `json:"connection"`
}

// GetPeers lists a torrent's connected peers, sorted by address.
func (c *QBittorrentClient) GetPeers(id string) ([]Peer, error) {
	var data struct {
		Peers map[string]qbPeer `json:"peers"`
	}
	if err := c.getJSON("sync/torrentPeers", url.Values{"hash": {id}, "rid": {"0"}}, &data); err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(data.Peers))
	for k := range data.Peers {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	peers := make([]Peer, 0, len(keys))
	for _, k := range keys {
		p := data.Peers[k]
		// qBittorrent's flags are space-separated letters, mostly the same
		// as Transmission's: D/U transferring, E/e encrypted, I incoming, P uTP.
		flags := strings.ReplaceAll(p.Flags, " ", "")
		peers = append(peers, Peer{
			Address:           p.IP,
			Port:              p.Port,
			ClientName:        p.Client,
			FlagStr:           flags,
			Progress:          p.Progress,
			RateToClient:      p.DLSpeed,
			RateToPeer:        p.UpSpeed,
			IsDownloadingFrom: strings.Contains(flags, "D"),
			IsUploadingTo:     strings.Contains(flags, "U"),
			IsEncrypted:       strings.ContainsAny(flags, "Ee"),
			IsIncoming:        strings.Contains(flags, "I"),
			IsUTP:             strings.Contains(flags, "P") || strings.Contains(strings.ToLower(p.Connection), "tp"),
		})
	}
	return peers, nil
}

var qbTrackerStatus = map[int]string{
	0: "Disabled", 1: "Not contacted", 2: "Working", 3: "Updating", 4: "Not working", 5: "Tracker error", 6: "Unreachable",
}

// GetTrackers lists a torrent's trackers, leaving out the DHT/PeX/LSD
// pseudo-entries qBittorrent includes.
func (c *QBittorrentClient) GetTrackers(id string) ([]TrackerStats, error) {
	var list []struct {
		URL           string `json:"url"`
		Status        int    `json:"status"`
		Tier          any    `json:"tier"` // "" on pseudo-entries in older versions
		NumPeers      int    `json:"num_peers"`
		NumSeeds      int    `json:"num_seeds"`
		NumLeeches    int    `json:"num_leeches"`
		NumDownloaded int    `json:"num_downloaded"`
		Msg           string `json:"msg"`
	}
	if err := c.getJSON("torrents/trackers", url.Values{"hash": {id}}, &list); err != nil {
		return nil, err
	}

	trackers := make([]TrackerStats, 0, len(list))
	for i, t := range list {
		if strings.HasPrefix(t.URL, "** [") {
			continue
		}
		tier, _ := t.Tier.(float64)
		host := t.URL
		if u, err := url.Parse(t.URL); err == nil && u.Host != "" {
			host = u.Host
		}
		result := t.Msg
		if result == "" {
			result = qbTrackerStatus[t.Status]
		}
		trackers = append(trackers, TrackerStats{
			ID:                    i,
			Announce:              t.URL,
			Host:                  host,
			Tier:                  int(tier),
			HasAnnounced:          t.Status >= 2 && t.Status != 3,
			LastAnnounceSucceeded: t.Status == 2,
			LastAnnounceResult:    result,
			LastAnnouncePeerCount: t.NumPeers,
			SeederCount:           t.NumSeeds,
			LeecherCount:          t.NumLeeches,
			DownloadCount:         t.NumDownloaded,
		})
	}
	return trackers, nil
}

// GetFiles lists a torrent's files; priority 0 ("do not download") is unwanted.
func (c *QBittorrentClient) GetFiles(id string) ([]File, error) {
	var list []struct {
		Index    *int    `json:"index"` // since Web API 2.8.2; position before that
		Name     string  `json:"name"`
		Size     int64   `json:"size"`
		Progress float64 `json:"progress"`
		Priority int     `json:"priority"`
	}
	if err := c.getJSON("torrents/files", url.Values{"hash": {id}}, &list); err != nil {
		return nil, err
	}

	files := make([]File, len(list))
	for i, f := range list {
		index := i
		if f.Index != nil {
			index = *f.Index
		}
		files[i] = File{
			Index:          index,
			Name:           f.Name,
			Length:         f.Size,
			BytesCompleted: int64(float64(f.Size) * f.Progress),
			Wanted:         f.Priority != 0,
		}
	}
	return files, nil
}

// SetSeedRatio sets a torrent's ratio limit. mode follows Transmission:
// 0 global, 1 stop at ratio, 2 seed forever. setShareLimits also needs the
// seeding-time limits, and newer versions the limit action (Web API 2.12) and
// limits mode (2.15.3), so the torrent's current values are read and sent
// back unchanged.
func (c *QBittorrentClient) SetSeedRatio(id string, ratio float64, mode int) error {
	var current []struct {
		SeedingTimeLimit         *int    `json:"seeding_time_limit"`
		InactiveSeedingTimeLimit *int    `json:"inactive_seeding_time_limit"`
		ShareLimitAction         *string `json:"share_limit_action"`
		ShareLimitsMode          *string `json:"share_limits_mode"`
	}
	if err := c.getJSON("torrents/info", url.Values{"hashes": {id}}, &current); err != nil {
		return err
	}
	if len(current) == 0 {
		return fmt.Errorf("torrent %s not found", id)
	}

	limit := strconv.FormatFloat(ratio, 'f', -1, 64)
	switch mode {
	case 0:
		limit = "-2"
	case 2:
		limit = "-1"
	}
	form := url.Values{
		"hashes":                   {id},
		"ratioLimit":               {limit},
		"seedingTimeLimit":         {"-2"},
		"inactiveSeedingTimeLimit": {"-2"},
		"shareLimitAction":         {"Default"},
		"shareLimitsMode":          {"Default"},
	}
	cur := current[0]
	if cur.SeedingTimeLimit != nil {
		form.Set("seedingTimeLimit", strconv.Itoa(*cur.SeedingTimeLimit))
	}
	if cur.InactiveSeedingTimeLimit != nil {
		form.Set("inactiveSeedingTimeLimit", strconv.Itoa(*cur.InactiveSeedingTimeLimit))
	}
	if cur.ShareLimitAction != nil {
		form.Set("shareLimitAction", *cur.ShareLimitAction)
	}
	if cur.ShareLimitsMode != nil {
		form.Set("shareLimitsMode", *cur.ShareLimitsMode)
	}
	return c.post("torrents/setShareLimits", form)
}

// SetGlobalSeedRatio sets the default ratio limit. Both keys go in one call:
// before Web API 2.11.6, max_ratio is ignored unless max_ratio_enabled is
// sent alongside it.
func (c *QBittorrentClient) SetGlobalSeedRatio(ratio float64, enabled bool) error {
	data, err := json.Marshal(map[string]any{"max_ratio": ratio, "max_ratio_enabled": enabled})
	if err != nil {
		return err
	}
	return c.post("app/setPreferences", url.Values{"json": {string(data)}})
}

// SetFilesWanted sets the given files to normal priority (wanted) or 0 (skip).
func (c *QBittorrentClient) SetFilesWanted(id string, indices []int, wanted bool) error {
	ids := make([]string, len(indices))
	for i, idx := range indices {
		ids[i] = strconv.Itoa(idx)
	}
	priority := "0"
	if wanted {
		priority = "1"
	}
	return c.post("torrents/filePrio", url.Values{"hash": {id}, "id": {strings.Join(ids, "|")}, "priority": {priority}})
}

// GetSeeding returns what the per-tracker seeding summary needs. The private
// flag only exists since qBittorrent 5.0 (as isPrivate, later "private");
// older versions report every torrent as public. "tracker" is the current working tracker, empty when none is
// working, so the magnet link's first tracker stands in.
func (c *QBittorrentClient) GetSeeding() ([]SeedTorrent, error) {
	var list []struct {
		Name        string  `json:"name"`
		State       string  `json:"state"`
		IsPrivate   bool    `json:"isPrivate"`
		Private     bool    `json:"private"`
		Progress    float64 `json:"progress"`
		Ratio       float64 `json:"ratio"`
		Uploaded    int64   `json:"uploaded"`
		Downloaded  int64   `json:"downloaded"`
		SeedingTime int64   `json:"seeding_time"`
		Tracker     string  `json:"tracker"`
		MagnetURI   string  `json:"magnet_uri"`
	}
	if err := c.getJSON("torrents/info", nil, &list); err != nil {
		return nil, err
	}

	torrents := make([]SeedTorrent, len(list))
	for i, t := range list {
		tracker := t.Tracker
		if tracker == "" {
			if u, err := url.Parse(t.MagnetURI); err == nil {
				tracker = u.Query().Get("tr")
			}
		}
		torrents[i] = SeedTorrent{
			Name:           t.Name,
			Tracker:        tracker,
			IsPrivate:      t.IsPrivate || t.Private,
			PercentDone:    t.Progress,
			Ratio:          t.Ratio,
			Uploaded:       t.Uploaded,
			Downloaded:     t.Downloaded,
			SecondsSeeding: t.SeedingTime,
			Error:          qbStateError(t.State),
		}
	}
	return torrents, nil
}
