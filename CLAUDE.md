# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Podsync is a Go-based service that converts YouTube, Vimeo, Odysee, Rumble, SoundCloud, Twitch, and local JSON playlist sources into podcast feeds. It downloads video/audio content and generates RSS feeds that can be consumed by podcast clients. The repository also includes an optional Python companion service (`scout/`) for automated YouTube interview discovery.

## Key Architecture Components

### Main Application (`cmd/podsync/`)
- **main.go**: Entry point with CLI argument parsing, signal handling, and service orchestration
- **config.go**: TOML configuration loading and validation with defaults

### Core Packages (`pkg/`)
- **builder/**: Media builders for supported platforms (YouTube, Vimeo, Odysee, Rumble, SoundCloud, Twitch, Local JSON)
- **feed/**: RSS/podcast feed generation and management, OPML export, hooks, API key rotation
- **db/**: BadgerDB-based storage for metadata and state
- **fs/**: Storage abstraction supporting local filesystem and S3-compatible storage
- **model/**: Core data structures and domain models
- **ytdl/**: YouTube-dl wrapper for media downloading

### Services (`services/`)
- **update/**: Feed update orchestration and scheduling (scheduler.go: cron + single-consumer update loop + config hot-reload; queue.go: two-lane de-duplicating queue; sync.go: manual "Sync now" API and in-memory status; retry.go: retry policy for failed downloads; episodes.go: failed-episode listing and reset for the admin API), episode filtering via matcher.go
- **web/**: HTTP server for serving podcast feeds, media files, and health checks
- **admin/**: Administrative HTTP API (config reads/edits, hot reload, manual sync) plus the embedded `/admin/` page (`ui/`); disabled by default, separate port unless `admin.mount_on_server`
- **migrate/**: Filename migration tooling for transitioning to custom filename templates

### Configuration Engine (`pkg/config/`)
- **config.go**: TOML configuration model, loading, defaults, env overrides and validation
- **store.go**: Runtime owner of config.toml — thread-safe read/mutate/validate/atomic-write with ETag-based concurrency control; publishes new snapshots to a coalescing reload channel consumed by the update scheduler

### Companion Service (`scout/`)
- **app/main.py**: FastAPI app factory (`create_app`), background scan scheduler, security headers, CSRF/Bearer auth middleware, and `/scout/` UI + REST API routes
- **app/scanner.py**: Discovery orchestration, 3-tier channel policy evaluation, English-only pre-filter, longest-first same-channel clip detection, batched Ollama classification, and feed updates
- **app/youtube.py**: YouTube Data API v3 client with key rotation, search, video detail/duration parsing, and channel subscriber/uploads lookup
- **app/ollama.py**: Local Ollama `/api/chat` and `/api/tags` client with prompt-injection delimiting, `<think>` stripping, and subscriber-count fallback
- **app/feed_writer.py**: Atomic JSON playlist writer consumed by Podsync's `LocalJSONBuilder`
- **app/podsync_client.py**: Podsync Admin API client for triggering sync (`POST /admin/feeds/{id}/sync`, with `429 Retry-After` coalesced retry) and purging episodes (`DELETE /admin/feeds/{id}/episodes/{episode}`)
- **app/db.py**: SQLite persistence (`episodes`, `channels`, `people`, `settings`, `scan_runs`)
- **app/static/**: Vanilla JS/CSS triage UI rendered via DOM APIs only (`textContent`, never `innerHTML`)

### Key Dependencies
- youtube-dl/yt-dlp for media downloading
- BadgerDB for local storage
- go-toml for configuration
- robfig/cron for scheduling
- AWS SDK for S3 storage

## Episode Lifecycle

Understanding how episodes flow through the system:

### Discovery Phase
- Episodes are discovered during feed updates via platform APIs (YouTube Data API v3, Vimeo API, SoundCloud, Twitch)
- `updateFeed()` in `services/update/updater.go:99-154` queries the platform API
- New episodes are stored in BadgerDB with status `EpisodeNew`
- Episodes matching feed URL are identified by provider-specific parsing in `pkg/builder/`

### Download Phase
- `fetchEpisodes()` iterates episodes with status `EpisodeNew` or `EpisodeError`
- Episodes are filtered by match rules (title, description, duration, age) in `services/update/matcher.go:27-72`
- Only `page_size` episodes are queued per update cycle (default 50)
- Downloads happen to temp directory first, then copied to storage to prevent incomplete files
- On success: status set to `EpisodeDownloaded` with file size recorded, and the failure record cleared
- On failure: status set to `EpisodeError`; the retry policy below decides when it is attempted again

### Retry Policy for Failed Downloads (`services/update/retry.go`)
- yt-dlp reports a temporary breakage (e.g. a YouTube player change) with the same text as a really unavailable video ("Requested format is not available"), so the policy never reads the error; it spaces attempts in time instead
- Each failure records `Retries`, `FirstFailedAt`, `LastFailedAt` and `FailedVersion` (the yt-dlp version that made the attempt) on the episode
- Backoff from the latest failure: 1h, 2h, 4h, 8h, 16h, then every 24h (5 minutes of slack so hourly feeds retry on the next cycle). Extra update cycles, such as the one every container restart runs, do not use up attempts. Waiting episodes don't take a `page_size` slot
- Given up only after at least 5 failed attempts spanning at least 14 days (deleted, private or geo-blocked videos that stay listed; vanished ones are removed from the database anyway)
- An episode whose latest failure was made by a different yt-dlp version is retried at once, waiting or given up: one attempt per version. `ytdl.YoutubeDl.Version()` is re-read after every self-update
- Records written before this policy (Retries but no timestamps) are retried at the next update; their 14-day window starts with that attempt
- Manual reset: `POST /admin/feeds/{id}/episodes/{episode}/retry` (admin API)

### Cleanup Phase (Important!)
- `cleanup()` in `updater.go:373-441` runs AFTER each successful update cycle
- **Only triggered if `clean.keep_last` is configured** (global or per-feed)
- Keeps most recent N episodes by PubDate (descending order)
- Deleted episodes have status changed to `EpisodeCleaned` and title/description cleared
- **Files are deleted from storage but database records are retained**
- This is a soft-delete: episodes remain in the database forever

### Manual sync ("Sync now")
- `Scheduler.SyncNow(feedID)` / `SyncAll()` / `Status()` (sync.go) feed the same `Manager.Update` as the cron path with the same feed config; there is no second pipeline
- `updateQueue` (queue.go) has a manual lane and a scheduled lane, at most one pending entry per feed (a manual push promotes a pending scheduled entry), and never blocks producers. The Run goroutine pops manual first and is the only consumer, so two updates never run at once
- A scheduled run checks `shouldYield` between episode downloads (never during one). When a manual request for another feed is waiting it stops the batch, still runs cleanup and feed generation, and the feed returns to the head of the scheduled lane. Manual runs never yield
- A request for the feed that is updating right now queues exactly one follow-up. Requests are refused (429) while the feed is in a rate-limit backoff and for 30 seconds after that feed's last manual run (`ManualSyncSpacing`)
- `Manager.Update` returns `(Result, error)`: episodes discovered/downloaded/failed, whether it was skipped for backoff (with the retry time), rate limited or interrupted, and a fixed `ErrorCategory`. Status lives in memory only and is lost on restart; raw errors go to the log only
- Concurrency: `Scheduler.mu` guards the `manager` pointer, `statusMu` guards `statuses`/`lastManual`, `updateQueue.mu` guards the lanes. Lock order is `statusMu`, then the queue lock. `s.feeds`, `s.entries` and the cron table belong to the Run goroutine; HTTP-side code resolves feeds through the store snapshot

### Episode Removal from Database
- Episodes are removed from the database only if they:
  1. Are no longer returned by the platform API, AND
  2. Have status `EpisodeNew` (never downloaded)
- Episodes with status `EpisodeDownloaded` or `EpisodeCleaned` are NEVER removed from the database
- There is NO mechanism to compact or prune the database of old episode records

## Database Behavior (BadgerDB)

### Data Storage
- Uses versioned keyspace: `podsync/v1/`
- Key prefixes: `feed/{feedID}` for feeds, `episode/{feedID}/{episodeID}` for episodes
- Both use JSON serialization
- Records are append-only; deleted episodes remain with `EpisodeCleaned` status

### Database Growth and Limitations
- **Database grows indefinitely** as new episodes are discovered
- Deleted/cleaned episodes remain in DB forever (not physically removed)
- **No built-in compaction or garbage collection** mechanism
- No configuration option to prune old episode records
- `keep_last` only deletes files, not database records
- For very large feeds, database file size can grow significantly over time

### Configuration Options
```toml
[database]
dir = "/path/to/db"  # defaults to {config_dir}/db

[database.badger]
truncate = true      # enable value log truncation
file_io = true       # use file I/O instead of mmap
```

## Configuration Reference

### Feed Configuration (`[feeds.{ID}]`)
```toml
[feeds.my_feed]
url = "https://youtube.com/..."        # Required: platform URL
page_size = 50                         # Episodes to fetch per update (default 50)
update_period = "6h"                   # How often to check (default 6h)
cron_schedule = "0 */6 * * *"          # Cron expression (overrides update_period)
quality = "high"                       # "high" or "low" (default "high")
format = "video"                       # "audio", "video", or "custom"
max_height = 720                       # Maximum video height (720, 1080, 1440, etc.)
playlist_sort = "desc"                 # "asc" or "desc" for playlist ordering
filename_template = "{{id}}"           # Tokens: {{id}}, {{title}}, {{pub_date}}, {{feed_id}}
opml = true                            # Include in OPML export
private_feed = false                   # Don't index by podcast aggregators
youtube_dl_args = ["--arg1", "val"]    # Additional youtube-dl arguments

