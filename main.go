package main

import (
	"compress/gzip"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed frontend/dist
var frontendFS embed.FS

// Version is set during build time via ldflags
var Version = "dev"

// Config holds application configuration
type Config struct {
	Client           string // "transmission" (default) or "qbittorrent"
	TransmissionURL  string
	TransmissionUser string
	TransmissionPass string
	QBittorrentURL   string
	QBittorrentUser  string
	QBittorrentPass  string
	ListenAddr       string
	TrackerRules     string
	MinSeedDays      string
}

// Backend is a torrent daemon the web UI can drive. Every implementation
// speaks the JSON shapes below (which follow Transmission's RPC), so the
// frontend doesn't care which daemon is behind it. Torrent IDs are info-hash
// strings.
type Backend interface {
	GetTorrents() ([]Torrent, error)
	GetSessionStats() (*SessionStats, error)
	GetSessionInfo() (*SessionInfo, error)
	TestPort() (bool, error)
	GetFreeSpace(path string) (*FreeSpace, error)
	GetDownloadDir() (string, error)
	AddTorrent(magnetOrURL string, torrentData []byte) error
	StartTorrent(id string) error
	StopTorrent(id string) error
	ReannounceTorrent(id string) error
	ReannounceAll() error
	RemoveTorrent(id string, deleteData bool) error
	GetPeers(id string) ([]Peer, error)
	GetTrackers(id string) ([]TrackerStats, error)
	GetFiles(id string) ([]File, error)
	SetSeedRatio(id string, ratio float64, mode int) error
	SetGlobalSeedRatio(ratio float64, enabled bool) error
	SetFilesWanted(id string, indices []int, wanted bool) error
	GetSeeding() ([]SeedTorrent, error)
}

// TransmissionClient handles communication with Transmission RPC
type TransmissionClient struct {
	url       string
	user      string
	pass      string
	sessionID string
	mu        sync.RWMutex
	client    *http.Client
}

// RPC request/response structures
type RPCRequest struct {
	Method    string      `json:"method"`
	Arguments interface{} `json:"arguments,omitempty"`
}

type RPCResponse struct {
	Result    string          `json:"result"`
	Arguments json.RawMessage `json:"arguments"`
}

type Torrent struct {
	SeedRatioLimit float64 `json:"seedRatioLimit"`
	SeedRatioMode  int     `json:"seedRatioMode"`
	ID             string  `json:"id"` // info hash
	Name           string  `json:"name"`
	Status         int     `json:"status"`
	PercentDone    float64 `json:"percentDone"`
	RateDownload   int64   `json:"rateDownload"`
	RateUpload     int64   `json:"rateUpload"`
	UploadRatio    float64 `json:"uploadRatio"`
	SizeWhenDone   int64   `json:"sizeWhenDone"`
	DownloadedEver int64   `json:"downloadedEver"`
	UploadedEver   int64   `json:"uploadedEver"`
	PeersConnected int     `json:"peersConnected"`
	ETA            int     `json:"eta"`
	Error          int     `json:"error"`
	ErrorString    string  `json:"errorString"`
	AddedDate      int64   `json:"addedDate"`
}

type SessionStats struct {
	ActiveTorrentCount int         `json:"activeTorrentCount"`
	PausedTorrentCount int         `json:"pausedTorrentCount"`
	TorrentCount       int         `json:"torrentCount"`
	DownloadSpeed      int64       `json:"downloadSpeed"`
	UploadSpeed        int64       `json:"uploadSpeed"`
	CurrentStats       StatsDetail `json:"current-stats"`
	CumulativeStats    StatsDetail `json:"cumulative-stats"`
}

type StatsDetail struct {
	UploadedBytes   int64 `json:"uploadedBytes"`
	DownloadedBytes int64 `json:"downloadedBytes"`
	FilesAdded      int   `json:"filesAdded"`
	SessionCount    int   `json:"sessionCount"`
	SecondsActive   int   `json:"secondsActive"`
}

type SessionInfo struct {
	Version          string  `json:"version"`
	RPCVersion       int     `json:"rpc-version"`
	DownloadDir      string  `json:"download-dir"`
	PeerPort         int     `json:"peer-port"`
	SeedRatioLimit   float64 `json:"seedRatioLimit"`
	SeedRatioLimited bool    `json:"seedRatioLimited"`
}

type PortTest struct {
	PortIsOpen bool `json:"port-is-open"`
}

type Peer struct {
	Address            string  `json:"address"`
	ClientName         string  `json:"clientName"`
	ClientIsChoked     bool    `json:"clientIsChoked"`
	ClientIsInterested bool    `json:"clientIsInterested"`
	FlagStr            string  `json:"flagStr"`
	IsDownloadingFrom  bool    `json:"isDownloadingFrom"`
	IsEncrypted        bool    `json:"isEncrypted"`
	IsIncoming         bool    `json:"isIncoming"`
	IsUploadingTo      bool    `json:"isUploadingTo"`
	IsUTP              bool    `json:"isUTP"`
	PeerIsChoked       bool    `json:"peerIsChoked"`
	PeerIsInterested   bool    `json:"peerIsInterested"`
	Port               int     `json:"port"`
	Progress           float64 `json:"progress"`
	RateToClient       int64   `json:"rateToClient"`
	RateToPeer         int64   `json:"rateToPeer"`
}

type TorrentPeers struct {
	Torrents []struct {
		ID    int    `json:"id"`
		Peers []Peer `json:"peers"`
	} `json:"torrents"`
}

type TrackerStats struct {
	Announce              string `json:"announce"`
	AnnounceState         int    `json:"announceState"`
	DownloadCount         int    `json:"downloadCount"`
	HasAnnounced          bool   `json:"hasAnnounced"`
	HasScraped            bool   `json:"hasScraped"`
	Host                  string `json:"host"`
	ID                    int    `json:"id"`
	IsBackup              bool   `json:"isBackup"`
	LastAnnouncePeerCount int    `json:"lastAnnouncePeerCount"`
	LastAnnounceResult    string `json:"lastAnnounceResult"`
	LastAnnounceStartTime int64  `json:"lastAnnounceStartTime"`
	LastAnnounceSucceeded bool   `json:"lastAnnounceSucceeded"`
	LastAnnounceTime      int64  `json:"lastAnnounceTime"`
	LastScrapeResult      string `json:"lastScrapeResult"`
	LastScrapeStartTime   int64  `json:"lastScrapeStartTime"`
	LastScrapeSucceeded   bool   `json:"lastScrapeSucceeded"`
	LastScrapeTime        int64  `json:"lastScrapeTime"`
	LeecherCount          int    `json:"leecherCount"`
	NextAnnounceTime      int64  `json:"nextAnnounceTime"`
	NextScrapeTime        int64  `json:"nextScrapeTime"`
	Scrape                string `json:"scrape"`
	ScrapeState           int    `json:"scrapeState"`
	SeederCount           int    `json:"seederCount"`
	Tier                  int    `json:"tier"`
}

type TorrentTrackers struct {
	Torrents []struct {
		ID           int            `json:"id"`
		TrackerStats []TrackerStats `json:"trackerStats"`
	} `json:"torrents"`
}

type File struct {
	Index          int    `json:"index"`
	Name           string `json:"name"`
	Length         int64  `json:"length"`
	BytesCompleted int64  `json:"bytesCompleted"`
	Wanted         bool   `json:"wanted"`
}

type FreeSpace struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size-bytes"`
	TotalSize int64  `json:"total_size"`
}

