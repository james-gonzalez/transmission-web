package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// fakeQBittorrent is a stand-in qBittorrent Web API. Every endpoint but
// auth/login demands the session cookie handed out by a successful login.
type fakeQBittorrent struct {
	t        *testing.T
	password string
	routes   map[string]func(w http.ResponseWriter, form url.Values)

	mu     sync.Mutex
	logins int
	calls  []qbCall
}

type qbCall struct {
	Path string
	Form url.Values
}

func newFakeQBittorrent(t *testing.T) (*fakeQBittorrent, *QBittorrentClient) {
	t.Helper()
	f := &fakeQBittorrent{t: t, password: "secret", routes: map[string]func(http.ResponseWriter, url.Values){}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, NewQBittorrentClient(srv.URL+"/", "admin", "secret")
}

// reply registers a JSON (or, for a string, plain text) reply for path.
func (f *fakeQBittorrent) reply(path string, v any) {
	f.routes[path] = func(w http.ResponseWriter, _ url.Values) {
		if s, ok := v.(string); ok {
			_, _ = io.WriteString(w, s)
			return
		}
		if err := json.NewEncoder(w).Encode(v); err != nil {
			f.t.Errorf("fake qbittorrent: encode %s: %v", path, err)
		}
	}
}

func (f *fakeQBittorrent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v2/")
	if err := r.ParseMultipartForm(1 << 20); err != nil && err != http.ErrNotMultipart {
		f.t.Errorf("fake qbittorrent: parse form: %v", err)
	}

	if path == "auth/login" {
		f.mu.Lock()
		f.logins++
		f.mu.Unlock()
		if r.PostForm.Get("username") != "admin" || r.PostForm.Get("password") != f.password {
			_, _ = io.WriteString(w, "Fails.") // pre-5.2 behaviour
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "SID", Value: "s1", Path: "/"})
		_, _ = io.WriteString(w, "Ok.")
		return
	}
	if c, err := r.Cookie("SID"); err != nil || c.Value != "s1" {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	form := r.Form
	if r.MultipartForm != nil {
		form = url.Values(r.MultipartForm.Value)
	}
	f.mu.Lock()
	f.calls = append(f.calls, qbCall{Path: path, Form: form})
	f.mu.Unlock()

	if h, ok := f.routes[path]; ok {
		h(w, form)
		return
	}
	if r.Method == http.MethodPost {
		return // a bare 200, like most qBittorrent actions
	}
	http.NotFound(w, r)
}

func (f *fakeQBittorrent) callsTo(path string) []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []url.Values
	for _, c := range f.calls {
		if c.Path == path {
			out = append(out, c.Form)
		}
	}
	return out
}

func TestQBittorrentLogsInOnForbidden(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	f.reply("torrents/info", []any{})

	for range 2 {
		if _, err := client.GetTorrents(); err != nil {
			t.Fatalf("GetTorrents: %v", err)
		}
	}
	if f.logins != 1 {
		t.Errorf("logins = %d, want 1 (cookie reused after the first)", f.logins)
	}

	_, bad := newFakeQBittorrent(t)
	bad.pass = "wrong"
	if _, err := bad.GetTorrents(); err == nil || !strings.Contains(err.Error(), "login failed") {
		t.Errorf("err = %v, want login failure", err)
	}
}