[feeds.my_feed.custom_format]          # When format = "custom"
youtube_dl_format = "bestvideo+bestaudio"
extension = "mkv"

[feeds.my_feed.clean]
keep_last = 10                         # Keep only N most recent episodes (deletes files, not DB records)

[feeds.my_feed.filters]
title = "regex pattern"                # Include if title matches
not_title = "regex pattern"            # Exclude if title matches
description = "regex pattern"          # Include if description matches
not_description = "regex pattern"      # Exclude if description matches
min_duration = 60                      # Minimum duration in seconds
max_duration = 3600                    # Maximum duration in seconds
min_age = 1                            # Skip episodes newer than N days
max_age = 365                          # Skip episodes older than N days
```

### Filter Examples

All filters are evaluated with AND logic — an episode must satisfy every configured filter to be downloaded. Use [Go regular expression syntax](https://pkg.go.dev/regexp/syntax) to express complex conditions within a single filter field.

**Exclude episodes with any of several keywords** (OR logic via regex alternation):
```toml
[feeds.my_feed.filters]
# Exclude episodes whose title contains "Live", "LIVE", "Q&A", or "q&a"
not_title = "(?i)(live|q&a)"
```

**Include only episodes matching any of several keywords**:
```toml
[feeds.my_feed.filters]
# Include only episodes whose title contains "tutorial", "how-to", or "guide" (case-insensitive)
title = "(?i)(tutorial|how.to|guide)"
```

**Combine title and duration filters** (both conditions must be satisfied):
```toml
[feeds.my_feed.filters]
# Exclude short clips and previews AND require a minimum duration of 10 minutes
not_title = "(?i)(short clip|preview|trailer)"
min_duration = 600
```

**Match a phrase** (use `\b` for word boundaries or anchor patterns with `^`/`$`):
```toml
[feeds.my_feed.filters]
# Include only episodes that contain the exact phrase "full episode" (case-insensitive)
title = "(?i)full episode"
```

> **Note**: `title` and `description` filters include episodes that match; `not_title` and `not_description` exclude episodes that match. Duration and age filters always exclude episodes outside the specified range.

```toml
[feeds.my_feed.custom]                 # Override feed metadata
title = "Custom Title"
description = "Custom description"
author = "Author Name"
link = "https://example.com"
cover_art = "https://example.com/image.jpg"
cover_art_quality = "high"             # "high" or "low"
category = "Technology"
subcategories = ["Software How-To"]
explicit = false
lang = "en"
ownerName = "Owner"
ownerEmail = "owner@example.com"
```

### Hooks Configuration
```toml
[feeds.my_feed.hooks.on_episode_download]
command = ["notify-send", "Downloaded: ${EPISODE_TITLE}"]
timeout = 60  # seconds

