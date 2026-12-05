package admin

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
	toml "github.com/pelletier/go-toml"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/mxpv/podsync/pkg/config"
	"github.com/mxpv/podsync/pkg/model"
	"github.com/mxpv/podsync/services/update"
)

// maxBodyBytes caps request bodies accepted by the admin API.
const maxBodyBytes = 1 << 20 // 1 MB

// configSections are the config.toml blocks manageable through the API.
var configSections = map[string]bool{
	"server":     true,
	"storage":    true,
	"tokens":     true,
	"feeds":      true,
	"downloader": true,
	"log":        true,
}

// liveApplySections are hot-applied by the scheduler's reload loop; all other
// sections are persisted to disk but only take effect after a restart.
var liveApplySections = map[string]bool{
	"feeds":  true,
	"tokens": true,
}

type updateResponse struct {
	Status          string `json:"status"`
	ETag            string `json:"etag"`
	Applied         bool   `json:"applied"`
	RestartRequired bool   `json:"restart_required,omitempty"`
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	cfg := s.store.Get()

	w.Header().Set("ETag", s.store.ETag())
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"server":     cfg.Server,
		"storage":    cfg.Storage,
		"log":        cfg.Log,
		"database":   cfg.Database,
		"feeds":      cfg.Feeds,
		"tokens":     redactTokens(cfg.Tokens),
		"downloader": cfg.Downloader,
		"cleanup":    cfg.Cleanup,
	})
}

func (s *Server) handleGetSection(w http.ResponseWriter, r *http.Request) {
	section := r.PathValue("section")
	if !configSections[section] {
		writeError(w, http.StatusNotFound, "unknown config section")
		return
	}

	cfg := s.store.Get()

	var payload interface{}
	switch section {
	case "server":
		payload = cfg.Server
	case "storage":
		payload = cfg.Storage
	case "tokens":
		payload = redactTokens(cfg.Tokens)
	case "feeds":
		payload = cfg.Feeds
	case "downloader":
		payload = cfg.Downloader
	case "log":
		payload = cfg.Log
	}

	w.Header().Set("ETag", s.store.ETag())
	writeJSON(w, http.StatusOK, payload)
}

// handlePutSection replaces an entire config section. The section's previous
// content (including its comments) is replaced wholesale; comments in all
// other sections are preserved.
func (s *Server) handlePutSection(w http.ResponseWriter, r *http.Request) {
	section := r.PathValue("section")
	if !configSections[section] {
		writeError(w, http.StatusNotFound, "unknown config section")
		return
	}

	payload, err := decodeBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	frag, err := tomlFragment(payload, section)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot represent payload as TOML: "+err.Error())
		return
	}

	_, err = s.store.Update(ifMatchHeader(r), func(doc *tomledit.Document) error {
		removeKeyPrefix(doc, parser.Key{section})
		spliceFragment(doc, frag)
		return nil
	})
	if err != nil {
		writeUpdateError(w, err)
		return
	}

	live := liveApplySections[section]
	writeJSON(w, http.StatusOK, updateResponse{
		Status:          "saved",
		ETag:            s.store.ETag(),
		Applied:         live,
		RestartRequired: !live,
	})
}

func inferProvider(rawURL string) string {
	lower := strings.ToLower(rawURL)
	switch {
	case strings.HasPrefix(lower, "file://"):
		return "localjson"
	case strings.Contains(lower, "youtube.com") || strings.Contains(lower, "youtu.be"):
		return "youtube"
	case strings.Contains(lower, "rumble.com"):
		return "rumble"
	case strings.Contains(lower, "odysee.com"):
		return "odysee"
	case strings.Contains(lower, "vimeo.com"):
		return "vimeo"
	case strings.Contains(lower, "soundcloud.com"):
		return "soundcloud"
	case strings.Contains(lower, "twitch.tv"):
		return "twitch"
	default:
		return ""
	}
}

