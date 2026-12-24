package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
)

func TestParseTrackerRules(t *testing.T) {
	got, err := parseTrackerRules(" torrentleech.org=TorrentLeech:10, Jumbohostpro.eu=TorrentDay:3 ,seedcore.net=SeedCore,example.org=,")
	if err != nil {
		t.Fatalf("parseTrackerRules: %v", err)
	}
	want := map[string]TrackerRule{
		"torrentleech.org": {Name: "TorrentLeech", MinSeedDays: 10},
		"jumbohostpro.eu":  {Name: "TorrentDay", MinSeedDays: 3},
		"seedcore.net":     {Name: "SeedCore"},
		"example.org":      {Name: "example.org"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rules = %+v, want %+v", got, want)
	}

	for _, bad := range []string{"no-equals", "=Name", "a.org=A:soon", "a.org=A:0", "a.org=A:-1"} {
		if _, err := parseTrackerRules(bad); err == nil {
			t.Errorf("parseTrackerRules(%q): want an error", bad)
		}
	}
	if rules, err := parseTrackerRules(""); err != nil || len(rules) != 0 {
		t.Errorf("empty: rules %v, err %v; want none", rules, err)
	}
}

func TestTrackerDomain(t *testing.T) {
	for in, want := range map[string]string{
		"https://tracker.torrentleech.org:443/a/key/announce": "torrentleech.org",
		"udp://Open.Example.COM:1337":                         "example.com",
		"http://example.org/announce":                         "example.org",
		"http://127.0.0.1:1/announce":                         "127.0.0.1",
		"":                                                    "",
		"not a url":                                           "",
	} {
		if got := trackerDomain(in); got != want {
			t.Errorf("trackerDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func f64(v float64) *float64 { return &v }

func TestSummarizeSeeding(t *testing.T) {
	const day = 86400
	rules := map[string]TrackerRule{"torrentleech.org": {Name: "TorrentLeech", MinSeedDays: 10}, "seedcore.net": {Name: "SeedCore"}}
	torrents := []SeedTorrent{
		// Owed: private, complete, below 1.0, 2 of 10 days seeded.
		{Name: "tl-owed", Tracker: "https://tracker.torrentleech.org/a", IsPrivate: true, PercentDone: 1, Ratio: 0.5, Uploaded: 50, Downloaded: 100, SecondsSeeding: 2 * day},
		// Clear: past the minimum seed time.
		{Name: "tl-done", Tracker: "https://tracker.torrentleech.org/a", IsPrivate: true, PercentDone: 1, Ratio: 0.2, Uploaded: 20, Downloaded: 100, SecondsSeeding: 11 * day},
		// SeedCore has no days of its own, so the default (3) applies: owed.
		{Name: "sc-owed", Tracker: "https://seedcore.net/announce", IsPrivate: true, PercentDone: 1, Ratio: 0.9, Uploaded: 90, Downloaded: 100, SecondsSeeding: day},
		// Not complete: not owed yet, but below 1.0.
		{Name: "sc-partial", Tracker: "https://seedcore.net/announce", IsPrivate: true, PercentDone: 0.5, Ratio: 0, Downloaded: 50},
		// Public, below 1.0: never owed. Has an error.
		{Name: "pub", Tracker: "udp://tracker.opentrackr.org:1337/announce", PercentDone: 1, Ratio: 0.1, Uploaded: 1000, Downloaded: 10000, Error: "Tracker gave HTTP 404"},
		// Nothing downloaded: not "below 1.0" and not owed, whether the client
		// reports that as ratio -1 (Transmission) or 0 (qBittorrent).
		{Name: "added-complete", Tracker: "https://seedcore.net/announce", IsPrivate: true, PercentDone: 1, Ratio: -1},
		{Name: "cross-seed", Tracker: "https://seedcore.net/announce", IsPrivate: true, PercentDone: 1, Ratio: 0},
		{Name: "trackerless"},
	}

	got := summarizeSeeding(torrents, rules, 3)

	wantTotal := seedingTotal{Count: 8, Uploaded: 1160, Downloaded: 10350, Ratio: f64(1160.0 / 10350)}
	if !reflect.DeepEqual(got.Total, wantTotal) {
		t.Errorf("total = %+v, want %+v", got.Total, wantTotal)
	}

	wantSites := []seedingSite{
		{Site: "SeedCore", Private: true, Low: 2, seedingTotal: seedingTotal{Count: 4, Uploaded: 90, Downloaded: 150, Ratio: f64(90.0 / 150)}},
		{Site: "TorrentLeech", Private: true, Low: 2, seedingTotal: seedingTotal{Count: 2, Uploaded: 70, Downloaded: 200, Ratio: f64(70.0 / 200)}},
		{Site: "opentrackr.org", Low: 1, seedingTotal: seedingTotal{Count: 1, Uploaded: 1000, Downloaded: 10000, Ratio: f64(0.1)}},
		{Site: "no tracker", seedingTotal: seedingTotal{Count: 1}},
	}
	if !reflect.DeepEqual(got.Sites, wantSites) {
		t.Errorf("sites =\n%+v\nwant\n%+v", got.Sites, wantSites)
	}

	wantOwed := []owedSeed{
		{Name: "sc-owed", Site: "SeedCore", Ratio: 0.9, MinDays: 3, DaysLeft: 2},
		{Name: "tl-owed", Site: "TorrentLeech", Ratio: 0.5, MinDays: 10, DaysLeft: 8},
	}
	if !reflect.DeepEqual(got.MustSeed, wantOwed) {
		t.Errorf("mustSeed = %+v, want %+v", got.MustSeed, wantOwed)
	}

	wantErrors := []seedError{{Name: "pub", Site: "opentrackr.org", Error: "Tracker gave HTTP 404"}}
	if !reflect.DeepEqual(got.Errors, wantErrors) {
		t.Errorf("errors = %+v, want %+v", got.Errors, wantErrors)
	}
}

func TestTransmissionGetSeeding(t *testing.T) {
	f, client := newFakeTransmission(t)
	f.replies["torrent-get"] = map[string]any{"torrents": []any{
		map[string]any{"name": "a", "isPrivate": true, "percentDone": 1, "uploadRatio": 0.5, "uploadedEver": 5,
			"downloadedEver": 10, "secondsSeeding": 60, "error": 2, "errorString": "unregistered torrent",
			"trackers": []any{map[string]any{"announce": "https://t.example.org/a"}, map[string]any{"announce": "https://backup.example.org/a"}}},
		map[string]any{"name": "b", "trackers": []any{}},
	}}

	got, err := client.GetSeeding()
	if err != nil {
		t.Fatalf("GetSeeding: %v", err)
	}
	want := []SeedTorrent{
		{Name: "a", Tracker: "https://t.example.org/a", IsPrivate: true, PercentDone: 1, Ratio: 0.5, Uploaded: 5,
			Downloaded: 10, SecondsSeeding: 60, Error: "unregistered torrent"},
		{Name: "b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("torrents = %+v, want %+v", got, want)
	}
	args, _ := f.lastCall(t).Arguments.(map[string]any)
	if fields, _ := args["fields"].([]any); !slices.Contains(fields, any("trackers")) {
		t.Errorf("fields = %v, want trackers requested", args["fields"])
	}
}

func TestQBittorrentGetSeeding(t *testing.T) {
	f, client := newFakeQBittorrent(t)
	f.reply("torrents/info", []map[string]any{
		{"name": "a", "state": "stalledUP", "isPrivate": true, "progress": 1, "ratio": 0.4, "uploaded": 4,
			"downloaded": 10, "seeding_time": 120, "tracker": "https://t.example.org/a"},
		// No working tracker: fall back to the magnet's first tr. Newer
		// versions call the private flag "private".
		{"name": "b", "state": "missingFiles", "tracker": "", "private": true,
			"magnet_uri": "magnet:?xt=urn:btih:bb&tr=https%3A%2F%2Fone.example.org%2Fa&tr=https%3A%2F%2Ftwo.example.org%2Fa"},
	})

	got, err := client.GetSeeding()
	if err != nil {
		t.Fatalf("GetSeeding: %v", err)
	}
	want := []SeedTorrent{
		{Name: "a", Tracker: "https://t.example.org/a", IsPrivate: true, PercentDone: 1, Ratio: 0.4, Uploaded: 4, Downloaded: 10, SecondsSeeding: 120},
		{Name: "b", Tracker: "https://one.example.org/a", IsPrivate: true, Error: "Torrent data files are missing"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("torrents = %+v, want %+v", got, want)
	}
}

func TestHandleSeedingCachesSummary(t *testing.T) {
	f, client := newFakeTransmission(t)
	f.replies["torrent-get"] = map[string]any{"torrents": []any{map[string]any{"name": "a", "uploadedEver": 3, "downloadedEver": 6}}}
	s := NewServer(client)

	for range 2 {
		rec := httptest.NewRecorder()
		s.handleSeeding(rec, httptest.NewRequest(http.MethodGet, "/api/seeding", nil))
		var got SeedingSummary
		if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if got.Total.Count != 1 || got.Total.Ratio == nil || *got.Total.Ratio != 0.5 {
			t.Errorf("total = %+v, want 1 torrent at ratio 0.5", got.Total)
		}
	}
	if n := f.callCount(); n != 1 {
		t.Errorf("RPC calls = %d, want 1 (second request served from cache)", n)
	}
}