[feeds.my_feed.hooks.on_episode_download_error]
command = ["logger", "Failed: ${ERROR_MESSAGE}"]
timeout = 60
```
Environment variables available: `EPISODE_FILE`, `FEED_NAME`, `EPISODE_TITLE`, `ERROR_MESSAGE`

### Server Configuration
```toml
[server]
port = 8080                            # HTTP port
hostname = "https://example.com"       # External URL for feed links
bind_address = "*"                     # IP to bind ("*" for all)
path = "feeds"                         # URL path prefix (alphanumeric only)
web_ui = false                         # Enable web UI
tls = false                            # Enable HTTPS
certificate_path = "/path/to/cert.pem"
key_file_path = "/path/to/key.pem"
debug_endpoints = false                # Enable /debug/vars metrics
no_index = false                       # Block search engine indexing (serves robots.txt and X-Robots-Tag header)
no_listing = false                     # Disable directory listings, return 404 for folder access
```

### Storage Configuration
```toml
[storage]
type = "local"                         # "local" or "s3"

[storage.local]
data_dir = "/path/to/data"             # Required for local storage

[storage.s3]
endpoint_url = "https://s3.amazonaws.com"
region = "us-east-1"
bucket = "my-bucket"
prefix = "podsync"
```

### API Tokens
```toml
[tokens]
youtube = "API_KEY"                    # Single key
youtube = ["KEY1", "KEY2", "KEY3"]     # Multiple keys for rotation
vimeo = "TOKEN"
soundcloud = "KEY"
twitch = "CLIENT_ID:CLIENT_SECRET"     # Must include both
```
Environment variables: `PODSYNC_YOUTUBE_API_KEY`, `PODSYNC_VIMEO_API_KEY`, etc. (space-separated for multiple keys)

### Downloader Configuration
```toml
[downloader]
self_update = false                    # Auto-update youtube-dl every 24h
timeout = 15                           # Download timeout in minutes (default 15)
custom_binary = "/path/to/yt-dlp"      # Custom youtube-dl/yt-dlp binary
```

### Global Cleanup
```toml
[cleanup]
keep_last = 50                         # Applied to all feeds unless overridden
```

### Admin API
```toml
[admin]
enabled = false                        # Admin API server (disabled by default)
port = 8095                            # Listen port (default 8095); unused with mount_on_server
bind_address = "*"                     # IP to bind ("*" for all); unused with mount_on_server
token = ""                             # Required (32+ chars) when enabled; "Authorization: Bearer <token>" on every API route
mount_on_server = false                # Serve under /admin/ on the web server's port instead of the separate listener
allow_config_edit = false              # PUT/DELETE config routes return 403 unless true
```
Environment variable: `PODSYNC_ADMIN_TOKEN` (takes precedence over the config value). Changes to the `[admin]` block itself require a restart. `mount_on_server` needs local storage (the web server must run) and reserves the URL prefix `/admin/`: the feed ID `admin` and `server.path = "admin"` are rejected by validation.

### Logging
```toml
[log]
filename = "/path/to/podsync.log"
max_size = 100                         # MB
max_backups = 3
max_age = 28                           # days
compress = true
debug = false
```

## Platform-Specific Behaviors

### YouTube (`pkg/builder/youtube.go`)
- **Supported**: Channels, Users, Handles (@username), Playlists
- **Not Supported**: Live streams and Premiered videos (automatically skipped)
- API costs: Channel/User 5 units, Handle 105 units (requires extra lookup), Playlist 3 units/request
- Thumbnail quality: uses maxres > high > medium > default
- Size estimation based on duration and quality (not actual file size)
- Supports playlist_sort for ordering

### Vimeo (`pkg/builder/vimeo.go`)
- **Supported**: Channels, Groups, Users
- Paginated API with 50 items per page
- Size estimated from duration and resolution

### SoundCloud (`pkg/builder/soundcloud.go`)
- **Supported**: Playlists only (`/sets/` URLs)
- **Not Supported**: Individual tracks, user profiles, likes playlists
- No API key required
- Size roughly estimated from duration

### Twitch (`pkg/builder/twitch.go`)
- **Supported**: User channels (video archives only)
- **Not Supported**: Clips, highlights, ongoing streams
- Requires `CLIENT_ID:CLIENT_SECRET` token format
- Max 100 videos per request

### Odysee (`pkg/builder/odysee.go`)
- **Supported**: Channels (via RSS feeds)
- **Feed Discovery**: Monitors Odysee RSS feeds for new content
- No API key required - uses public RSS feeds
- URL format: `https://odysee.com/@channel_name:channel_id`
- Internally converts to RSS URL: `https://odysee.com/$/rss/@channel_name:channel_id`
- Size estimation based on duration (no actual file size available in RSS)
- youtube-dl/yt-dlp automatically handles Odysee video downloads
- Respects `page_size` configuration for pagination