func NewTransmissionClient(url, user, pass string) *TransmissionClient {
	return &TransmissionClient{
		url:    url,
		user:   user,
		pass:   pass,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (c *TransmissionClient) doRequest(req *RPCRequest) (*RPCResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		c.mu.RLock()
		sessionID := c.sessionID
		c.mu.RUnlock()

		httpReq, err := http.NewRequestWithContext(context.Background(), "POST", c.url, strings.NewReader(string(body)))
		if err != nil {
			return nil, err
		}

		httpReq.Header.Set("Content-Type", "application/json")
		if c.user != "" {
			auth := base64.StdEncoding.EncodeToString([]byte(c.user + ":" + c.pass))
			httpReq.Header.Set("Authorization", "Basic "+auth)
		}
		if sessionID != "" {
			httpReq.Header.Set("X-Transmission-Session-Id", sessionID)
		}

		resp, err := c.client.Do(httpReq)
		if err != nil {
			return nil, err
		}

		// Handle 409 - need to get new session ID
		if resp.StatusCode == 409 {
			newSessionID := resp.Header.Get("X-Transmission-Session-Id")
			c.mu.Lock()
			c.sessionID = newSessionID
			c.mu.Unlock()
			resp.Body.Close()
			continue // Retry with new session ID
		}

		if resp.StatusCode != 200 {
			resp.Body.Close()
			return nil, fmt.Errorf("HTTP error: %d", resp.StatusCode)
		}

		var rpcResp RPCResponse
		decodeErr := json.NewDecoder(resp.Body).Decode(&rpcResp)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, decodeErr
		}

		if rpcResp.Result != "success" {
			return nil, fmt.Errorf("RPC error: %s", rpcResp.Result)
		}

		return &rpcResp, nil
	}

	return nil, fmt.Errorf("session ID negotiation failed after retries")
}

