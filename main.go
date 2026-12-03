package main

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/template"
	"time"

	"github.com/daniel-widrick/GraceNoteScraper/appconfig"
	"github.com/daniel-widrick/GraceNoteScraper/guide"
	"github.com/daniel-widrick/GraceNoteScraper/scrape"
	"github.com/daniel-widrick/GraceNoteScraper/tmdb"
	"github.com/daniel-widrick/GraceNoteScraper/tvlogo"
	"github.com/daniel-widrick/GraceNoteScraper/util"
	"github.com/daniel-widrick/GraceNoteScraper/web"
	"github.com/joho/godotenv"
)

//go:embed guide.tmpl
var guideTmplFS embed.FS

//go:embed index.html
var indexHTML []byte

// ---------- GuideState ----------

// GuideState holds the current guide data, safe for concurrent access.
type GuideState struct {
	mu    sync.RWMutex
	guide *guide.TVGuide
}

func (s *GuideState) Update(g *guide.TVGuide) {
	s.mu.Lock()
	s.guide = g
	s.mu.Unlock()
}

func (s *GuideState) Get() *guide.TVGuide {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.guide
}

// ---------- JSON API types ----------

type APIGuide struct {
	Generated string       `json:"generated"`
	Channels  []APIChannel `json:"channels"`
}

type APIChannel struct {
	ID       string       `json:"id"`
	Number   string       `json:"number"`
	Name     string       `json:"name"`
	LogoURL  string       `json:"logoUrl"`
	Programs []APIProgram `json:"programs"`
}

type APIProgram struct {
	Title       string `json:"title"`
	SubTitle    string `json:"subTitle,omitempty"`
	Start       string `json:"start"`
	End         string `json:"end"`
	Category    string `json:"category,omitempty"`
	IsNew       bool   `json:"isNew,omitempty"`
	Rating      string `json:"rating,omitempty"`
	IconURL     string `json:"iconUrl,omitempty"`
	Description string `json:"description,omitempty"`
}

// APILineup is the response shape of /api/lineup.json: every provider
// position for the active lineup, plus the source it came from.
type APILineup struct {
	Generated string              `json:"generated"`
	Source    APILineupSource     `json:"source"`
	Positions []APILineupPosition `json:"positions"`
}

type APILineupSource struct {
	ProviderName string `json:"providerName"`
	ProviderType string `json:"providerType"`
	Location     string `json:"location"`
	LineupID     string `json:"lineupId"`
	HeadendID    string `json:"headendId"`
	PostalCode   string `json:"postalCode"`
	Country      string `json:"country"`
	Device       string `json:"device"`
	Language     string `json:"language"`
}

type APILineupPosition struct {
	Number            string   `json:"number"`
	StationID         string   `json:"stationId"`
	PlacementID       string   `json:"placementId"`
	CallSign          string   `json:"callSign"`
	Affiliate         string   `json:"affiliate"`
	AffiliateCallSign string   `json:"affiliateCallSign"`
	Filters           []string `json:"filters,omitempty"`
	LogoURL           string   `json:"logoUrl"`
}

// ---------- Conversion ----------

// guideToJSON converts a TVGuide into the simplified JSON API format.
func guideToJSON(g *guide.TVGuide) APIGuide {
	// Build channel-id -> programs map
	chanProgs := make(map[string][]APIProgram)
	for _, p := range g.Programs {
		cat := ""
		if len(p.Categories) > 0 {
			cat = p.Categories[0].Name
		}
		desc := html.UnescapeString(p.Description)
		if desc == "Unavailable" {
			desc = ""
		}
		ap := APIProgram{
			Title:       html.UnescapeString(p.Title),
			SubTitle:    html.UnescapeString(p.SubTitle),
			Start:       xmltvTimeToISO(p.Start),
			End:         xmltvTimeToISO(p.Stop),
			Category:    cat,
			IsNew:       p.New,
			Rating:      p.Rating,
			IconURL:     p.IconSrc,
			Description: desc,
		}
		chanProgs[p.Channel] = append(chanProgs[p.Channel], ap)
	}

	// Sort programs by start time within each channel
	for id := range chanProgs {
		progs := chanProgs[id]
		sort.Slice(progs, func(i, j int) bool {
			return progs[i].Start < progs[j].Start
		})
	}

	var channels []APIChannel
	for _, ch := range g.Channels {
		number := ""
		name := ""
		if len(ch.DisplayNames) >= 3 {
			number = ch.DisplayNames[1].Name // just the number
			name = ch.DisplayNames[2].Name   // just the callsign
		} else if len(ch.DisplayNames) >= 1 {
			name = ch.DisplayNames[0].Name
		}
		channels = append(channels, APIChannel{
			ID:       ch.ID,
			Number:   html.UnescapeString(number),
			Name:     html.UnescapeString(name),
			LogoURL:  ch.IconURL,
			Programs: chanProgs[ch.ID],
		})
	}

	// Sort channels by number (numeric sort)
	sort.Slice(channels, func(i, j int) bool {
		return guide.ChannelNumberLess(channels[i].Number, channels[j].Number)
	})

	return APIGuide{
		Generated: time.Now().UTC().Format(time.RFC3339),
		Channels:  channels,
	}
}