func (s *Server) handleListFeeds(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Get()

	type feedSummary struct {
		ID           string    `json:"id"`
		URL          string    `json:"url"`
		Format       string    `json:"format"`
		Quality      string    `json:"quality"`
		Title        string    `json:"title,omitempty"`
		Author       string    `json:"author,omitempty"`
		CoverArt     string    `json:"cover_art,omitempty"`
		Provider     string    `json:"provider,omitempty"`
		UpdatePeriod string    `json:"update_period,omitempty"`
		OPML         bool      `json:"opml"`
		EpisodeCount int       `json:"episode_count"`
		FailedCount  int       `json:"failed_count"`
		UpdatedAt    time.Time `json:"updated_at,omitzero"`
	}

	summaries := make([]feedSummary, 0, len(cfg.Feeds))
	for id, f := range cfg.Feeds {
		sum := feedSummary{
			ID:       id,
			URL:      f.URL,
			Format:   string(f.Format),
			Quality:  string(f.Quality),
			Title:    f.Custom.Title,
			Author:   f.Custom.Author,
			CoverArt: f.Custom.CoverArt,
			Provider: inferProvider(f.URL),
			OPML:     f.OPML,
		}
		if f.UpdatePeriod > 0 {
			sum.UpdatePeriod = f.UpdatePeriod.String()
		}

		if s.db != nil {
			if dbFeed, err := s.db.GetFeed(r.Context(), id); err == nil && dbFeed != nil {
				if sum.Title == "" {
					sum.Title = dbFeed.Title
				}
				if sum.Author == "" && dbFeed.Author != "<notfound>" {
					sum.Author = dbFeed.Author
				}
				if sum.CoverArt == "" {
					sum.CoverArt = dbFeed.CoverArt
				}
				if dbFeed.Provider != "" {
					sum.Provider = string(dbFeed.Provider)
				}
				sum.UpdatedAt = dbFeed.UpdatedAt
			}
			_ = s.db.WalkEpisodes(r.Context(), id, func(ep *model.Episode) error {
				switch ep.Status {
				case model.EpisodeDownloaded:
					sum.EpisodeCount++
				case model.EpisodeError:
					sum.FailedCount++
				}
				return nil
			})
		}

		summaries = append(summaries, sum)
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].ID < summaries[j].ID })

	w.Header().Set("ETag", s.store.ETag())
	writeJSON(w, http.StatusOK, summaries)
}

func (s *Server) handleGetFeed(w http.ResponseWriter, r *http.Request) {
	feedID := r.PathValue("id")

	feedConfig, ok := s.store.Get().Feeds[feedID]
	if !ok {
		writeError(w, http.StatusNotFound, "feed not found")
		return
	}

	w.Header().Set("ETag", s.store.ETag())
	writeJSON(w, http.StatusOK, feedConfig)
}

// handlePutFeed creates or replaces a single feed block.
func (s *Server) handlePutFeed(w http.ResponseWriter, r *http.Request) {
	feedID := r.PathValue("id")

	payload, err := decodeBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	frag, err := tomlFragment(payload, "feeds", feedID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot represent payload as TOML: "+err.Error())
		return
	}

	_, err = s.store.Update(ifMatchHeader(r), func(doc *tomledit.Document) error {
		removeKeyPrefix(doc, parser.Key{"feeds", feedID})
		spliceFragment(doc, frag)
		return nil
	})
	if err != nil {
		writeUpdateError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, updateResponse{
		Status:  "saved",
		ETag:    s.store.ETag(),
		Applied: true,
	})
}

func (s *Server) handleDeleteFeed(w http.ResponseWriter, r *http.Request) {
	feedID := r.PathValue("id")

	if _, ok := s.store.Get().Feeds[feedID]; !ok {
		writeError(w, http.StatusNotFound, "feed not found")
		return
	}

	_, err := s.store.Update(ifMatchHeader(r), func(doc *tomledit.Document) error {
		removeKeyPrefix(doc, parser.Key{"feeds", feedID})
		return nil
	})
	if err != nil {
		writeUpdateError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, updateResponse{
		Status:  "deleted",
		ETag:    s.store.ETag(),
		Applied: true,
	})
}