### Rumble (`pkg/builder/rumble.go`)
- **Supported**: Channels (`/c/{name}`), user playlists (`/playlists/{id}`), single videos (`/v{id}-slug.html`)
- No API key required
- Channels: one `yt-dlp --flat-playlist --playlist-items 1:{page_size}` call (`PlaylistEntries`) returns the channel fields plus the newest `page_size` entries; flat entries carry no metadata, so episode ID and title come from the URL slug
- User playlists: yt-dlp has no extractor for them, so the builder reads the OG tags of the playlist page and parses the HTMX endpoint `/-playlists/htmx/get-playlist-details` (items are associated by byte offset: thumbnail before the href, title and `<time datetime>` after it). HTML entities in titles, descriptions and URLs are decoded
- PubDate: the playlist item's upload time when present; otherwise (channels, undated items) the discovery time minus one second per list position, so newest-first listings keep their order. Episodes are stored once, so the date of an existing episode never changes
- Downloads go through yt-dlp with the individual video URL

### Local JSON (`pkg/builder/localjson.go`)
- **Supported**: Local absolute JSON feed files (`file:///path/to/feed.json`)
- No API key required; rejects non-local hosts, `..` path traversal, non-`.json` extensions, and files over 16 MiB
- Reads feed metadata (`title`, `description`, `author`, `link`, `cover_art`) and `episodes` (`id`, `title`, `description`, `video_url`, `thumbnail`, `duration`, `pub_date`); only `http://` and `https://` episode URLs are accepted and passed to yt-dlp for downloading
- Empty `episodes` lists are valid (produces an empty feed cleanly)

### API Key Rotation
- All platforms support multiple keys for rotation
- Round-robin rotation via `RotatedKeyProvider` in `pkg/feed/key.go`
- Helps avoid hitting single API quota limits

## Web Server Endpoints