// lineupToJSON converts a guide's lineup into the API shape. Provider naming
// comes from the saved configuration only when it describes the same source
// the guide was built from.
func lineupToJSON(g *guide.TVGuide, config appconfig.Config, configured bool) APILineup {
	positions := make([]guide.LineupPosition, len(g.Lineup))
	copy(positions, g.Lineup)
	guide.SortLineup(positions)

	out := APILineup{
		Generated: g.Source.GeneratedAt.UTC().Format(time.RFC3339),
		Source: APILineupSource{
			LineupID:   g.Source.LineupID,
			HeadendID:  g.Source.HeadendID,
			PostalCode: g.Source.PostalCode,
			Country:    g.Source.Country,
			Device:     g.Source.Device,
			Language:   g.Source.Language,
		},
		Positions: make([]APILineupPosition, 0, len(positions)),
	}
	if g.Source.GeneratedAt.IsZero() {
		out.Generated = time.Now().UTC().Format(time.RFC3339)
	}
	if configured && sourceMatchesConfig(g.Source, config) {
		out.Source.ProviderName = config.Gracenote.ProviderName
		out.Source.ProviderType = config.Gracenote.ProviderType
		out.Source.Location = config.Gracenote.Location
	}
	for _, p := range positions {
		out.Positions = append(out.Positions, APILineupPosition{
			Number:            p.ChannelNo,
			StationID:         p.StationID,
			PlacementID:       p.PlacementID,
			CallSign:          p.CallSign,
			Affiliate:         p.Affiliate,
			AffiliateCallSign: p.AffiliateCallSign,
			Filters:           p.Filters,
			LogoURL:           p.LogoURL,
		})
	}
	return out
}

// sourceMatchesConfig reports whether a guide was built from the configured lineup.
func sourceMatchesConfig(src guide.Source, config appconfig.Config) bool {
	p := config.Preferences()
	return src.LineupID == p.LineupId && src.HeadendID == p.Headend && src.PostalCode == p.ZipCode &&
		src.Country == p.Country && src.Device == p.Device && src.Language == p.Language
}

// xmltvTimeToISO converts "20250225200000 +0000" → "2025-02-25T20:00:00Z"
func xmltvTimeToISO(xmltvTime string) string {
	xmltvTime = strings.TrimSpace(xmltvTime)
	// Strip the timezone suffix — we assume +0000 (UTC)
	if idx := strings.Index(xmltvTime, " "); idx >= 0 {
		xmltvTime = xmltvTime[:idx]
	}
	if len(xmltvTime) < 14 {
		return xmltvTime
	}
	return xmltvTime[0:4] + "-" + xmltvTime[4:6] + "-" + xmltvTime[6:8] +
		"T" + xmltvTime[8:10] + ":" + xmltvTime[10:12] + ":" + xmltvTime[12:14] + "Z"
}

// ---------- Scraping ----------

var errScrapeSourceChanged = errors.New("active lineup changed during scrape")

type guidePersister func(*guide.TVGuide) (bool, error)

type scrapeProgressUpdate struct {
	Stage     string
	Message   string
	Completed int
	Total     int
	Channels  int
	Programs  int
}

type scrapeProgressReporter func(scrapeProgressUpdate)

// runScrape performs the full scrape cycle and returns the populated TVGuide.
// It also writes xmlguide.xmltv atomically.
func runScrape(pref web.Preferences, tmdbClient *tmdb.Client, baseURL string, channelFilter map[string]bool, sourceFingerprint string, sourceCurrent func() bool, persister guidePersister, reporters ...scrapeProgressReporter) (*guide.TVGuide, error) {
	report := func(update scrapeProgressUpdate) {
		for _, reporter := range reporters {
			if reporter != nil {
				reporter(update)
			}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sourceChanged := watchSourceChange(ctx, cancel, sourceCurrent)

	opts := newScrapeOptions(pref)
	opts.Progress = func(p scrape.Progress) {
		message := fmt.Sprintf("Downloading guide data (%d of %d)", p.Slot, p.TotalSlots)
		if p.Phase == scrape.PhaseFetched {
			message = fmt.Sprintf("Downloaded guide data (%d of %d)", p.Slot, p.TotalSlots)
		}
		report(scrapeProgressUpdate{Stage: "gracenote", Message: message, Completed: p.Completed, Total: p.TotalSlots, Channels: p.Channels, Programs: p.Programs})
	}
	fetched, err := scrape.Fetch(ctx, pref, opts)
	if err != nil {
		if sourceChanged() {
			return nil, errScrapeSourceChanged
		}
		return nil, err
	}
	if sourceChanged() {
		return nil, errScrapeSourceChanged
	}
	channels := fetched.Channels
	lineup := fetched.Lineup
	programs := fetched.Programs

	logoClient := tvlogo.NewClient(pref.Country, "tvlogo_cache.json")
	if logoClient != nil {
		defer logoClient.Close()
	}
	report(scrapeProgressUpdate{Stage: "logos", Message: "Matching channel logos", Channels: len(channels), Programs: len(programs)})
	enrichChannelIcons(logoClient, channels)
	propagateChannelLogos(channels, lineup)
	enrichProgramThumbnails(tmdbClient, programs, func(completed, total int) {
		report(scrapeProgressUpdate{Stage: "tmdb", Message: fmt.Sprintf("Enriching program titles (%d of %d)", completed, total), Completed: completed, Total: total, Channels: len(channels), Programs: len(programs)})
	})
	fixDeadImageURLs(programs)

	// Rewrite image URLs to go through the local proxy
	if baseURL != "" {
		rewriteImageURLs(baseURL, channels, lineup, programs)
		log.Printf("Rewrote image URLs with base %s", baseURL)
	}

	tvGuide := &guide.TVGuide{
		Channels: channels,
		Programs: programs,
		Lineup:   lineup,
		Source:   fetched.Source,
	}

	if channelFilter != nil {
		before := len(tvGuide.Channels)
		tvGuide = filterGuideChannels(tvGuide, channelFilter)
		log.Printf("Channel filter: %d → %d channels (Jellyfin has %d)", before, len(tvGuide.Channels), len(channelFilter))
	}

	if persister != nil {
		report(scrapeProgressUpdate{Stage: "saving", Message: "Rendering and saving the guide", Channels: len(tvGuide.Channels), Programs: len(tvGuide.Programs)})
		persisted, err := persister(tvGuide)
		if err != nil {
			return nil, err
		}
		if !persisted {
			return nil, errScrapeSourceChanged
		}
	} else if err := persistGuideFiles(tvGuide, sourceFingerprint); err != nil {
		return nil, err
	}
	return tvGuide, nil
}

// renderXMLTV writes the guide as XMLTV using the embedded template.
func renderXMLTV(w io.Writer, tvGuide *guide.TVGuide) error {
	tmpl, err := template.ParseFS(guideTmplFS, "guide.tmpl")
	if err != nil {
		return fmt.Errorf("failed to parse template: %w", err)
	}
	if err := tmpl.Execute(w, tvGuide); err != nil {
		return fmt.Errorf("failed to execute template: %w", err)
	}
	return nil
}

// newScrapeOptions builds the production scrape configuration. Tests replace
// it to inject a fake grid fetcher and remove the inter-slot delay.
var newScrapeOptions = func(pref web.Preferences) scrape.Options {
	return scrape.Options{Fetcher: web.NewClient(pref)}
}

// watchSourceChange cancels ctx as soon as sourceCurrent reports false, so a
// lineup change during the grid download stops the scrape promptly. The
// returned func reports whether a change has been observed, re-checking live
// so a change between the last tick and the call is not missed.
func watchSourceChange(ctx context.Context, cancel context.CancelFunc, sourceCurrent func() bool) func() bool {
	if sourceCurrent == nil {
		return func() bool { return false }
	}
	var changed atomic.Bool
	check := func() bool {
		if changed.Load() {
			return true
		}
		if !sourceCurrent() {
			changed.Store(true)
			cancel()
			return true
		}
		return false
	}
	if check() {
		return check
	}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if check() {
					return
				}
			}
		}
	}()
	return check
}