func (s *Server) handleReload(w http.ResponseWriter, _ *http.Request) {
	if err := s.reload(); err != nil {
		writeError(w, http.StatusInternalServerError, "reload failed: "+err.Error())
		return
	}

	writeJSON(w, http.StatusOK, updateResponse{
		Status:  "reloaded",
		ETag:    s.store.ETag(),
		Applied: true,
	})
}

// decodeBody parses a JSON object body, converting json.Number values to
// int64/float64 so the TOML encoder emits proper integer literals.
func decodeBody(r *http.Request) (map[string]interface{}, error) {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.UseNumber()

	var payload map[string]interface{}
	if err := dec.Decode(&payload); err != nil {
		return nil, err
	}

	normalizeJSON(payload)
	return payload, nil
}

func normalizeJSON(v interface{}) interface{} {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		if f, err := t.Float64(); err == nil {
			return f
		}
		return t.String()
	case map[string]interface{}:
		for k, val := range t {
			t[k] = normalizeJSON(val)
		}
		return t
	case []interface{}:
		for i, val := range t {
			t[i] = normalizeJSON(val)
		}
		return t
	default:
		return v
	}
}

// tomlFragment renders payload as a TOML document rooted at the given key path
// (e.g. path "feeds", "ID1" produces a [feeds.ID1] table).
func tomlFragment(payload map[string]interface{}, path ...string) (*tomledit.Document, error) {
	wrapped := payload
	for i := len(path) - 1; i >= 0; i-- {
		wrapped = map[string]interface{}{path[i]: wrapped}
	}

	tree, err := toml.TreeFromMap(wrapped)
	if err != nil {
		return nil, err
	}

	text, err := tree.ToTomlString()
	if err != nil {
		return nil, err
	}

	return tomledit.Parse(strings.NewReader(text))
}

// removeKeyPrefix removes every section and key-value mapping whose full key
// path starts with prefix, including nested tables (e.g. prefix {feeds, ID1}
// also removes [feeds.ID1.filters]).
func removeKeyPrefix(doc *tomledit.Document, prefix parser.Key) {
	hasPrefix := func(name parser.Key) bool {
		if len(name) < len(prefix) {
			return false
		}
		for i, part := range prefix {
			if name[i] != part {
				return false
			}
		}
		return true
	}

	filterItems := func(sectionName parser.Key, items []parser.Item) []parser.Item {
		var kept []parser.Item
		for _, item := range items {
			if kv, ok := item.(*parser.KeyValue); ok {
				full := append(append(parser.Key{}, sectionName...), kv.Name...)
				if hasPrefix(full) {
					continue
				}
			}
			kept = append(kept, item)
		}
		return kept
	}

	if doc.Global != nil {
		doc.Global.Items = filterItems(nil, doc.Global.Items)
	}

	var kept []*tomledit.Section
	for _, section := range doc.Sections {
		if section.Heading != nil && hasPrefix(section.Name) {
			continue
		}
		var name parser.Key
		if section.Heading != nil {
			name = section.Name
		}
		section.Items = filterItems(name, section.Items)
		kept = append(kept, section)
	}
	doc.Sections = kept
}

// spliceFragment appends the fragment's content to the document. Sections that
// already exist in the document (e.g. the [feeds] parent table when adding a
// new [feeds.X]) are merged into the existing section rather than appended,
// since TOML forbids duplicate table headers. Array-of-tables headings
// ([[feeds.ID.post_episode_download]]) are the exception: each occurrence is a
// separate element, so they are always appended and never merged.
func spliceFragment(doc, frag *tomledit.Document) {
	if frag.Global != nil && len(frag.Global.Items) > 0 {
		if doc.Global == nil {
			doc.Global = frag.Global
		} else {
			doc.Global.Items = append(doc.Global.Items, frag.Global.Items...)
		}
	}

	existing := make(map[string]*tomledit.Section)
	for _, section := range doc.Sections {
		if section.Heading != nil && !section.IsArray {
			existing[keyString(section.Name)] = section
		}
	}

	for _, section := range frag.Sections {
		if section.Heading != nil && !section.IsArray {
			if present, ok := existing[keyString(section.Name)]; ok {
				present.Items = append(present.Items, section.Items...)
				continue
			}
			existing[keyString(section.Name)] = section
		}
		doc.Sections = append(doc.Sections, section)
	}
}