func (c *TransmissionClient) GetTorrents() ([]Torrent, error) {
	req := &RPCRequest{
		Method: "torrent-get",
		Arguments: map[string]interface{}{
			"fields": []string{
				"hashString", "name", "status", "percentDone", "rateDownload", "rateUpload",
				"uploadRatio", "sizeWhenDone", "downloadedEver", "uploadedEver",
				"peersConnected", "eta", "error", "errorString", "addedDate",
				"seedRatioLimit", "seedRatioMode",
			},
		},
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	// Transmission's numeric id is per-session; the hash is what we expose as
	// the ID, and Transmission accepts it anywhere "ids" is taken.
	var list struct {
		Torrents []struct {
			Torrent
			HashString string `json:"hashString"`
		} `json:"torrents"`
	}
	if err := json.Unmarshal(resp.Arguments, &list); err != nil {
		return nil, err
	}

	torrents := make([]Torrent, len(list.Torrents))
	for i, t := range list.Torrents {
		torrents[i] = t.Torrent
		torrents[i].ID = t.HashString
	}
	return torrents, nil
}

func (c *TransmissionClient) GetSessionStats() (*SessionStats, error) {
	req := &RPCRequest{Method: "session-stats"}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var stats SessionStats
	if err := json.Unmarshal(resp.Arguments, &stats); err != nil {
		return nil, err
	}

	return &stats, nil
}

// GetSessionInfo returns daemon-level info (version, RPC version, download dir,
// peer port) from session-get for the stats panel.
func (c *TransmissionClient) GetSessionInfo() (*SessionInfo, error) {
	req := &RPCRequest{
		Method: "session-get",
		Arguments: map[string]interface{}{
			"fields": []string{"version", "rpc-version", "download-dir", "peer-port", "seedRatioLimit", "seedRatioLimited"},
		},
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var info SessionInfo
	if err := json.Unmarshal(resp.Arguments, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (c *TransmissionClient) TestPort() (bool, error) {
	req := &RPCRequest{Method: "port-test"}
	resp, err := c.doRequest(req)
	if err != nil {
		return false, err
	}

	var pt PortTest
	if err := json.Unmarshal(resp.Arguments, &pt); err != nil {
		return false, err
	}

	return pt.PortIsOpen, nil
}

func (c *TransmissionClient) GetFreeSpace(path string) (*FreeSpace, error) {
	req := &RPCRequest{
		Method: "free-space",
		Arguments: map[string]interface{}{
			"path": path,
		},
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var fs FreeSpace
	if err := json.Unmarshal(resp.Arguments, &fs); err != nil {
		return nil, err
	}

	return &fs, nil
}

// GetDownloadDir asks the daemon for its configured download directory, so we
// report free space for wherever Transmission actually downloads rather than a
// hardcoded path (which drifts when the container's mounts change).
func (c *TransmissionClient) GetDownloadDir() (string, error) {
	req := &RPCRequest{
		Method: "session-get",
		Arguments: map[string]interface{}{
			"fields": []string{"download-dir"},
		},
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return "", err
	}

	var session struct {
		DownloadDir string `json:"download-dir"`
	}
	if err := json.Unmarshal(resp.Arguments, &session); err != nil {
		return "", err
	}

	return session.DownloadDir, nil
}

func (c *TransmissionClient) AddTorrent(magnetOrURL string, torrentData []byte) error {
	args := make(map[string]interface{})

	switch {
	case len(torrentData) > 0:
		args["metainfo"] = base64.StdEncoding.EncodeToString(torrentData)
	case magnetOrURL != "":
		args["filename"] = magnetOrURL
	default:
		return fmt.Errorf("no torrent data provided")
	}

	req := &RPCRequest{
		Method:    "torrent-add",
		Arguments: args,
	}

	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) StartTorrent(id string) error {
	req := &RPCRequest{
		Method:    "torrent-start",
		Arguments: map[string]interface{}{"ids": []string{id}},
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) StopTorrent(id string) error {
	req := &RPCRequest{
		Method:    "torrent-stop",
		Arguments: map[string]interface{}{"ids": []string{id}},
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) ReannounceTorrent(id string) error {
	req := &RPCRequest{
		Method:    "torrent-reannounce",
		Arguments: map[string]interface{}{"ids": []string{id}},
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) ReannounceAll() error {
	req := &RPCRequest{
		Method: "torrent-reannounce",
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) RemoveTorrent(id string, deleteData bool) error {
	req := &RPCRequest{
		Method: "torrent-remove",
		Arguments: map[string]interface{}{
			"ids":               []string{id},
			"delete-local-data": deleteData,
		},
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) GetPeers(id string) ([]Peer, error) {
	req := &RPCRequest{
		Method: "torrent-get",
		Arguments: map[string]interface{}{
			"ids":    []string{id},
			"fields": []string{"id", "peers"},
		},
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var result TorrentPeers
	if err := json.Unmarshal(resp.Arguments, &result); err != nil {
		return nil, err
	}

	if len(result.Torrents) > 0 {
		return result.Torrents[0].Peers, nil
	}
	return []Peer{}, nil
}

func (c *TransmissionClient) GetTrackers(id string) ([]TrackerStats, error) {
	req := &RPCRequest{
		Method: "torrent-get",
		Arguments: map[string]interface{}{
			"ids":    []string{id},
			"fields": []string{"id", "trackerStats"},
		},
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var result TorrentTrackers
	if err := json.Unmarshal(resp.Arguments, &result); err != nil {
		return nil, err
	}

	if len(result.Torrents) > 0 {
		return result.Torrents[0].TrackerStats, nil
	}
	return []TrackerStats{}, nil
}

func (c *TransmissionClient) GetFiles(id string) ([]File, error) {
	req := &RPCRequest{
		Method: "torrent-get",
		Arguments: map[string]interface{}{
			"ids":    []string{id},
			"fields": []string{"id", "files", "fileStats"},
		},
	}

	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	// files carries name/size/progress; fileStats (same order) carries the
	// wanted flag — zip them by index so the UI knows what's set to download.
	var result struct {
		Torrents []struct {
			Files []struct {
				Name           string `json:"name"`
				Length         int64  `json:"length"`
				BytesCompleted int64  `json:"bytesCompleted"`
			} `json:"files"`
			FileStats []struct {
				Wanted bool `json:"wanted"`
			} `json:"fileStats"`
		} `json:"torrents"`
	}
	if err := json.Unmarshal(resp.Arguments, &result); err != nil {
		return nil, err
	}

	if len(result.Torrents) == 0 {
		return []File{}, nil
	}

	t := result.Torrents[0]
	files := make([]File, len(t.Files))
	for i, f := range t.Files {
		wanted := true
		if i < len(t.FileStats) {
			wanted = t.FileStats[i].Wanted
		}
		files[i] = File{
			Index:          i,
			Name:           f.Name,
			Length:         f.Length,
			BytesCompleted: f.BytesCompleted,
			Wanted:         wanted,
		}
	}
	return files, nil
}

// SetFilesWanted marks the given file indices as wanted (download) or unwanted
// (skip) on a torrent via torrent-set.

// SetSeedRatio sets the per-torrent seed ratio limit.
// mode: 0=global, 1=stop at ratio, 2=seed forever
func (c *TransmissionClient) SetSeedRatio(id string, ratio float64, mode int) error {
	req := &RPCRequest{
		Method: "torrent-set",
		Arguments: map[string]interface{}{
			"ids":            []string{id},
			"seedRatioLimit": ratio,
			"seedRatioMode":  mode,
		},
	}
	_, err := c.doRequest(req)
	return err
}

// SetGlobalSeedRatio sets the daemon-wide default seed ratio via session-set.
// enabled toggles whether the limit is enforced; torrents using "global" mode
// (seedRatioMode 0) inherit this value.
func (c *TransmissionClient) SetGlobalSeedRatio(ratio float64, enabled bool) error {
	req := &RPCRequest{
		Method: "session-set",
		Arguments: map[string]interface{}{
			"seedRatioLimit":   ratio,
			"seedRatioLimited": enabled,
		},
	}
	_, err := c.doRequest(req)
	return err
}

func (c *TransmissionClient) SetFilesWanted(id string, indices []int, wanted bool) error {
	field := "files-wanted"
	if !wanted {
		field = "files-unwanted"
	}
	req := &RPCRequest{
		Method: "torrent-set",
		Arguments: map[string]interface{}{
			"ids": []string{id},
			field: indices,
		},
	}
	_, err := c.doRequest(req)
	return err
}

// GetSeeding returns what the per-tracker seeding summary needs. "trackers"
// is the light announce list, not the heavier trackerStats.
func (c *TransmissionClient) GetSeeding() ([]SeedTorrent, error) {
	req := &RPCRequest{
		Method: "torrent-get",
		Arguments: map[string]interface{}{
			"fields": []string{
				"name", "isPrivate", "percentDone", "uploadRatio", "uploadedEver",
				"downloadedEver", "secondsSeeding", "error", "errorString", "trackers",
			},
		},
	}
	resp, err := c.doRequest(req)
	if err != nil {
		return nil, err
	}

	var list struct {
		Torrents []struct {
			Name           string  `json:"name"`
			IsPrivate      bool    `json:"isPrivate"`
			PercentDone    float64 `json:"percentDone"`
			UploadRatio    float64 `json:"uploadRatio"`
			UploadedEver   int64   `json:"uploadedEver"`
			DownloadedEver int64   `json:"downloadedEver"`
			SecondsSeeding int64   `json:"secondsSeeding"`
			Error          int     `json:"error"`
			ErrorString    string  `json:"errorString"`
			Trackers       []struct {
				Announce string `json:"announce"`
			} `json:"trackers"`
		} `json:"torrents"`
	}
	if err := json.Unmarshal(resp.Arguments, &list); err != nil {
		return nil, err
	}

	torrents := make([]SeedTorrent, len(list.Torrents))
	for i, t := range list.Torrents {
		torrents[i] = SeedTorrent{
			Name:           t.Name,
			IsPrivate:      t.IsPrivate,
			PercentDone:    t.PercentDone,
			Ratio:          t.UploadRatio,
			Uploaded:       t.UploadedEver,
			Downloaded:     t.DownloadedEver,
			SecondsSeeding: t.SecondsSeeding,
		}
		if len(t.Trackers) > 0 {
			torrents[i].Tracker = t.Trackers[0].Announce
		}
		if t.Error != 0 {
			torrents[i].Error = t.ErrorString
		}
	}
	return torrents, nil
}

// Server holds the application state
type Server struct {
	client Backend

	cacheMu      sync.RWMutex
	cachedPort   *bool // nil when the daemon can't tell
	cachedPortAt time.Time
	cachedFS     *FreeSpace
	cachedFSAt   time.Time
	cachedDir    string

	stream  *streamHub
	seeding seedingConfig
}

// streamHub polls Transmission on behalf of every /api/stream client at once,
// so N open tabs cost one torrent-get per interval rather than N. It only
// polls while someone is subscribed, and never runs two polls concurrently.
type streamHub struct {
	poll     func() []byte // returns one encoded SSE event
	interval time.Duration

	mu      sync.Mutex
	subs    map[chan []byte]struct{}
	latest  []byte
	running bool
}

func newStreamHub(poll func() []byte, interval time.Duration) *streamHub {
	return &streamHub{poll: poll, interval: interval, subs: map[chan []byte]struct{}{}}
}

// subscribe registers a client. The channel always holds the newest event; a
// slow reader skips stale ones rather than blocking the poller.
func (h *streamHub) subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subs[ch] = struct{}{}
	if h.latest != nil {
		ch <- h.latest
	}
	if !h.running {
		h.running = true
		go h.run()
	}
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *streamHub) run() {
	for {
		event := h.poll()

		h.mu.Lock()
		if len(h.subs) == 0 {
			h.running = false
			h.latest = nil // don't greet a later client with stale data
			h.mu.Unlock()
			return
		}
		h.latest = event
		for ch := range h.subs {
			select {
			case <-ch: // drop the unread older event
			default:
			}
			ch <- event
		}
		h.mu.Unlock()

		time.Sleep(h.interval)
	}
}

// pollStream fetches torrents + session stats as one SSE event. A failure is
// sent as {"error": ...} so the UI can say Transmission is unreachable.
func (s *Server) pollStream() []byte {
	var payload interface{}
	torrents, err := s.client.GetTorrents()
	if err == nil {
		var stats *SessionStats
		if stats, err = s.client.GetSessionStats(); err == nil {
			payload = map[string]interface{}{"torrents": torrents, "stats": stats}
		}
	}
	if err != nil {
		log.Printf("stream: %v", err)
		payload = map[string]string{"error": err.Error()}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("stream: marshal payload: %v", err)
		data = []byte(`{"error":"failed to encode payload"}`)
	}
	return []byte(fmt.Sprintf("data: %s\n\n", data))
}

// cachedPortOpen returns TestPort result, refreshing at most once every 60s.
// nil means unknown: the check failed or the daemon doesn't support it.
func (s *Server) cachedPortOpen() *bool {
	s.cacheMu.RLock()
	if time.Since(s.cachedPortAt) < 60*time.Second {
		v := s.cachedPort
		s.cacheMu.RUnlock()
		return v
	}
	s.cacheMu.RUnlock()

	var result *bool
	if open, err := s.client.TestPort(); err == nil {
		result = &open
	}
	s.cacheMu.Lock()
	s.cachedPort = result
	s.cachedPortAt = time.Now()
	s.cacheMu.Unlock()
	return result
}

// cachedFreeSpace returns FreeSpace, refreshing at most once every 60s.
func (s *Server) cachedFreeSpace() *FreeSpace {
	s.cacheMu.RLock()
	if time.Since(s.cachedFSAt) < 60*time.Second {
		fs := s.cachedFS
		s.cacheMu.RUnlock()
		return fs
	}
	s.cacheMu.RUnlock()

	dir := s.cachedDir
	if dir == "" {
		var err error
		dir, err = s.client.GetDownloadDir()
		if err != nil {
			log.Printf("⚠️  Could not determine download dir: %v", err)
			return nil
		}
		s.cacheMu.Lock()
		s.cachedDir = dir
		s.cacheMu.Unlock()
	}

	fs, err := s.client.GetFreeSpace(dir)
	if err != nil {
		log.Printf("⚠️  Could not get free space for %s: %v", dir, err)
		return nil
	}
	s.cacheMu.Lock()
	s.cachedFS = fs
	s.cachedFSAt = time.Now()
	s.cacheMu.Unlock()
	return fs
}

func NewServer(client Backend) *Server {
	s := &Server{
		client:  client,
		seeding: seedingConfig{defaultDays: 10},
	}
	s.stream = newStreamHub(s.pollStream, 1*time.Second)
	return s
}

// newFrontendHandler serves the embedded, pre-built frontend/dist SPA. Since
// the app is a single page with no client-side routing, any unrecognized
// non-file path falls back to index.html instead of 404ing.
func newFrontendHandler() (http.Handler, error) {
	dist, err := fs.Sub(frontendFS, "frontend/dist")
	if err != nil {
		return nil, err
	}
	fileServer := http.FileServer(http.FS(dist))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if _, err := fs.Stat(dist, path); err != nil {
			r = r.Clone(r.Context())
			r.URL.Path = "/"
		} else if strings.HasPrefix(path, "assets/") {
			// Vite content-hashes everything under assets/, so a given URL never
			// changes. Embedded files carry no modtime, so without this browsers
			// get no validators and re-download them on every load.
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		fileServer.ServeHTTP(w, r)
	}), nil
}

func (s *Server) handleAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	torrents, err := s.client.GetTorrents()
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	stats, err := s.client.GetSessionStats()
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"torrents": torrents,
		"stats":    stats,
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

// handleStream pushes torrent + session state to the client over Server-Sent
// Events, once a second, so the UI updates live instead of polling. The data
// comes from the shared streamHub, not a per-client poll.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // don't let a proxy buffer the stream

	// The server sets a 15s WriteTimeout for normal handlers; clear the write
	// deadline on this connection so the long-lived stream isn't cut off.
	if err := http.NewResponseController(w).SetWriteDeadline(time.Time{}); err != nil {
		log.Printf("stream: could not clear write deadline: %v", err)
	}

	// Send headers now so the browser sees the stream open even while the
	// first Transmission call is still pending (or hanging).
	flusher.Flush()

	events, unsubscribe := s.stream.subscribe()
	defer unsubscribe()

	for {
		select {
		case <-r.Context().Done():
			return
		case event := <-events:
			if _, err := w.Write(event); err != nil {
				return // client disconnected
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse the form so we can read every uploaded .torrent file (the picker
	// allows selecting more than one); up to 32 MiB is buffered in memory.
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		http.Error(w, "Failed to parse form", http.StatusBadRequest)
		return
	}

	// Check for one or more uploaded .torrent files.
	if r.MultipartForm != nil && len(r.MultipartForm.File["torrent-file"]) > 0 {
		var added, failed int
		for _, fh := range r.MultipartForm.File["torrent-file"] {
			data, err := func() ([]byte, error) {
				f, err := fh.Open()
				if err != nil {
					return nil, err
				}
				defer f.Close()
				return io.ReadAll(f)
			}()
			if err != nil {
				log.Printf("add: read %q: %v", fh.Filename, err)
				failed++
				continue
			}
			if err := s.client.AddTorrent("", data); err != nil {
				log.Printf("add: %q: %v", fh.Filename, err)
				failed++
				continue
			}
			added++
		}
		if added == 0 {
			http.Error(w, "Failed to add any torrent files", http.StatusInternalServerError)
			return
		}
		log.Printf("add: %d torrent file(s) added, %d failed", added, failed)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	// Check for magnet link
	magnet := r.FormValue("magnet")
	if magnet != "" {
		if err := s.client.AddTorrent(magnet, nil); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	http.Error(w, "No torrent provided", http.StatusBadRequest)
}

func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Action     string  `json:"action"`
		ID         string  `json:"id"`
		DeleteData bool    `json:"deleteData"`
		Ratio      float64 `json:"ratio"`
		RatioMode  int     `json:"ratioMode"`
		Enabled    bool    `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var err error
	switch req.Action {
	case "start":
		err = s.client.StartTorrent(req.ID)
	case "stop":
		err = s.client.StopTorrent(req.ID)
	case "remove":
		err = s.client.RemoveTorrent(req.ID, req.DeleteData)
	case "reannounce":
		err = s.client.ReannounceTorrent(req.ID)
	case "reannounce-all":
		err = s.client.ReannounceAll()
	case "set-ratio":
		err = s.client.SetSeedRatio(req.ID, req.Ratio, req.RatioMode)
	case "set-global-ratio":
		err = s.client.SetGlobalSeedRatio(req.Ratio, req.Enabled)
	default:
		http.Error(w, "Unknown action", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}
	if err := json.NewEncoder(w).Encode(map[string]string{"status": "ok"}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	id := r.URL.Query().Get("id")
	if id == "" {
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "missing id parameter"}); err != nil {
			log.Printf("Failed to encode error response: %v", err)
		}
		return
	}

	if !isHash(id) {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": "invalid id"}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	peers, err := s.client.GetPeers(id)
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"peers": peers,
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

func (s *Server) handleTrackers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	id := r.URL.Query().Get("id")
	if id == "" {
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "missing id parameter"}); err != nil {
			log.Printf("Failed to encode error response: %v", err)
		}
		return
	}

	if !isHash(id) {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": "invalid id"}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	trackers, err := s.client.GetTrackers(id)
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"trackers": trackers,
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	id := r.URL.Query().Get("id")
	if id == "" {
		if err := json.NewEncoder(w).Encode(map[string]string{"error": "missing id parameter"}); err != nil {
			log.Printf("Failed to encode error response: %v", err)
		}
		return
	}

	if !isHash(id) {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": "invalid id"}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	files, err := s.client.GetFiles(id)
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"files": files,
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

func (s *Server) handleSetFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		ID      string `json:"id"`
		Indices []int  `json:"indices"`
		Wanted  bool   `json:"wanted"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(req.Indices) == 0 {
		http.Error(w, "no files selected", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if err := s.client.SetFilesWanted(req.ID, req.Indices, req.Wanted); err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}
	if err := json.NewEncoder(w).Encode(map[string]bool{"ok": true}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

// handleStats returns a full daemon-wide statistics breakdown (session-stats +
// session-get) for the stats panel.
func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	stats, err := s.client.GetSessionStats()
	if err != nil {
		if encErr := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); encErr != nil {
			log.Printf("Failed to encode error response: %v", encErr)
		}
		return
	}

	info, err := s.client.GetSessionInfo()
	if err != nil {
		log.Printf("stats: session info: %v", err) // non-fatal — still return transfer stats
	}

	// portOpen and freeSpace are cached (60s TTL) — fetch them off the hot path.
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"stats":     stats,
		"info":      info,
		"version":   Version,
		"freeSpace": s.cachedFreeSpace(),
		"portOpen":  s.cachedPortOpen(),
	}); err != nil {
		log.Printf("Failed to encode response: %v", err)
	}
}

// isHash reports whether id looks like a torrent info hash (hex digits), the
// only kind of ID the backends hand out.
func isHash(id string) bool {
	for _, c := range id {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return id != ""
}

func main() {
	config := Config{
		Client:           getEnv("TORRENT_CLIENT", "transmission"),
		TransmissionURL:  getEnv("TRANSMISSION_URL", "http://localhost:9091/transmission/rpc"),
		TransmissionUser: getEnv("TRANSMISSION_USER", "transmission"),
		TransmissionPass: getEnv("TRANSMISSION_PASS", ""),
		QBittorrentURL:   getEnv("QBITTORRENT_URL", "http://localhost:8080"),
		QBittorrentUser:  getEnv("QBITTORRENT_USER", "admin"),
		QBittorrentPass:  getEnv("QBITTORRENT_PASS", ""),
		ListenAddr:       getEnv("LISTEN_ADDR", ":8080"),
		TrackerRules:     getEnv("TRACKER_RULES", ""),
		MinSeedDays:      getEnv("MIN_SEED_DAYS", "10"),
	}

	var client Backend
	switch config.Client {
	case "transmission":
		client = NewTransmissionClient(config.TransmissionURL, config.TransmissionUser, config.TransmissionPass)
		log.Printf("Connecting to Transmission at %s", config.TransmissionURL)
	case "qbittorrent":
		client = NewQBittorrentClient(config.QBittorrentURL, config.QBittorrentUser, config.QBittorrentPass)
		log.Printf("Connecting to qBittorrent at %s", config.QBittorrentURL)
	default:
		log.Fatalf("Unknown TORRENT_CLIENT %q: want transmission or qbittorrent", config.Client)
	}

	server := NewServer(client)
	var err error
	if server.seeding.rules, err = parseTrackerRules(config.TrackerRules); err != nil {
		log.Fatalf("TRACKER_RULES: %v", err)
	}
	if server.seeding.defaultDays, err = strconv.ParseFloat(config.MinSeedDays, 64); err != nil || server.seeding.defaultDays <= 0 {
		log.Fatalf("MIN_SEED_DAYS must be a positive number, got %q", config.MinSeedDays)
	}

	frontend, err := newFrontendHandler()
	if err != nil {
		log.Fatalf("Failed to load embedded frontend: %v", err)
	}

	gz := gzipHandler

	http.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	http.Handle("/", gz(frontend))
	http.Handle("/api/torrents", gz(http.HandlerFunc(server.handleAPI)))
	http.Handle("/api/peers", gz(http.HandlerFunc(server.handlePeers)))
	http.Handle("/api/trackers", gz(http.HandlerFunc(server.handleTrackers)))
	http.Handle("/api/files", gz(http.HandlerFunc(server.handleFiles)))
	http.Handle("/api/files/set", gz(http.HandlerFunc(server.handleSetFiles)))
	http.Handle("/api/stats", gz(http.HandlerFunc(server.handleStats)))
	http.Handle("/api/seeding", gz(http.HandlerFunc(server.handleSeeding)))
	http.HandleFunc("/api/stream", server.handleStream) // SSE — no gzip
	http.Handle("/api/add", gz(http.HandlerFunc(server.handleAdd)))
	http.Handle("/api/action", gz(http.HandlerFunc(server.handleAction)))

	log.Printf("Starting server on %s", config.ListenAddr)

	// Create HTTP server with timeouts for security
	srv := &http.Server{
		Addr:              config.ListenAddr,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ReadHeaderTimeout: 5 * time.Second,
	}

	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// isClientDisconnectError checks if an error is due to client disconnecting
type gzipWriter struct {
	http.ResponseWriter
	w *gzip.Writer
}

func (g *gzipWriter) Write(b []byte) (int, error) { return g.w.Write(b) }

// gzipHandler compresses responses for clients that accept gzip.
// Skips SSE streams (text/event-stream) which must not be buffered.
func gzipHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		defer gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		next.ServeHTTP(&gzipWriter{ResponseWriter: w, w: gz}, r)
	})
}