func persistGuideFiles(tvGuide *guide.TVGuide, sourceFingerprint string) error {
	log.Printf("Rendering XMLTV: %d channels, %d programs", len(tvGuide.Channels), len(tvGuide.Programs))

	// Atomic write: write to temp file, then rename
	tmpFile, err := os.CreateTemp(".", "xmlguide-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpName := tmpFile.Name()

	if err := renderXMLTV(tmpFile, tvGuide); err != nil {
		tmpFile.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to close temporary guide: %w", err)
	}

	if err := os.Rename(tmpName, "xmlguide.xmltv"); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("failed to rename output file: %w", err)
	}
	if err := os.Chmod("xmlguide.xmltv", 0644); err != nil {
		return fmt.Errorf("failed to set guide permissions: %w", err)
	}

	log.Printf("Wrote guide to xmlguide.xmltv")
	saveGuideCache(tvGuide, sourceFingerprint)
	return nil
}

// ---------- Guide cache ----------

const guideCachePath = "guide_cache.json"

// guideCacheVersion is bumped whenever the persisted guide shape gains fields
// that a scrape must populate. An older cache is rebuilt rather than served
// with empty fields.
const guideCacheVersion = 2

type guideCache struct {
	Version           int           `json:"version"`
	SavedAt           time.Time     `json:"saved_at"`
	SourceFingerprint string        `json:"source_fingerprint"`
	Guide             guide.TVGuide `json:"guide"`
}

// saveGuideCache persists the TVGuide to a JSON file.
func saveGuideCache(g *guide.TVGuide, sourceFingerprint string) {
	data, err := json.Marshal(guideCache{Version: guideCacheVersion, SavedAt: time.Now(), SourceFingerprint: sourceFingerprint, Guide: *g})
	if err != nil {
		log.Printf("guide cache: failed to marshal: %v", err)
		return
	}
	if err := os.WriteFile(guideCachePath, data, 0644); err != nil {
		log.Printf("guide cache: failed to write: %v", err)
		return
	}
	log.Println("Saved guide cache")
}

// loadGuideCache loads the TVGuide from the JSON cache if it's younger than maxAge.
// Returns the guide, its age, and whether it was loaded.
func loadGuideCache(maxAge time.Duration, sourceFingerprint string) (*guide.TVGuide, time.Duration, bool) {
	data, err := os.ReadFile(guideCachePath)
	if err != nil {
		return nil, 0, false
	}
	var c guideCache
	if err := json.Unmarshal(data, &c); err != nil {
		log.Printf("guide cache: corrupt, ignoring: %v", err)
		return nil, 0, false
	}
	if c.Version != guideCacheVersion {
		log.Printf("guide cache: schema version %d, want %d; rebuilding", c.Version, guideCacheVersion)
		return nil, 0, false
	}
	if c.SourceFingerprint != sourceFingerprint {
		log.Println("guide cache: source changed, ignoring cached guide")
		return nil, 0, false
	}
	age := time.Since(c.SavedAt)
	if age >= maxAge {
		return nil, age, false
	}
	return &c.Guide, age, true
}

func invalidateCurrentGuideArtifacts() {
	for _, path := range []string{"xmlguide.xmltv", guideCachePath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("setup: could not remove stale %s: %v", path, err)
		}
	}
}

// ---------- File rotation ----------

// rotateFiles copies the current xmlguide.xmltv to a dated file and prunes old ones.
func rotateFiles() {
	dated := fmt.Sprintf("xmlguide.%s.xmltv", time.Now().UTC().Format("20060102"))

	src, err := os.ReadFile("xmlguide.xmltv")
	if err != nil {
		log.Printf("rotate: failed to read xmlguide.xmltv: %v", err)
		return
	}

	if err := os.WriteFile(dated, src, 0644); err != nil {
		log.Printf("rotate: failed to write %s: %v", dated, err)
		return
	}
	log.Printf("Rotated guide to %s", dated)

	// Prune: keep only the 7 most recent dated files
	matches, _ := filepath.Glob("xmlguide.*.xmltv")
	if len(matches) <= 7 {
		return
	}

	// Sort descending (newest first)
	sort.Sort(sort.Reverse(sort.StringSlice(matches)))
	for _, old := range matches[7:] {
		log.Printf("Pruning old guide: %s", old)
		os.Remove(old)
	}
}