func TestQBittorrentGetTorrentsMapsFields(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	f.reply("torrents/info", []map[string]any{
		{"hash": "aa", "name": "dl", "state": "stalledDL", "progress": 0.5, "dlspeed": 10, "upspeed": 2,
			"ratio": 0.1, "size": 100, "downloaded": 50, "uploaded": 5, "num_seeds": 3, "num_leechs": 4,
			"eta": 60, "added_on": 1700000000, "ratio_limit": -2},
		{"hash": "bb", "name": "seed", "state": "stoppedUP", "progress": 1, "eta": qbETAUnknown, "ratio_limit": 1.5},
		{"hash": "cc", "name": "broken", "state": "missingFiles", "ratio_limit": -1},
		{"hash": "dd", "name": "moving", "state": "moving", "progress": 1, "ratio_limit": -2},
	})

	got, err := client.GetTorrents()
	if err != nil {
		t.Fatalf("GetTorrents: %v", err)
	}
	want := []Torrent{
		{ID: "aa", Name: "dl", Status: 4, PercentDone: 0.5, RateDownload: 10, RateUpload: 2, UploadRatio: 0.1,
			SizeWhenDone: 100, DownloadedEver: 50, UploadedEver: 5, PeersConnected: 7, ETA: 60, AddedDate: 1700000000},
		{ID: "bb", Name: "seed", Status: 0, PercentDone: 1, ETA: -1, SeedRatioMode: 1, SeedRatioLimit: 1.5},
		{ID: "cc", Name: "broken", Status: 0, SeedRatioMode: 2, Error: 3, ErrorString: "Torrent data files are missing"},
		{ID: "dd", Name: "moving", Status: 6, PercentDone: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("torrents =\n%+v\nwant\n%+v", got, want)
	}
}

func TestQBittorrentStartFallsBackToResume(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	f.routes["torrents/start"] = func(w http.ResponseWriter, _ url.Values) { w.WriteHeader(http.StatusNotFound) } // qBittorrent 4.x

	if err := client.StartTorrent("aa"); err != nil {
		t.Fatalf("StartTorrent: %v", err)
	}
	if calls := f.callsTo("torrents/resume"); len(calls) != 1 || calls[0].Get("hashes") != "aa" {
		t.Errorf("resume calls = %v, want one for aa", calls)
	}

	// Other errors are not retried under the old name.
	f.routes["torrents/stop"] = func(w http.ResponseWriter, _ url.Values) { w.WriteHeader(http.StatusInternalServerError) }
	if err := client.StopTorrent("aa"); err == nil {
		t.Error("StopTorrent: want the 500 reported")
	}
	if n := len(f.callsTo("torrents/pause")); n != 0 {
		t.Errorf("pause calls = %d, want 0", n)
	}
}

func TestQBittorrentSessionStatsFollowIncrementalSync(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	replies := []map[string]any{
		{"rid": 1, "full_update": true,
			"torrents": map[string]any{
				"aa": map[string]any{"state": "downloading"},
				"bb": map[string]any{"state": "stoppedUP"},
				"cc": map[string]any{"state": "stalledUP"},
			},
			"server_state": map[string]any{"dl_info_speed": 100, "up_info_speed": 5, "dl_info_data": 1000,
				"up_info_data": 50, "alltime_dl": 9000, "alltime_ul": 800, "free_space_on_disk": 123}}, //nolint:misspell // qBittorrent field names
		// Partial: cc starts uploading, bb goes away, only one server field changes.
		{"rid": 2, "torrents": map[string]any{"cc": map[string]any{"state": "uploading"}},
			"torrents_removed": []string{"bb"}, "server_state": map[string]any{"dl_info_speed": 7}},
	}
	f.routes["sync/maindata"] = func(w http.ResponseWriter, form url.Values) {
		rid := form.Get("rid")
		_ = json.NewEncoder(w).Encode(replies[map[string]int{"0": 0, "1": 1}[rid]])
	}

	first, err := client.GetSessionStats()
	if err != nil {
		t.Fatalf("GetSessionStats: %v", err)
	}
	if first.TorrentCount != 3 || first.ActiveTorrentCount != 1 || first.PausedTorrentCount != 1 {
		t.Errorf("first counts = %+v, want 3 total, 1 active, 1 paused", first)
	}

	second, err := client.GetSessionStats()
	if err != nil {
		t.Fatalf("GetSessionStats: %v", err)
	}
	want := &SessionStats{
		ActiveTorrentCount: 2, TorrentCount: 2, DownloadSpeed: 7, UploadSpeed: 5,
		CurrentStats:    StatsDetail{DownloadedBytes: 1000, UploadedBytes: 50},
		CumulativeStats: StatsDetail{DownloadedBytes: 9000, UploadedBytes: 800},
	}
	if !reflect.DeepEqual(second, want) {
		t.Errorf("second = %+v, want %+v", second, want)
	}

	fs, err := client.GetFreeSpace("/downloads")
	if err != nil || fs.SizeBytes != 123 {
		t.Errorf("free space = %+v, %v; want 123 bytes", fs, err)
	}
}

func TestQBittorrentSetSeedRatioKeepsTimeLimits(t *testing.T) {
	tests := []struct {
		mode      int
		wantLimit string
	}{{0, "-2"}, {1, "1.5"}, {2, "-1"}}
	for _, tt := range tests {
		f, client := newFakeQBittorrent(t)
		f.reply("torrents/info", []map[string]any{{"seeding_time_limit": 60, "inactive_seeding_time_limit": -1, "share_limit_action": "Remove", "share_limits_mode": "MatchAll"}})

		if err := client.SetSeedRatio("aa", 1.5, tt.mode); err != nil {
			t.Fatalf("SetSeedRatio: %v", err)
		}
		calls := f.callsTo("torrents/setShareLimits")
		want := url.Values{"hashes": {"aa"}, "ratioLimit": {tt.wantLimit}, "seedingTimeLimit": {"60"},
			"inactiveSeedingTimeLimit": {"-1"}, "shareLimitAction": {"Remove"}, "shareLimitsMode": {"MatchAll"}}
		if len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
			t.Errorf("mode %d: setShareLimits = %v, want %v", tt.mode, calls, want)
		}
	}
}