func keyString(k parser.Key) string {
	return strings.Join(k, ".")
}

func redactTokens(tokens map[model.Provider]config.StringSlice) map[string][]string {
	redacted := make(map[string][]string, len(tokens))
	for provider, list := range tokens {
		keys := make([]string, 0, len(list))
		for _, token := range list {
			keys = append(keys, redactToken(token))
		}
		redacted[string(provider)] = keys
	}
	return redacted
}

// redactToken hides all but the last 4 characters of an API key.
func redactToken(token string) string {
	if len(token) <= 4 {
		return "****"
	}
	return "****" + token[len(token)-4:]
}

func ifMatchHeader(r *http.Request) string {
	return strings.Trim(strings.TrimSpace(r.Header.Get("If-Match")), `"`)
}

// writeUpdateError maps store.Update failures to HTTP statuses: 412 for ETag
// conflicts, 500 for persistence failures, 400 for everything else
// (validation, malformed payloads).
func writeUpdateError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, config.ErrConflict):
		writeError(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, config.ErrWriteFailed):
		writeError(w, http.StatusInternalServerError, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Fixed messages for the sync routes. Raw error text from the scheduler or the
// providers is logged, never returned: it can contain URLs and credentials.
const (
	msgSyncUnavailable = "manual sync is not available"
	msgSyncFailed      = "sync request failed"
	msgSyncRefused     = "sync request refused"
)

// syncRefusal is the body of a 429 answer to a sync request.
type syncRefusal struct {
	Error      string    `json:"error"`
	Reason     string    `json:"reason"`
	RetryAfter time.Time `json:"retry_after"`
}

// writeRetryAfter sets the Retry-After header (whole seconds, at least 1).
func writeRetryAfter(w http.ResponseWriter, until time.Time) {
	seconds := int(math.Ceil(time.Until(until).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
}

// handleSyncFeed queues a manual update of one feed: 202 when it is queued (or
// already was), 404 for an unknown feed, 429 with Retry-After while the feed is
// rate limited or was synced manually a moment ago.
func (s *Server) handleSyncFeed(w http.ResponseWriter, r *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	status, err := s.syncer.SyncNow(r.PathValue("id"))

	var refused *update.RefusedError
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, status)
	case errors.Is(err, update.ErrUnknownFeed):
		writeError(w, http.StatusNotFound, "feed not found")
	case errors.As(err, &refused):
		writeRetryAfter(w, refused.RetryAfter)
		writeJSON(w, http.StatusTooManyRequests, syncRefusal{
			Error:      msgSyncRefused,
			Reason:     refused.Reason,
			RetryAfter: refused.RetryAfter,
		})
	default:
		log.WithError(err).Error("manual sync request failed")
		writeError(w, http.StatusInternalServerError, msgSyncFailed)
	}
}

// handleSyncAll queues a manual update of every feed. The answer is 202 with
// the lists of queued and refused feeds; if every feed was refused it is 429
// with Retry-After set to the earliest retry time.
func (s *Server) handleSyncAll(w http.ResponseWriter, _ *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	result, err := s.syncer.SyncAll()
	if err != nil {
		log.WithError(err).Error("manual sync-all request failed")
		writeError(w, http.StatusInternalServerError, msgSyncFailed)
		return
	}

	if result.Queued == nil {
		result.Queued = []string{}
	}
	if result.Refused == nil {
		result.Refused = []update.RefusedFeed{}
	}

	if len(result.Queued) == 0 && len(result.Refused) > 0 {
		earliest := result.Refused[0].RetryAfter
		for _, refused := range result.Refused[1:] {
			if refused.RetryAfter.Before(earliest) {
				earliest = refused.RetryAfter
			}
		}
		writeRetryAfter(w, earliest)
		writeJSON(w, http.StatusTooManyRequests, result)
		return
	}

	writeJSON(w, http.StatusAccepted, result)
}

func (s *Server) handleSyncStatus(w http.ResponseWriter, _ *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	writeJSON(w, http.StatusOK, s.syncer.Status())
}

// Fixed messages for the episode routes.
const (
	msgEpisodesFailed   = "could not list failed episodes"
	msgRetryFailed      = "episode retry failed"
	msgDeleteFailed     = "episode deletion failed"
	msgEpisodeNotFailed = "episode download has not failed"
)

// handleFailedEpisodes lists the episodes of one feed whose latest download
// failed, with their retry state: 200, or 404 for an unknown feed.
func (s *Server) handleFailedEpisodes(w http.ResponseWriter, r *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	list, err := s.syncer.FailedEpisodes(r.Context(), r.PathValue("id"))
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, list)
	case errors.Is(err, update.ErrUnknownFeed):
		writeError(w, http.StatusNotFound, "feed not found")
	default:
		log.WithError(err).Error("listing failed episodes failed")
		writeError(w, http.StatusInternalServerError, msgEpisodesFailed)
	}
}