- `/{path}/{feed_id}.xml` - RSS/Podcast feed
- `/{path}/{feed_id}/{episode_name}` - Episode file download
- `/{path}/podsync.opml` - OPML export (feeds with `opml = true`)
- `/{path}/index.html` - Unified "Gantry Ops" Web UI shell (if `web_ui = true`, local storage only), backed by `/{path}/index.js` and `/{path}/style.css` (also served at `/admin/` and `/scout/` when `path` is empty so client-side navigation and direct reloads share a single shell without interrupting playback). Served with a strict `'self'`-only CSP (`no unsafe-inline`, zero external CDNs), `textContent`-only DOM rendering, and full compatibility with `no_listing = true`
- `/health` - Health check (returns 503 if episodes failed in last 24h)
- `/thumbnail?url=...` - Server-side thumbnail proxy (bypasses CDN hotlink protection); restricted to an allowlist of known thumbnail CDN hosts (YouTube, Rumble, Odysee, Vimeo, SoundCloud, Twitch, Imgur), with dialer-level blocking of private/loopback/special-purpose addresses, redirect re-validation, and a 10MB response cap. Only JPEG, PNG, GIF and WebP are returned: the body is content-sniffed and the response type comes from the sniff, never from upstream; HTML, SVG and anything else get 415. Responses carry `X-Content-Type-Options: nosniff` and `Content-Security-Policy: default-src 'none'; sandbox`
- `/debug/vars` - Runtime metrics (if `debug_endpoints = true`)
- `/robots.txt` - Search engine blocking (if `no_index = true`)

## Admin API (services/admin)

An internal HTTP API (`admin.enabled = true` required) for managing `config.toml` at runtime and triggering manual syncs. By default it is a separate server on port 8095; with `admin.mount_on_server = true` the same handler is mounted under `/admin/` on the web server's listener and no second listener starts. Either way it must not be reachable from the internet unfiltered: restrict it via Docker network isolation, a reverse-proxy IP allowlist (see `docker-compose.dev.yml`; keep `/admin` out of any public router), and the bearer token.

### Endpoints
All management routes use the `/admin` path prefix (NOT `/api`) so reverse-proxy rules can never collide with paths fetched by the public feed server or its web UI. Every mutating `/admin/*` endpoint (`POST`, `PUT`, `DELETE`) also enforces `X-Podsync-Request: 1` and blocks cross-site `Sec-Fetch-Site` values so trusted LAN reverse proxies can safely inject `Authorization: Bearer` headers without exposing browser sessions to CSRF.
- `GET /healthz` - Liveness (unauthenticated); only on the separate listener, not exposed when mounted on the web server
- `GET /admin/config` - Full config, API tokens redacted to last 4 characters
- `GET /admin/config/{section}` - One of: server, storage, tokens, feeds, downloader, log
- `PUT /admin/config/{section}` - Replace a section (JSON body)
- `GET /admin/feeds` - Feed summaries enriched with BadgerDB metadata (`title`, `author`, `cover_art`, `provider`, `episode_count`, `failed_count`, `updated_at`); `GET/PUT/DELETE /admin/feeds/{id}` - single feed CRUD
- `POST /admin/reload` - Re-read config.toml from disk (after hand edits)
- `DELETE /admin/feeds/{id}/episodes/{episode}` - Delete an episode's media file, mark it cleaned in BadgerDB, and rebuild the feed XML (works without `allow_config_edit`)
- `POST /admin/feeds/{id}/sync` - Queue a manual update of one feed: 202 (queued or already queued), 404 unknown feed, 429 with `Retry-After` while the feed is rate limited or was manually synced less than 30 seconds ago
- `POST /admin/sync` - Queue every feed ("Sync all"): 202 with `queued`/`refused` lists, 429 if all were refused
- `GET /admin/feeds/{id}/episodes/failed` - Episodes whose latest download failed, newest first: retries, first/last failure time, the yt-dlp version of the last failure, `state` (`due`, `waiting` with `next_attempt_at`, or `given_up`) and the installed yt-dlp version. Never raw error text; titles are untrusted provider metadata. 404 for an unknown feed
- `POST /admin/feeds/{id}/episodes/{episode}/retry` - Forget one episode's failed attempts (status back to `new`) and queue a manual sync of its feed: 202 with `queued: true`, or 202 with `queued: false` plus `reason`/`retry_after` when the sync itself was refused (the next update then tries the episode); 404 unknown feed or episode; 409 if the episode's download has not failed. Not gated by `allow_config_edit`
- `GET /admin/sync` - Per-feed status: `idle`, `queued`, `syncing`, `completed` (nothing failed), `completed_with_errors` (the update succeeded but at least one episode download failed), `no_new_episodes`, `failed` (fixed error category only, never raw error text), `rate_limited` (with `retry_after`); `busy` is true while anything is queued or syncing
- `GET /admin/` (plus `admin.js`, `admin.css`) - The embedded admin page: unauthenticated static files served with CSP `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'`. The user types the token, it lives in `sessionStorage`, and content is rendered with `textContent` only. It shows the sync table with "Sync now" and "Sync all", polling every 2 seconds while anything is queued or syncing