func TestQBittorrentSetGlobalSeedRatioSendsBothPrefsTogether(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	if err := client.SetGlobalSeedRatio(2, false); err != nil {
		t.Fatalf("SetGlobalSeedRatio: %v", err)
	}
	calls := f.callsTo("app/setPreferences")
	got := make([]string, 0, len(calls))
	for _, c := range calls {
		got = append(got, c.Get("json"))
	}
	want := []string{`{"max_ratio":2,"max_ratio_enabled":false}`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("setPreferences = %v, want %v", got, want)
	}
}

func TestQBittorrentDetails(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	f.reply("torrents/files", []map[string]any{
		{"index": 0, "name": "a.mkv", "size": 100, "progress": 0.5, "priority": 1},
		{"index": 1, "name": "b.nfo", "size": 10, "progress": 0, "priority": 0},
	})
	f.reply("torrents/trackers", []map[string]any{
		{"url": "** [DHT] **", "status": 2, "tier": ""},
		{"url": "https://tracker.example:443/announce", "status": 2, "tier": 0, "num_seeds": 5, "num_leeches": 1, "msg": ""},
	})
	f.reply("sync/torrentPeers", map[string]any{"peers": map[string]any{
		"10.0.0.2:6881": map[string]any{"ip": "10.0.0.2", "port": 6881, "client": "qB", "flags": "D E P", "dl_speed": 9},
		"10.0.0.1:6881": map[string]any{"ip": "10.0.0.1", "port": 6881, "client": "TR", "flags": "U I", "connection": "BT"},
	}})

	files, err := client.GetFiles("aa")
	if err != nil {
		t.Fatalf("GetFiles: %v", err)
	}
	wantFiles := []File{
		{Index: 0, Name: "a.mkv", Length: 100, BytesCompleted: 50, Wanted: true},
		{Index: 1, Name: "b.nfo", Length: 10, Wanted: false},
	}
	if !reflect.DeepEqual(files, wantFiles) {
		t.Errorf("files = %+v, want %+v", files, wantFiles)
	}

	trackers, err := client.GetTrackers("aa")
	if err != nil {
		t.Fatalf("GetTrackers: %v", err)
	}
	if len(trackers) != 1 || trackers[0].Host != "tracker.example:443" || trackers[0].LastAnnounceResult != "Working" ||
		!trackers[0].LastAnnounceSucceeded || trackers[0].SeederCount != 5 {
		t.Errorf("trackers = %+v, want the one real tracker, working", trackers)
	}

	peers, err := client.GetPeers("aa")
	if err != nil {
		t.Fatalf("GetPeers: %v", err)
	}
	if len(peers) != 2 || peers[0].Address != "10.0.0.1" || !peers[0].IsIncoming || !peers[0].IsUploadingTo ||
		peers[1].FlagStr != "DEP" || !peers[1].IsEncrypted || !peers[1].IsUTP || peers[1].RateToClient != 9 {
		t.Errorf("peers = %+v, want two, sorted by address, flags mapped", peers)
	}

	if err := client.SetFilesWanted("aa", []int{0, 1}, false); err != nil {
		t.Fatalf("SetFilesWanted: %v", err)
	}
	want := url.Values{"hash": {"aa"}, "id": {"0|1"}, "priority": {"0"}}
	if calls := f.callsTo("torrents/filePrio"); len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Errorf("filePrio = %v, want %v", calls, want)
	}
}

func TestQBittorrentAddTorrent(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	if err := client.AddTorrent("magnet:?xt=urn:btih:abc", nil); err != nil {
		t.Fatalf("AddTorrent magnet: %v", err)
	}
	if calls := f.callsTo("torrents/add"); len(calls) != 1 || calls[0].Get("urls") != "magnet:?xt=urn:btih:abc" {
		t.Errorf("add calls = %v, want the magnet in urls", calls)
	}

	for _, reply := range []any{"Fails.", map[string]int{"success_count": 0, "failure_count": 1}} {
		f.reply("torrents/add", reply)
		if err := client.AddTorrent("", []byte("d4:infoe")); err == nil {
			t.Errorf("AddTorrent: want an error when qBittorrent answers %v", reply)
		}
	}
}

func TestServerReportsUnknownPortForQBittorrent(t *testing.T) {
	_, client := newFakeQBittorrent(t)
	if got := NewServer(client).cachedPortOpen(); got != nil {
		t.Errorf("portOpen = %v, want nil (unknown)", *got)
	}
}