// ---------- Background scraper ----------

// startScraper runs the active lineup on a 24-hour timer and accepts immediate
// requests after setup changes.
func startScraper(ctx context.Context, state *GuideState, store *appconfig.Store, tmdbClient *tmdb.Client, baseURL string, initialDelay time.Duration, trigger <-chan struct{}, jellyfinURL, jellyfinAPIKey string, filterEnabled bool, status *scrapeStatus) {
	if initialDelay <= 0 {
		initialDelay = 24 * time.Hour
	}

	timer := time.NewTimer(initialDelay)
	defer timer.Stop()

	for {
		reason := "scheduled"
		select {
		case <-ctx.Done():
			log.Println("Scraper shutting down")
			return
		case <-timer.C:
		case <-trigger:
			reason = "setup-requested"
		}

		config, configured, _ := store.Get()
		if !configured {
			log.Println("Scraper is waiting for a provider selection at /setup")
			resetScrapeTimer(timer, 24*time.Hour)
			continue
		}

		log.Printf("Starting %s scrape for %s", reason, config.Gracenote.ProviderName)
		if status != nil {
			status.start("Starting guide download")
		}
		var channelFilter map[string]bool
		if filterEnabled {
			cf, err := fetchJellyfinChannelNumbers(jellyfinURL, jellyfinAPIKey)
			if err != nil {
				log.Printf("Warning: could not fetch Jellyfin channels for filter, proceeding unfiltered: %v", err)
			} else {
				channelFilter = cf
			}
		}

		fingerprint := config.Fingerprint()
		persister := func(g *guide.TVGuide) (bool, error) {
			return store.WhileCurrent(fingerprint, func() error {
				if err := persistGuideFiles(g, fingerprint); err != nil {
					return err
				}
				state.Update(g)
				rotateFiles()
				return nil
			})
		}
		sourceCurrent := func() bool {
			current, ok, _ := store.Get()
			return ok && current.Fingerprint() == fingerprint
		}
		var reporter scrapeProgressReporter
		if status != nil {
			reporter = func(update scrapeProgressUpdate) {
				status.update(update.Stage, update.Message, update.Completed, update.Total, update.Channels, update.Programs)
			}
		}
		builtGuide, err := runScrape(config.Preferences(), tmdbClient, baseURL, channelFilter, fingerprint, sourceCurrent, persister, reporter)
		nextDelay := 24 * time.Hour
		if errors.Is(err, errScrapeSourceChanged) {
			log.Println("Discarded scrape because the active lineup changed")
			if status != nil {
				status.queue("Waiting to build the newly selected lineup")
			}
		} else if err != nil {
			log.Printf("Scrape failed: %v", err)
			if status != nil {
				status.fail("Guide build failed: " + err.Error())
			}
			nextDelay = 15 * time.Minute
		} else {
			log.Println("Scrape complete")
			if status != nil {
				status.ready(len(builtGuide.Channels), len(builtGuide.Programs))
			}
		}
		resetScrapeTimer(timer, nextDelay)
	}
}

func resetScrapeTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func queueScrape(trigger chan<- struct{}) {
	select {
	case trigger <- struct{}{}:
	default:
	}
}

// ---------- HTTP handlers ----------

func handleIndex(store *appconfig.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, configured, _ := store.Get(); !configured {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method == http.MethodGet {
			_, _ = w.Write(indexHTML)
		}
	}
}

func handleXMLTV(state *GuideState) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if state.Get() == nil {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "Guide is being generated", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		http.ServeFile(w, r, "xmlguide.xmltv")
	}
}

func handleGuideJSON(state *GuideState) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g := state.Get()
		if g == nil {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "Guide is being generated", http.StatusServiceUnavailable)
			return
		}

		apiGuide := guideToJSON(g)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.Encode(apiGuide)
	}
}

func handleLineupJSON(state *GuideState, store *appconfig.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		g := state.Get()
		if g == nil {
			w.Header().Set("Retry-After", "30")
			http.Error(w, "Guide is being generated", http.StatusServiceUnavailable)
			return
		}

		config, configured, _ := store.Get()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		enc.Encode(lineupToJSON(g, config, configured))
	}
}

// ---------- Image proxy ----------

const imageCacheDir = "image_cache"

// imageURLAllowed checks whether a URL is on the proxy allowlist.
func imageURLAllowed(rawURL string) bool {
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "image.tmdb.org" {
		return true
	}
	if host == "tmsimg.com" {
		return true
	}
	if host == "raw.githubusercontent.com" && strings.HasPrefix(u.Path, "/tv-logo/tv-logos/") {
		return true
	}
	return false
}

func handleImage(w http.ResponseWriter, r *http.Request) {
	rawURL := r.URL.Query().Get("url")
	if rawURL == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}
	if !imageURLAllowed(rawURL) {
		http.Error(w, "url not allowed", http.StatusForbidden)
		return
	}

	// Cache key
	h := sha256.Sum256([]byte(rawURL))
	key := hex.EncodeToString(h[:])
	datPath := filepath.Join(imageCacheDir, key+".dat")
	typePath := filepath.Join(imageCacheDir, key+".type")

	// Cache hit — verify both files exist and are readable
	ct, ctErr := os.ReadFile(typePath)
	_, datErr := os.Stat(datPath)
	if ctErr == nil && datErr == nil {
		w.Header().Set("Content-Type", string(ct))
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, datPath)
		return
	}

	// Cache miss or inconsistent — fetch upstream
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(rawURL)
	if err != nil {
		http.Error(w, "upstream fetch failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		http.Error(w, "upstream returned "+resp.Status, http.StatusBadGateway)
		return
	}

	// Ensure cache dir
	os.MkdirAll(imageCacheDir, 0755)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		http.Error(w, "failed reading upstream", http.StatusBadGateway)
		return
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Write cache files atomically (temp + rename)
	if tmpDat, err := os.CreateTemp(imageCacheDir, "img-*.tmp"); err == nil {
		if _, wErr := tmpDat.Write(body); wErr == nil {
			tmpDat.Close()
			os.Rename(tmpDat.Name(), datPath)
			os.WriteFile(typePath, []byte(contentType), 0644)
		} else {
			tmpDat.Close()
			os.Remove(tmpDat.Name())
		}
	}

	// Serve
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(body)
}