### Semantics
- All edits go through `config.Store`: mutate the TOML document via tomledit (comments and key order preserved), validate via the standard config validation, then write atomically (temp file + rename in the same directory, keeping the existing file mode). Invalid payloads return 400 and never touch disk.
- `PUT`/`DELETE` on `/admin/config/*` and `/admin/feeds/*` return 403 (after the 401 check) unless `admin.allow_config_edit = true`; a read-only config mount cannot be edited anyway
- Store snapshots are shared read-only: `store.Get()` returns the same `*Config` (and `*feed.Config` pointers) to the scheduler and the admin handlers, so never write into it — derive values locally (the scheduler computes the implicit `@every {update_period}` schedule without storing it back).
- Optimistic concurrency: GET responses carry an `ETag` header (SHA-256 of the file); send it back via `If-Match` on PUT/DELETE — a mismatch returns 412.
- Hot reload: changes to `[feeds]` and `[tokens]` are applied live — the store publishes the new config to the update scheduler, which rebuilds the cron table and the update manager between feed updates (active 429 backoffs are carried over). Other sections (`server`, `storage`, `database`, `downloader`, `log`, `admin`) are saved to disk but require a restart (`restart_required: true` in the response).
- Replacing a section or feed replaces its block wholesale, including comments inside that block; comments elsewhere in the file are preserved.
- The config file's *directory* (not the file) must be bind-mounted in Docker, because atomic rename replaces the file inode.

## PodSync Scout (`scout/`)

An optional Python 3.12 / FastAPI companion container (`scout/Dockerfile`, UID/GID `10001`, read-only rootfs) that discovers full-length YouTube interviews for watched people/queries, writes an atomic local JSON playlist (`AutoPodcasts.json`) read by Podsync via `file:///app/scout/AutoPodcasts.json`, and calls Podsync's Admin API to trigger syncs and purge unwanted episodes.

### Discovery & Filtering Pipeline (`scout/app/scanner.py`)
- **Channel Policies** (by YouTube `channel_id`): `trusted_matching` (auto-accept videos matching a watched person, skipping LLM), `trusted_all` (poll channel uploads playlist for all long-form videos), `blocked` (drop silently forever; blocking via UI/API can purge existing episodes), and `neutral` (must pass filters + Ollama).
- **Duration & Livestream Guards**: Enforces per-person `min_duration_sec` and filters active/upcoming livestreams and zero-duration entries.
- **English-Only Pre-Filter**: Drops non-English `defaultAudioLanguage`/`defaultLanguage` metadata, foreign-language mirror channel names, and non-Latin titles before invoking Ollama.
- **Same-Channel Clip Detector**: Sorts candidate videos longest-first and drops shorter excerpts (`<= 65%` duration and `>= 10 min` shorter) from the same channel matching the same guest within `clip_dedupe_days` (default `5`, configurable in UI/settings), even on trusted channels.
- **Local Ollama Spam Shield (`scout/app/ollama.py`)**: Classifies unknown channels in back-to-back batches via `/api/chat` (`think: false`), wrapping untrusted YouTube metadata in `<untrusted_metadata>` tags and stripping `<think>` blocks / handling negated verdicts. Falls back to a configurable channel subscriber threshold (`fallback_min_subscribers`) if Ollama is disabled or unreachable.

### Web UI, API & Security (`scout/app/main.py`)
- Served under `SCOUT_BASE_PATH` (default `/scout`); reverse proxies must **not** apply `StripPrefix` on `/scout`.
- Restrict `/scout` to private LAN/VPN only (see `docker-compose.traefik.example.yml`).
- All mutating endpoints (`POST`/`PUT`/`DELETE`) require `X-Scout-Request: 1` (plus `Sec-Fetch-Site` check) and optional `Authorization: Bearer <SCOUT_TOKEN>`. Responses include strict CSP and `X-Frame-Options: DENY`.
- `POST /scout/api/scan` runs asynchronously (`202 Accepted`; add `?wait=true` for synchronous execution) while the UI polls `/scout/api/status`.
- Startup uses `uvicorn app.main:create_app --factory` so config/DB initialization is deferred until runtime (safe for pytest isolation).

## Storage Behavior

### Local Storage
- Files stored in `{data_dir}/{feed_id}/{episode_name}`
- All writes (episodes, feed XML, OPML) are atomic: content is written to a temp file in the destination directory, then renamed into place, so clients never observe partially written files (same-directory temp avoids EXDEV across Docker volume mounts)
- Web UI served from `./html/index.html` and `./html/index.js` if enabled
- All responses carry `X-Content-Type-Options: nosniff`

### S3 Storage
- Files stored with key: `{prefix}/{feed_id}/{episode_name}`
- **Cannot serve files via Podsync** - content must be hosted externally
- **Filename migration not supported** (except dry-run)
- Web UI not available

