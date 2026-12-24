package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SeedTorrent is the per-torrent data the seeding summary needs.
type SeedTorrent struct {
	Name           string
	Tracker        string // announce URL of the torrent's (first) tracker; "" if none
	IsPrivate      bool
	PercentDone    float64
	Ratio          float64 // client-side; meaningless when Downloaded is 0
	Uploaded       int64
	Downloaded     int64
	SecondsSeeding int64
	Error          string // "" when the torrent is fine
}

// TrackerRule names a tracker site and, optionally, its hit-and-run minimum
// seed time. MinSeedDays 0 means "use the default".
type TrackerRule struct {
	Name        string
	MinSeedDays float64
}

// parseTrackerRules reads TRACKER_RULES: comma-separated
// domain=Name[:minSeedDays] entries, e.g.
// "torrentleech.org=TorrentLeech:10,jumbohostpro.eu=TorrentDay:3".
// The domain is the announce host's last two labels.
func parseTrackerRules(s string) (map[string]TrackerRule, error) {
	rules := map[string]TrackerRule{}
	for _, entry := range strings.Split(s, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		domain, rest, ok := strings.Cut(entry, "=")
		domain = strings.ToLower(strings.TrimSpace(domain))
		if !ok || domain == "" {
			return nil, fmt.Errorf("tracker rule %q: want domain=Name[:days]", entry)
		}
		name, days, hasDays := strings.Cut(rest, ":")
		rule := TrackerRule{Name: strings.TrimSpace(name)}
		if rule.Name == "" {
			rule.Name = domain
		}
		if hasDays {
			d, err := strconv.ParseFloat(strings.TrimSpace(days), 64)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("tracker rule %q: minimum seed days must be a positive number", entry)
			}
			rule.MinSeedDays = d
		}
		rules[domain] = rule
	}
	return rules, nil
}

// trackerDomain turns an announce URL into the domain sites are grouped by:
// https://tracker.torrentleech.org:443/a/x -> torrentleech.org. IP hosts are
// kept whole.
func trackerDomain(announce string) string {
	u, err := url.Parse(announce)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if net.ParseIP(host) != nil {
		return host
	}
	labels := strings.Split(host, ".")
	if len(labels) > 2 {
		labels = labels[len(labels)-2:]
	}
	return strings.Join(labels, ".")
}

type seedingTotal struct {
	Count      int      `json:"count"`
	Uploaded   int64    `json:"uploaded"`
	Downloaded int64    `json:"downloaded"`
	Ratio      *float64 `json:"ratio"` // null when nothing was downloaded
}

type seedingSite struct {
	seedingTotal
	Site    string `json:"site"`
	Private bool   `json:"private"`
	Low     int    `json:"low"` // torrents below ratio 1.0
}

type owedSeed struct {
	Name     string  `json:"name"`
	Site     string  `json:"site"`
	Ratio    float64 `json:"ratio"`
	MinDays  float64 `json:"minDays"`
	DaysLeft float64 `json:"daysLeft"`
}

type seedError struct {
	Name  string `json:"name"`
	Site  string `json:"site"`
	Error string `json:"error"`
}

// SeedingSummary is the /api/seeding payload.
type SeedingSummary struct {
	Total    seedingTotal  `json:"total"`
	Sites    []seedingSite `json:"sites"`
	MustSeed []owedSeed    `json:"mustSeed"`
	Errors   []seedError   `json:"errors"`
}

func ratioOf(up, down int64) *float64 {
	if down == 0 {
		return nil
	}
	r := float64(up) / float64(down)
	return &r
}

// siteFor names the site an announce URL belongs to, with its rule (zero if
// it has none).
func siteFor(announce string, rules map[string]TrackerRule) (string, TrackerRule) {
	domain := trackerDomain(announce)
	if domain == "" {
		return "no tracker", TrackerRule{}
	}
	if rule, ok := rules[domain]; ok {
		return rule.Name, rule
	}
	return domain, TrackerRule{}
}