// episodeRetry is the body of a 202 answer to an episode retry request.
type episodeRetry struct {
	FeedID    string `json:"feed_id"`
	EpisodeID string `json:"episode_id"`
	// Queued is true when a manual sync of the feed is queued (or already
	// was). When the sync was refused, Reason and RetryAfter say why and the
	// episode is tried by the next update that runs.
	Queued     bool              `json:"queued"`
	Reason     string            `json:"reason,omitempty"`
	RetryAfter time.Time         `json:"retry_after,omitzero"`
	Status     update.FeedStatus `json:"status"`
}

// handleRetryEpisode forgets the failed download attempts of one episode and
// queues a manual sync of its feed. The answer is 202 once the episode was
// reset, even if the sync itself was refused (the next update then tries it);
// 404 for an unknown feed or episode; 409 if the episode has not failed.
func (s *Server) handleRetryEpisode(w http.ResponseWriter, r *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	var (
		feedID    = r.PathValue("id")
		episodeID = r.PathValue("episode")
	)

	status, err := s.syncer.RetryEpisode(feedID, episodeID)
	answer := episodeRetry{FeedID: feedID, EpisodeID: episodeID, Status: status}

	var refused *update.RefusedError
	switch {
	case err == nil:
		answer.Queued = true
		writeJSON(w, http.StatusAccepted, answer)
	case errors.As(err, &refused):
		answer.Reason = refused.Reason
		answer.RetryAfter = refused.RetryAfter
		writeJSON(w, http.StatusAccepted, answer)
	case errors.Is(err, update.ErrUnknownFeed):
		writeError(w, http.StatusNotFound, "feed not found")
	case errors.Is(err, update.ErrUnknownEpisode):
		writeError(w, http.StatusNotFound, "episode not found")
	case errors.Is(err, update.ErrEpisodeNotFailed):
		writeError(w, http.StatusConflict, msgEpisodeNotFailed)
	default:
		log.WithError(err).Error("episode retry request failed")
		writeError(w, http.StatusInternalServerError, msgRetryFailed)
	}
}

// handleDeleteEpisode purges one episode's media file, marks it cleaned so it
// is neither served nor re-downloaded, and rebuilds the feed XML. Returns 200
// on success, 404 for an unknown feed or episode.
func (s *Server) handleDeleteEpisode(w http.ResponseWriter, r *http.Request) {
	if s.syncer == nil {
		writeError(w, http.StatusServiceUnavailable, msgSyncUnavailable)
		return
	}

	var (
		feedID    = r.PathValue("id")
		episodeID = r.PathValue("episode")
	)

	err := s.syncer.DeleteEpisode(r.Context(), feedID, episodeID)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]string{
			"status":     "deleted",
			"feed_id":    feedID,
			"episode_id": episodeID,
		})
	case errors.Is(err, update.ErrUnknownFeed):
		writeError(w, http.StatusNotFound, "feed not found")
	case errors.Is(err, update.ErrUnknownEpisode):
		writeError(w, http.StatusNotFound, "episode not found")
	default:
		log.WithError(err).Error("episode delete request failed")
		writeError(w, http.StatusInternalServerError, msgDeleteFailed)
	}
}