### Filename Generation
- Template tokens: `{{id}}`, `{{title}}`, `{{pub_date}}` (YYYY-MM-DD), `{{feed_id}}`
- Default template: `{{id}}` if not configured
- Sanitization removes invalid characters, normalizes whitespace
- `--migrate-filenames` CLI flag renames existing files to match current template

## Error Handling

- HTTP 429 (rate limit): stops the current batch and puts the feed in exponential backoff (15m, 30m, 1h, capped at 2h); updates are skipped until the backoff window expires, and a successful update resets it. Backoffs survive config hot-reloads
- Invalid `cron_schedule`: the feed is left unscheduled with an error logged; the daemon and all other feeds keep running
- A 429 during the metadata phase does not abort the update: downloads are skipped for that cycle but the XML feed is still rebuilt from the database so the served feed stays intact
- Download failures: episode status set to `EpisodeError` and retried with a time-based backoff (1h doubling to 24h); given up only after 5+ failures over 14+ days, and retried once more whenever the yt-dlp version changes. See "Retry Policy for Failed Downloads" above
- API failures: logged, scheduler continues with other feeds
- Download timeout: configurable via `downloader.timeout` (default 15 minutes)
- Hooks available for error notification (`on_episode_download_error`)

## Limitations and Known Issues

### Database
- No automatic compaction/garbage collection
- Deleted episodes remain in database forever
- `keep_last` only deletes files, not database records
- Database grows indefinitely with feed updates

### Platforms
- YouTube: Live/Premiered videos skipped automatically
- SoundCloud: Only playlist URLs supported
- Twitch: Archives only, no clips/highlights

### Storage
- S3: Cannot serve files through Podsync, no filename migration
- Local: Web UI requires `./html/index.html` to exist

### Performance
- Feed updates are sequential (not parallel)
- Large playlists paginated with 50-item batches
- All episodes loaded into memory when walking database

## Common Development Commands

### Building
```bash
make build          # Build binary to bin/podsync
make                # Build and run tests
```

### Testing
```bash
make test           # Run all Go unit tests
go test -v ./...    # Run Go tests with verbose output
go test ./pkg/...   # Test specific Go packages

# PodSync Scout (Python) tests
cd scout && pip install -r requirements-dev.txt && pytest -v
```

### Linting and Formatting
```bash
golangci-lint run   # Run all configured linters and formatters
gofmt -s -w .       # Format all Go files
goimports -w .      # Organize imports and format
```

### Running
```bash
./bin/podsync --config config.toml      # Run with config file
./bin/podsync --debug                   # Run with debug logging
./bin/podsync --headless                # Run once and exit (no web server)
./bin/podsync --no-banner               # Suppress ASCII banner on startup
./bin/podsync --migrate-filenames       # Migrate files to current filename_template and exit
./bin/podsync --migrate-filenames-dry-run --migrate-filenames  # Preview migration without changes
```

### Docker
```bash
make docker                                     # Build local Podsync image
docker compose up -d --build                    # Run Podsync alone
docker compose --profile scout up -d --build    # Run Podsync + PodSync Scout
```
See `docker-compose.yml` for the hardened standalone/profile setup and `docker-compose.traefik.example.yml` for Traefik v3 routing (public feeds + LAN-restricted `/admin` and `/scout`). Both images run as UID/GID 10001 (`podsync`), so mounted data/db/logs/scout directories must be writable by `10001:10001`. `docker-entrypoint.sh` copies the pinned, checksum-verified yt-dlp from `/opt/yt-dlp` to `/run/yt-dlp` on each start so `self_update` can rewrite it; with a read-only root filesystem, mount a tmpfs (with `exec`) at `/run/yt-dlp` and a writable disk-backed volume at `/tmp` (downloads in progress, yt-dlp/deno caches). Bump `YTDLP_VERSION`/`YTDLP_SHA256` in the Dockerfile together.

### Development Debugging
Use VS Code with the Go extension. The repository includes `.vscode/launch.json` with a "Debug Podsync" configuration that runs with `config.toml`.

### Dev Container
The repository includes a `.devcontainer/` configuration for VS Code or GitHub Codespaces with Go tooling pre-configured.

## Development Guidelines

### Code Quality
- Write clean, idiomatic Go code following Go conventions and best practices
- Use structured logging with logrus for consistent log formatting
- Ensure proper error handling and meaningful error messages
- Follow the existing code style and patterns in the repository

### Testing and Quality Assurance
- **CRITICAL**: Always run ALL of the following commands before making a commit or opening a PR:
  1. `go fmt ./...` - Format all Go files
  2. `golangci-lint run` - Run all configured linters and formatters
  3. `make test` - Run all unit tests
- Run tests first with `make test` to ensure functionality works correctly
- Run linter with `golangci-lint run` to ensure proper formatting and code quality
- Ensure ALL tests pass AND ALL linting checks pass before committing
- Review code carefully for spelling errors, typos, and grammatical mistakes
- Test changes locally with different configurations when applicable
- The project uses golangci-lint with strict formatting rules - code must pass ALL checks