// owesSeeding reports whether a private torrent is complete but has neither
// reached ratio 1.0 nor been seeded for minDays.
func owesSeeding(t *SeedTorrent, belowOne bool, minDays float64) bool {
	return t.IsPrivate && t.PercentDone >= 1 && belowOne && float64(t.SecondsSeeding) < minDays*86400
}

// sortSites puts private trackers first, then sorts by upload volume.
func sortSites(sites []seedingSite) {
	sort.Slice(sites, func(i, j int) bool {
		a, b := sites[i], sites[j]
		if a.Private != b.Private {
			return a.Private
		}
		if a.Uploaded != b.Uploaded {
			return a.Uploaded > b.Uploaded
		}
		return a.Site < b.Site
	})
}

// summarizeSeeding groups torrents by tracker site and lists private torrents
// still owed seeding: complete, below ratio 1.0, and inside the site's minimum
// seed time. Reaching either clears the obligation.
func summarizeSeeding(torrents []SeedTorrent, rules map[string]TrackerRule, defaultDays float64) SeedingSummary {
	sum := SeedingSummary{Sites: []seedingSite{}, MustSeed: []owedSeed{}, Errors: []seedError{}}
	sites := map[string]*seedingSite{}

	for i := range torrents {
		t := &torrents[i]
		site, rule := siteFor(t.Tracker, rules)

		s := sites[site]
		if s == nil {
			s = &seedingSite{Site: site}
			sites[site] = s
		}
		s.Count++
		s.Uploaded += t.Uploaded
		s.Downloaded += t.Downloaded
		s.Private = s.Private || t.IsPrivate
		// With nothing downloaded (e.g. a cross-seed) there's no ratio to
		// speak of, and no hit-and-run obligation. Transmission reports that
		// as a negative ratio, qBittorrent as 0, so test the bytes instead.
		belowOne := t.Downloaded > 0 && t.Ratio < 1
		if belowOne {
			s.Low++
		}

		sum.Total.Count++
		sum.Total.Uploaded += t.Uploaded
		sum.Total.Downloaded += t.Downloaded

		if t.Error != "" {
			sum.Errors = append(sum.Errors, seedError{Name: t.Name, Site: site, Error: t.Error})
		}

		minDays := rule.MinSeedDays
		if minDays == 0 {
			minDays = defaultDays
		}
		if owesSeeding(t, belowOne, minDays) {
			sum.MustSeed = append(sum.MustSeed, owedSeed{
				Name: t.Name, Site: site, Ratio: t.Ratio, MinDays: minDays,
				DaysLeft: minDays - float64(t.SecondsSeeding)/86400,
			})
		}
	}

	for _, s := range sites {
		s.Ratio = ratioOf(s.Uploaded, s.Downloaded)
		sum.Sites = append(sum.Sites, *s)
	}
	sum.Total.Ratio = ratioOf(sum.Total.Uploaded, sum.Total.Downloaded)

	sortSites(sum.Sites)
	sort.Slice(sum.MustSeed, func(i, j int) bool { return sum.MustSeed[i].DaysLeft < sum.MustSeed[j].DaysLeft })
	return sum
}

// seedingConfig holds the tracker rules and a 60s cache of the summary, which
// needs a heavier torrent query than the live stream.
type seedingConfig struct {
	rules       map[string]TrackerRule
	defaultDays float64

	mu     sync.Mutex
	cached *SeedingSummary
	at     time.Time
}

func (s *Server) handleSeeding(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	c := &s.seeding

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached == nil || time.Since(c.at) >= 60*time.Second {
		torrents, err := s.client.GetSeeding()
		if err != nil {
			if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
				log.Printf("Failed to encode error response: %v", encErr)
			}
			return
		}
		sum := summarizeSeeding(torrents, c.rules, c.defaultDays)
		c.cached, c.at = &sum, time.Now()
	}
	if err := json.NewEncoder(w).Encode(c.cached); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}