// ---------- Jellyfin Live TV ----------

var validJellyfinID = regexp.MustCompile(`^[0-9a-fA-F-]+$`)

// jellyfinTuneDelay gives the transcoder time to produce initial segments
// before the tune handler returns the stream URL. Tests shorten it.
const defaultJellyfinTuneDelay = 4 * time.Second

var jellyfinTuneDelay = defaultJellyfinTuneDelay

// jellyfinAuthorization builds the Authorization header value Jellyfin
// expects. Jellyfin 12 removed the api_key query parameter and the
// X-Emby-Token / X-MediaBrowser-Token headers; this scheme also works on
// 10.x servers.
func jellyfinAuthorization(apiKey string) string {
	return `MediaBrowser Token="` + neturl.QueryEscape(apiKey) + `"`
}

// jellyfinRequest sends an authenticated request to Jellyfin. path includes
// any query string. The caller closes the response body.
func jellyfinRequest(client *http.Client, method, jellyfinURL, path, apiKey string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, jellyfinURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", jellyfinAuthorization(apiKey))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

// jellyfinStatusError describes a non-success Jellyfin response, including
// the start of the body so auth and server failures are diagnosable.
func jellyfinStatusError(resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(snippet))
	if msg == "" {
		return fmt.Errorf("Jellyfin returned %d", resp.StatusCode)
	}
	return fmt.Errorf("Jellyfin returned %d: %s", resp.StatusCode, msg)
}

func handleLiveTVConfig(jellyfinURL, jellyfinAPIKey string) http.HandlerFunc {
	enabled := jellyfinURL != "" && jellyfinAPIKey != ""
	body := []byte(`{"enabled":false}`)
	if enabled {
		body = []byte(`{"enabled":true}`)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}
}

// handleLiveTVChannels proxies the Jellyfin channel list so the frontend
// doesn't need credentials.
func handleLiveTVChannels(jellyfinURL, jellyfinAPIKey string) http.HandlerFunc {
	client := &http.Client{Timeout: 15 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		if jellyfinURL == "" || jellyfinAPIKey == "" {
			http.Error(w, "Live TV not configured", http.StatusServiceUnavailable)
			return
		}
		resp, err := jellyfinRequest(client, http.MethodGet, jellyfinURL,
			"/LiveTv/Channels?SortBy=SortName&SortOrder=Ascending&AddCurrentProgram=true", jellyfinAPIKey, nil)
		if err != nil {
			http.Error(w, "Failed to reach Jellyfin", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
	}
}

// handleLiveTVTune does the three-step Jellyfin live-stream handshake
// server-side and returns a ready-to-play HLS URL.
//
// Flow: GET PlaybackInfo → POST LiveStreams/Open → build master.m3u8 URL.
func handleLiveTVTune(jellyfinURL, jellyfinAPIKey string) http.HandlerFunc {
	type playbackInfoResponse struct {
		PlaySessionId string `json:"PlaySessionId"`
		MediaSources  []struct {
			Id        string `json:"Id"`
			OpenToken string `json:"OpenToken"`
		} `json:"MediaSources"`
	}
	type openStreamResponse struct {
		MediaSource struct {
			Id           string `json:"Id"`
			LiveStreamId string `json:"LiveStreamId"`
		} `json:"MediaSource"`
	}

	client := &http.Client{Timeout: 15 * time.Second}

	jfCall := func(method, path string, reqBody io.Reader) ([]byte, error) {
		resp, err := jellyfinRequest(client, method, jellyfinURL, path, jellyfinAPIKey, reqBody)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("%s %s returned %d: %s", method, path, resp.StatusCode, string(body))
		}
		return body, nil
	}
	jfGet := func(path string) ([]byte, error) {
		return jfCall(http.MethodGet, path, nil)
	}
	jfPost := func(path, jsonBody string) ([]byte, error) {
		return jfCall(http.MethodPost, path, strings.NewReader(jsonBody))
	}

	return func(w http.ResponseWriter, r *http.Request) {
		channelId := r.URL.Query().Get("id")
		if channelId == "" {
			http.Error(w, "missing id parameter", http.StatusBadRequest)
			return
		}
		if !validJellyfinID.MatchString(channelId) {
			http.Error(w, "invalid id parameter", http.StatusBadRequest)
			return
		}

		// Step 1: Get playback info → OpenToken, PlaySessionId, MediaSourceId
		path := fmt.Sprintf("/Items/%s/PlaybackInfo", channelId)
		body, err := jfGet(path)
		if err != nil {
			log.Printf("livetv tune step 1: %v", err)
			http.Error(w, "PlaybackInfo failed: "+err.Error(), http.StatusBadGateway)
			return
		}

		var info playbackInfoResponse
		if err := json.Unmarshal(body, &info); err != nil {
			log.Printf("livetv tune: parsing playback info: %v", err)
			http.Error(w, "Failed to parse PlaybackInfo", http.StatusBadGateway)
			return
		}
		if len(info.MediaSources) == 0 {
			http.Error(w, "No media sources for channel", http.StatusBadGateway)
			return
		}

		// Step 2: Open live stream → LiveStreamId
		openBody := fmt.Sprintf(
			`{"OpenToken":%q,"PlaySessionId":%q,"ItemId":%q}`,
			info.MediaSources[0].OpenToken, info.PlaySessionId, channelId,
		)
		openPath := fmt.Sprintf("/LiveStreams/Open?PlaySessionId=%s&ItemId=%s",
			info.PlaySessionId, channelId)
		respBody, err := jfPost(openPath, openBody)
		if err != nil {
			log.Printf("livetv tune step 2: %v", err)
			http.Error(w, "LiveStreams/Open failed: "+err.Error(), http.StatusBadGateway)
			return
		}

		var opened openStreamResponse
		if err := json.Unmarshal(respBody, &opened); err != nil {
			log.Printf("livetv tune: parsing open stream: %v", err)
			http.Error(w, "Failed to parse LiveStreams/Open", http.StatusBadGateway)
			return
		}

		// Give the transcoder time to produce initial segments before
		// handing the URL to the browser.  The working jellyfinapi
		// implementation has a natural ~4s gap here because the user
		// clicks "play" after the handshake completes.
		time.Sleep(jellyfinTuneDelay)

		// Step 3: Build master.m3u8 URL with all required parameters.
		// The browser fetches this URL directly and cannot send the
		// Authorization header, so it uses Jellyfin's ApiKey query
		// parameter (the legacy api_key form was removed in Jellyfin 12).
		streamURL := fmt.Sprintf(
			"%s/Videos/%s/master.m3u8?ApiKey=%s&MediaSourceId=%s&PlaySessionId=%s&LiveStreamId=%s&VideoCodec=h264&AudioCodec=aac&SegmentContainer=ts&MinSegments=1&BreakOnNonKeyFrames=true&VideoBitrate=2000000&AudioBitrate=192000&MaxWidth=1920&MaxHeight=1080&AudioStreamIndex=-1&VideoStreamIndex=-1",
			jellyfinURL, channelId, neturl.QueryEscape(jellyfinAPIKey),
			opened.MediaSource.Id, info.PlaySessionId, opened.MediaSource.LiveStreamId,
		)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"url":           streamURL,
			"playSessionId": info.PlaySessionId,
		})
	}
}