### Git Workflow
- **NEVER commit or push changes unless explicitly asked by the user**
- Keep commit messages brief and to the point
- Use a short, descriptive commit title (50 characters or less)
- Include a brief commit body that summarizes changes in 1-3 sentences when needed (wrap at 120 characters)
- Do not include automated signatures or generation notices in commit messages or pull requests
- Don't add "Generated with Claude Code" to commit messages or pull request descriptions
- Don't add "Co-Authored-By: Claude noreply@anthropic.com" to commit messages or pull request descriptions
- Keep commits focused and atomic - one logical change per commit
- Ensure the build passes before pushing commits

### Pull Request Guidelines
- Keep PR descriptions concise and focused
- Include the brief commit body summary plus relevant examples if applicable
- Avoid verbose sections like "Changes Made", "Test Plan", or extensive bullet lists
- Focus on what the change does and why, not exhaustive implementation details
- Include code examples only when they help demonstrate usage or key functionality

## Key Conventions

- Configuration validation happens at startup
- Graceful shutdown with context cancellation
- Storage abstraction allows switching between local/S3
- API key rotation support for rate limiting
- Cron-based scheduling for feed updates
- Episode filtering and cleanup capabilities
- Customizable filename templates with migration tooling for existing files

## GitHub Issue Handling

When mentioned on GitHub issues with requests like "take a look" or "can you fix this":
- Investigate the issue and attempt to implement a fix
- Open a pull request with the solution
- If a fix is not possible or requirements are unclear, respond in the issue explaining what's needed or asking for clarification

## Maintaining This Documentation

**IMPORTANT**: Keep this CLAUDE.md file up to date whenever making changes to the codebase:

- **New features**: Document new configuration options, CLI flags, endpoints, or capabilities
- **Behavior changes**: Update relevant sections when modifying how episodes are processed, stored, or cleaned up
- **New platform support**: Add platform-specific documentation under "Platform-Specific Behaviors"
- **API changes**: Update configuration examples and available options
- **Bug fixes that affect documented behavior**: Correct any documentation that no longer reflects reality
- **New limitations or removed limitations**: Update the "Limitations and Known Issues" section

This ensures Claude can accurately answer questions about current Podsync behavior and capabilities.

## Formatting and Linting Requirements

This project uses golangci-lint with strict formatting rules configured in `.golangci.yml`. Common formatting requirements include:

- Proper spacing around operators (`if condition {` not `if(condition){`)
- Correct struct field alignment and spacing
- Proper import ordering (standard library, third-party, local packages)
- No trailing whitespace
- Consistent spacing around assignment operators (`key: value` not `key:value`)
- Space after commas in function parameters and struct literals

**Always run `go fmt ./...`, `golangci-lint run`, AND `make test` after making ANY code changes to ensure both functionality and formatting are correct before committing.**

## Key File References

- Main entry: `cmd/podsync/main.go`
- Config loading: `pkg/config/config.go`
- Config store (hot reload, atomic writes): `pkg/config/store.go`
- Atomic file writes: `pkg/fs/atomic.go`
- Feed update: `services/update/updater.go` (episode lifecycle, cleanup, rate-limit backoff)
- Download retry policy: `services/update/retry.go`; failed-episode admin operations: `services/update/episodes.go`
- Update scheduling and hot reload: `services/update/scheduler.go`
- Admin API: `services/admin/server.go`, `services/admin/handlers.go`
- Admin page (embedded): `services/admin/ui.go`, `services/admin/ui/`
- Update queue and manual sync: `services/update/queue.go`, `services/update/sync.go`
- Episode filtering: `services/update/matcher.go`
- Database: `pkg/db/badger.go`
- Storage: `pkg/fs/local.go`, `pkg/fs/s3.go`
- Feed generation: `pkg/feed/xml.go` (RSS, filename handling)
- Filename migration: `services/migrate/migrate.go`
- Web server: `services/web/server.go`
- YouTube builder: `pkg/builder/youtube.go`
- Vimeo builder: `pkg/builder/vimeo.go`
- SoundCloud builder: `pkg/builder/soundcloud.go`
- Twitch builder: `pkg/builder/twitch.go`
- Odysee builder: `pkg/builder/odysee.go`
- Rumble builder: `pkg/builder/rumble.go`
- Local JSON builder: `pkg/builder/localjson.go`
- URL parsing: `pkg/builder/url.go`
- youtube-dl wrapper: `pkg/ytdl/ytdl.go`
- Hooks: `pkg/feed/hooks.go`
- API key rotation: `pkg/feed/key.go`
- Scout service: `scout/app/main.py`, `scout/app/scanner.py`, `scout/app/ollama.py`, `scout/app/db.py`, `scout/tests/test_scout.py`
- Docker Compose: `docker-compose.yml`, `docker-compose.traefik.example.yml`