// handleLiveTVStop forwards a playback-stop notification to Jellyfin.
func handleLiveTVStop(jellyfinURL, jellyfinAPIKey string) http.HandlerFunc {
	client := &http.Client{Timeout: 5 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		body, _ := io.ReadAll(r.Body)
		resp, err := jellyfinRequest(client, http.MethodPost, jellyfinURL,
			"/Sessions/Playing/Stopped", jellyfinAPIKey, strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, "Jellyfin unreachable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		io.ReadAll(resp.Body)
		w.WriteHeader(resp.StatusCode)
	}
}

// ---------- Jellyfin channel filter ----------

// fetchJellyfinChannelNumbers queries Jellyfin for available live TV channels
// and returns a set of their channel number strings.
func fetchJellyfinChannelNumbers(jellyfinURL, jellyfinAPIKey string) (map[string]bool, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := jellyfinRequest(client, http.MethodGet, jellyfinURL, "/LiveTv/Channels?SortBy=SortName", jellyfinAPIKey, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching Jellyfin channels: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, jellyfinStatusError(resp)
	}

	var result struct {
		Items []struct {
			ChannelNumber string `json:"ChannelNumber"`
		} `json:"Items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decoding Jellyfin channels: %w", err)
	}

	allowed := make(map[string]bool, len(result.Items))
	for _, item := range result.Items {
		if item.ChannelNumber != "" {
			allowed[item.ChannelNumber] = true
		}
	}
	return allowed, nil
}

// filterGuideChannels returns a new TVGuide containing only channels whose
// number (DisplayNames[1]) is in the allowed set, along with their programs.
func filterGuideChannels(g *guide.TVGuide, allowed map[string]bool) *guide.TVGuide {
	allowedIDs := make(map[string]bool)
	var channels []guide.Channel
	for _, ch := range g.Channels {
		number := ""
		if len(ch.DisplayNames) >= 3 {
			number = ch.DisplayNames[1].Name
		}
		if allowed[number] {
			channels = append(channels, ch)
			allowedIDs[ch.ID] = true
		}
	}

	var programs []guide.Program
	for _, p := range g.Programs {
		if allowedIDs[p.Channel] {
			programs = append(programs, p)
		}
	}

	var lineup []guide.LineupPosition
	for _, position := range g.Lineup {
		if allowed[position.ChannelNo] {
			lineup = append(lineup, position)
		}
	}

	return &guide.TVGuide{
		Channels: channels,
		Programs: programs,
		Lineup:   lineup,
		Source:   g.Source,
	}
}

// ---------- Main ----------

func main() {
	guideOnly := flag.Bool("guide-only", false, "Scrape once and exit (no server)")
	flag.Parse()

	if err := godotenv.Load(); err != nil {
		log.Println("No .env file found, using environment variables")
	}

	port := util.GetEnv("PORT", "8080")
	baseURL := util.GetEnv("BASE_URL", "")
	configPath := util.GetEnv("CONFIG_PATH", "config.json")
	configStore, configErr := appconfig.LoadStore(configPath)
	if configErr != nil {
		log.Printf("Configuration could not be loaded; /setup will remain available: %v", configErr)
	}

	jellyfinURL := strings.TrimRight(util.GetEnv("JELLYFIN_URL", ""), "/")
	jellyfinAPIKey := util.GetEnv("JELLYFIN_API_KEY", "")
	jellyfinConfigured := jellyfinURL != "" && jellyfinAPIKey != ""
	if jellyfinConfigured {
		log.Printf("Jellyfin Live TV integration enabled (%s)", jellyfinURL)
	}

	// Channel filter: only show channels available in Jellyfin
	channelFilterEnabled := util.GetEnv("JELLYFIN_CHANNEL_FILTER", "") != "" && jellyfinConfigured
	var channelFilter map[string]bool
	if channelFilterEnabled {
		cf, err := fetchJellyfinChannelNumbers(jellyfinURL, jellyfinAPIKey)
		if err != nil {
			log.Printf("Warning: could not fetch Jellyfin channels for filter: %v", err)
			log.Println("Channel filter will be retried on next scheduled scrape")
		} else {
			channelFilter = cf
			log.Printf("Channel filter enabled: %d Jellyfin channels", len(channelFilter))
		}
	}

	tmdbToken := util.GetEnv("TMDB_TOKEN", "")
	tmdbClient := tmdb.NewClient(tmdbToken, "tmdb_cache.json")
	if tmdbClient != nil {
		log.Println("TMDB integration enabled")
	} else {
		log.Println("No TMDB token configured, skipping image enrichment")
	}
	defer tmdbClient.Close()

	// --guide-only: always scrape, write output, exit
	if *guideOnly {
		config, configured, _ := configStore.Get()
		if !configured {
			log.Fatal("No provider is configured. Run server mode and open /setup, or provide complete GN_* environment settings.")
		}
		log.Println("Starting scrape (guide-only mode)...")
		if _, err := runScrape(config.Preferences(), tmdbClient, baseURL, channelFilter, config.Fingerprint(), nil, nil); err != nil {
			log.Fatalf("Scrape failed: %v", err)
		}
		log.Println("--guide-only: done")
		return
	}

	// Server mode starts immediately so first-run setup remains available while
	// the initial guide is generated in the background.
	var g *guide.TVGuide
	nextScrapeIn := 24 * time.Hour
	config, configured, source := configStore.Get()
	if configured {
		log.Printf("Active lineup: %s (%s)", config.Gracenote.ProviderName, source)
		_, xmltvErr := os.Stat("xmlguide.xmltv")
		cached, age, cacheOK := loadGuideCache(4*time.Hour, config.Fingerprint())
		if cacheOK && xmltvErr == nil {
			log.Printf("Loaded guide from cache (%s old), skipping initial scrape", age.Round(time.Second))
			g = cached
			if channelFilter != nil {
				before := len(g.Channels)
				g = filterGuideChannels(g, channelFilter)
				log.Printf("Channel filter: %d → %d channels (cached guide)", before, len(g.Channels))
			}
			nextScrapeIn = max(24*time.Hour-age, time.Hour)
		} else {
			invalidateCurrentGuideArtifacts()
			nextScrapeIn = 100 * time.Millisecond
			log.Println("A fresh guide will be generated in the background")
		}
	} else {
		log.Println("No provider configured; open /setup to choose a lineup")
	}

	state := &GuideState{}
	state.Update(g)
	guideChannels, guidePrograms := 0, 0
	if g != nil {
		guideChannels = len(g.Channels)
		guidePrograms = len(g.Programs)
	}
	guideStatus := newScrapeStatus(g != nil, guideChannels, guidePrograms)

	// Signal context for graceful shutdown
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	scrapeTrigger := make(chan struct{}, 1)
	setupHandlers := &setupServer{
		store:          configStore,
		providers:      web.NewProviderClient(),
		channelCounter: webProviderChannelCounter{},
		scrapeStatus:   guideStatus,
		onProviderSaved: func(changed bool) {
			if changed {
				state.Update(nil)
				invalidateCurrentGuideArtifacts()
			}
			guideStatus.queue("Guide build queued")
			queueScrape(scrapeTrigger)
		},
	}

	// Start background scraper
	if configured && nextScrapeIn < time.Second {
		log.Println("Initial scrape queued")
		guideStatus.queue("Initial guide build queued")
	} else {
		log.Printf("Next scrape in %s", nextScrapeIn.Round(time.Minute))
	}
	go startScraper(ctx, state, configStore, tmdbClient, baseURL, nextScrapeIn, scrapeTrigger, jellyfinURL, jellyfinAPIKey, channelFilterEnabled, guideStatus)

	// HTTP server
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleIndex(configStore))
	mux.HandleFunc("/setup", setupHandlers.handlePage)
	mux.HandleFunc("/api/setup/config", setupHandlers.handleConfig)
	mux.HandleFunc("/api/setup/providers", setupHandlers.handleProviders)
	mux.HandleFunc("/api/setup/provider", setupHandlers.handleProvider)
	mux.HandleFunc("/api/setup/status", setupHandlers.handleScrapeStatus)
	mux.HandleFunc("/xmlguide.xmltv", handleXMLTV(state))
	mux.HandleFunc("/api/guide.json", handleGuideJSON(state))
	mux.HandleFunc("/api/lineup.json", handleLineupJSON(state, configStore))
	mux.HandleFunc("/img", handleImage)
	mux.HandleFunc("/api/livetv/config", handleLiveTVConfig(jellyfinURL, jellyfinAPIKey))
	if jellyfinURL != "" && jellyfinAPIKey != "" {
		mux.HandleFunc("/api/livetv/channels", handleLiveTVChannels(jellyfinURL, jellyfinAPIKey))
		mux.HandleFunc("/api/livetv/tune", handleLiveTVTune(jellyfinURL, jellyfinAPIKey))
		mux.HandleFunc("/api/livetv/stop", handleLiveTVStop(jellyfinURL, jellyfinAPIKey))
	}

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: mux,
	}

	// Start server in background
	go func() {
		log.Printf("HTTP server listening on :%s", port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	// Wait for shutdown signal
	<-ctx.Done()
	log.Println("Shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP server shutdown error: %v", err)
	}

	log.Println("Goodbye")
}

// ---------- Enrichment helpers ----------

func xmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// replaces broken Gracenote thumbnail URLs with TMDB
// poster images, star ratings, dates, and descriptions.
func enrichProgramThumbnails(client *tmdb.Client, programs []guide.Program, progress ...func(completed, total int)) {
	if client == nil {
		return
	}

	// Phase 1: collect unique {title, isMovie} pairs
	type titleKey struct {
		title   string
		isMovie bool
	}
	seen := make(map[titleKey]bool)
	var unique []titleKey

	for _, p := range programs {
		title := strings.ToLower(html.UnescapeString(p.Title))
		isMovie := false
		for _, cat := range p.Categories {
			if cat.Name == "movie" {
				isMovie = true
				break
			}
		}
		k := titleKey{title: title, isMovie: isMovie}
		if !seen[k] {
			seen[k] = true
			unique = append(unique, k)
		}
	}

	log.Printf("TMDB: looking up %d unique titles", len(unique))
	for _, update := range progress {
		if update != nil {
			update(0, len(unique))
		}
	}

	// Phase 2: lookup each unique title
	results := make(map[titleKey]tmdb.CacheEntry)
	for index, k := range unique {
		results[k] = client.Lookup(k.title, k.isMovie)
		for _, update := range progress {
			if update != nil {
				update(index+1, len(unique))
			}
		}
	}

	// Phase 3: apply results back to programs
	enriched := 0
	for i := range programs {
		title := strings.ToLower(html.UnescapeString(programs[i].Title))
		isMovie := false
		for _, cat := range programs[i].Categories {
			if cat.Name == "movie" {
				isMovie = true
				break
			}
		}
		entry := results[titleKey{title: title, isMovie: isMovie}]
		if entry.TMDBID == 0 && entry.ImageURL == "" && entry.Rating == 0 {
			continue
		}
		enriched++
		if entry.ImageURL != "" {
			programs[i].IconSrc = entry.ImageURL
			programs[i].Images = []guide.Image{{
				URL:    entry.ImageURL,
				Type:   "poster",
				Size:   "3",
				Orient: "P",
				System: "tmdb",
			}}
		}
		if entry.Rating > 0 {
			programs[i].StarRating = fmt.Sprintf("%.1f/10", entry.Rating)
		}
		if entry.Year != "" {
			programs[i].Date = entry.Year
		}
		if entry.Overview != "" && programs[i].Description == "Unavailable" {
			programs[i].Description = xmlEscape(entry.Overview)
		}
		if entry.OrigLanguage != "" {
			programs[i].OrigLanguage = entry.OrigLanguage
		}
		if entry.TMDBID != 0 {
			tmdbEpNum := fmt.Sprintf("%d", entry.TMDBID)
			if !isMovie {
				tmdbEpNum = fmt.Sprintf("series/%d", entry.TMDBID)
			}
			programs[i].EpisodeNumbers = append(programs[i].EpisodeNumbers, guide.EpisodeNumber{
				System:        "themoviedb.org",
				EpisodeNumber: tmdbEpNum,
			})
		}
	}

	log.Printf("TMDB: enriched %d/%d programs", enriched, len(programs))
}

// fixDeadImageURLs rewrites program image URLs pointing to the defunct
// zap2it.tmsimg.com host to use tmsimg.com directly, which still serves images.
func fixDeadImageURLs(programs []guide.Program) {
	fixed := 0
	for i := range programs {
		if programs[i].IconSrc != "" && strings.Contains(programs[i].IconSrc, "zap2it.tmsimg.com") {
			programs[i].IconSrc = strings.Replace(programs[i].IconSrc, "zap2it.tmsimg.com", "tmsimg.com", 1)
			fixed++
		}
		for j := range programs[i].Images {
			if strings.Contains(programs[i].Images[j].URL, "zap2it.tmsimg.com") {
				programs[i].Images[j].URL = strings.Replace(programs[i].Images[j].URL, "zap2it.tmsimg.com", "tmsimg.com", 1)
				fixed++
			}
		}
	}
	if fixed > 0 {
		log.Printf("Fixed %d zap2it image URLs to use tmsimg.com", fixed)
	}
}

// resolves channel logos from the tv-logo/tv-logos repo,
// replacing dead Gracenote icon URLs with verified GitHub-hosted PNGs.
// rewriteImageURLs routes every image URL through the local /img proxy.
func rewriteImageURLs(baseURL string, channels []guide.Channel, lineup []guide.LineupPosition, programs []guide.Program) {
	proxy := strings.TrimRight(baseURL, "/") + "/img?url="
	rewrite := func(u string) string {
		if u == "" {
			return ""
		}
		return proxy + neturl.QueryEscape(u)
	}
	for i := range channels {
		channels[i].IconURL = rewrite(channels[i].IconURL)
	}
	for i := range lineup {
		lineup[i].LogoURL = rewrite(lineup[i].LogoURL)
	}
	for i := range programs {
		programs[i].IconSrc = rewrite(programs[i].IconSrc)
		for j := range programs[i].Images {
			programs[i].Images[j].URL = rewrite(programs[i].Images[j].URL)
		}
	}
}

// propagateChannelLogos copies each station's resolved icon onto every lineup
// position carrying that station, so logo resolution stays keyed by station.
func propagateChannelLogos(channels []guide.Channel, lineup []guide.LineupPosition) {
	byStation := make(map[string]string, len(channels))
	for _, ch := range channels {
		byStation[ch.ID] = ch.IconURL
	}
	for i := range lineup {
		if logo, ok := byStation[lineup[i].StationID]; ok {
			lineup[i].LogoURL = logo
		}
	}
}

func enrichChannelIcons(client *tvlogo.Client, channels []guide.Channel) {
	if client == nil {
		return
	}

	log.Printf("TV logos: resolving icons for %d channels", len(channels))

	enriched := 0
	for i := range channels {
		logoURL := client.Resolve(channels[i].ID, channels[i].CallSign, channels[i].Affiliate, channels[i].ChannelNo)
		if logoURL != "" {
			channels[i].IconURL = logoURL
			enriched++
		} else {
			channels[i].IconURL = ""
		}
	}

	log.Printf("TV logos: enriched %d/%d channels", enriched, len(channels))
}
