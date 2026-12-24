package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sillygru/music-utils/internal/version"
)

const (
	defaultPort                     = "8080"
	defaultLogLevel                 = "info"
	defaultMetadataDBPath           = "./data/metadata.db"
	defaultLyricsDBPath             = "./data/lyrics.db"
	defaultCoverDBPath              = "./data/cover.db"
	defaultDBMmapSize               = int64(512 * 1024 * 1024)
	defaultDBCacheSizeKB            = int64(-64000)
	defaultDBMaxOpenConns           = 16
	defaultRateLimitPerSec          = 20
	defaultRateLimitPerMin          = 600
	defaultTrustProxy               = false
	defaultFallbackPerMin           = 60
	defaultFallbackMaxQueue         = 50
	defaultFallbackQueueWaitMS      = 10000
	defaultCoverRefreshEnabled      = true
	defaultCoverRefreshAfterDays    = 30
	defaultCoverRefreshStartHour    = 2
	defaultCoverRefreshEndHour      = 5
	defaultCoverRefreshMaxRows      = 2000
	defaultCoverRefreshMaxRecheck   = 200
	defaultRequestLogEnabled        = true
	defaultRequestLogDBPath         = "./data/request_log.db"
	defaultRequestLogRetentionDays  = 0
	defaultRequestLogUAOptimize     = true
	defaultRequestLogUASaveUnknown  = true
	defaultRequestsTodayEnabled     = false
	defaultStatsEndpoints           = ""
	defaultLRCLIBFallbackEnabled    = true
	defaultLRCLIBBaseURL            = "https://lrclib.net/api"
	defaultLRCLIBTimeoutMS          = 5000
	defaultRichLyricsEnabled        = true
	defaultRichLyricsBaseURL        = "https://unison.boidu.dev"
	defaultRichLyricsTimeoutMS      = 5000
	defaultAppleMusicEnabled        = false
	defaultAppleMusicCatalogBaseURL = "https://api.music.apple.com"
	defaultAppleMusicLyricsBaseURL  = "https://api.music.apple.com"
	defaultAppleMusicStorefront     = "us"
	defaultAppleMusicTimeoutMS      = 10000
	defaultMusixmatchEnabled        = false
	defaultMusixmatchBaseURL        = "https://api.musixmatch.com"
	defaultMusixmatchTimeoutMS      = 10000
	defaultBetterLyricsEnabled      = true
	defaultBetterLyricsBaseURL      = "https://lyrics-api.boidu.dev"
	defaultBetterLyricsTimeoutMS    = 5000
	defaultKugouEnabled             = true
	defaultKugouSearchBaseURL       = "https://mobileservice.kugou.com"
	defaultKugouLyricsBaseURL       = "https://lyrics.kugou.com"
	defaultKugouTimeoutMS           = 10000
	defaultLyricsPlusEnabled        = true
	defaultLyricsPlusAPIBaseURL     = ""
	defaultLyricsPlusTimeoutMS      = 10000
	defaultLimusicBaseURL           = "https://lyrics.limusic.app"
	defaultLrcRedBaseURL            = "https://lrc.red"
	defaultSimpMusicBaseURL         = "https://api-lyrics.simpmusic.org"
	defaultSimpMusicUserAgent       = "SimpMusicLyrics/1.0"
	defaultPaxsenixBaseURL          = "https://lyrics.paxsenix.org"
	defaultPaxsenixSearchBaseURL    = "https://itunes.apple.com"
	defaultNetEaseBaseURL           = "https://music.163.com"
	defaultAMLLBaseURL              = "https://api.amll.dev"
	defaultLyricsSourceTimeoutMS    = 8000
	defaultYouTubeLyricsEnabled     = true
	defaultYouTubeSubtitleEnabled   = true
	defaultYouTubeBaseURL           = "https://music.youtube.com/youtubei/v1"
	defaultYouTubeTimeoutMS         = 10000
	defaultMetadataFallbackEnabled  = true

	defaultITunesBaseURL        = "https://itunes.apple.com"
	defaultDeezerBaseURL        = "https://api.deezer.com"
	defaultMetadataTimeoutMS    = 5000
	defaultCoverFallbackEnabled = true
	defaultLastfmBaseURL        = "https://www.last.fm"
	defaultCoverTimeoutMS       = 10000
	defaultJobIdleGapMS         = 10000
	defaultUpstreamPaceMS       = 0
	defaultUpstreamJobPaceMS    = 2000
	defaultLyricsJobPaceMS      = 5000
)

// UpstreamUserInterval is how far apart two live requests to one upstream are
// spaced, given the interval that upstream's own client would use on its own.
//
// UPSTREAM_PACE_MS overrides every upstream at once, which is for an operator
// dealing with an upstream that has started throttling and needs the request path
// slowed globally. Left unset, each upstream keeps its own rate, because those
// rates are not interchangeable: LRCLIB, BetterLyrics and Musixmatch are asked five
// times a second while KuGou, Paxsenix and NetEase are asked twice. One number for all is either too
// aggressive for the slower provider or too timid for the faster ones, so the
// default is that no number is set and the per-provider constants stand.
func (c Config) UpstreamUserInterval(providerDefault time.Duration) time.Duration {
	if c.UpstreamPaceMS > 0 {
		return time.Duration(c.UpstreamPaceMS) * time.Millisecond
	}
	return providerDefault
}

// UpstreamJobInterval is how far apart a background job asks any one upstream.
//
// It is deliberately much slower than the request path's own rate for every one of
// these upstreams. A batch run is working through a library and nobody is waiting
// on it; a request is one person waiting on one answer. The two are paced
// separately because those are different jobs, and the job only gets its own
// number while the server is idle.
//
// It lives here rather than in either job so the server can put the same number on
// the shared upstream lease it and the job both use. A lease configured with a
// rate only one side agrees on is not shared pacing: the two processes would each
// keep to their own number and the real load on an upstream would be the sum
// rather than the ceiling.
//
// A job claims this interval whatever UpstreamUserInterval resolves to, which is
// what it means for the job to override the normal rate: raising UPSTREAM_PACE_MS
// slows live traffic and does not hand the faster rate to background work, and
// lowering it does not slow the job down.
//
// A zero or negative value would mean no pacing at all, since the pacers treat a
// non-positive interval as "do not wait", so it falls back to the default rather
// than silently removing the ceiling.
func (c Config) UpstreamJobInterval() time.Duration {
	if c.UpstreamJobPaceMS <= 0 {
		return time.Duration(defaultUpstreamJobPaceMS) * time.Millisecond
	}
	return time.Duration(c.UpstreamJobPaceMS) * time.Millisecond
}

// UpstreamLyricsJobInterval is how far apart the lyrics backfill asks one
// provider.
//
// The lyrics job is slower than the metadata job because it spends its budget
// differently, not because a lyrics answer matters less. It asks every configured
// provider about every song, so one song costs eight or nine requests rather than the
// metadata job's two, and a full library pass multiplies that by every track in
// it. One number for both jobs would have to be either too slow for a metadata
// lookup that touches two upstreams or too fast for a lyrics pass that touches
// them all, so each job gets its own rate and each rate is put on the shared lease
// for the upstreams that job actually asks.
//
// Everything else about the two jobs is identical, and none of it is restated
// here: the job only reaches an upstream while the server is idle, and a live
// request is never delayed by a job. A zero or negative value falls back to the
// default for the same reason it does in UpstreamJobInterval: the pacers read a
// non-positive interval as "do not wait".
func (c Config) UpstreamLyricsJobInterval() time.Duration {
	if c.UpstreamLyricsJobPaceMS <= 0 {
		return time.Duration(defaultLyricsJobPaceMS) * time.Millisecond
	}
	return time.Duration(c.UpstreamLyricsJobPaceMS) * time.Millisecond
}

// Config contains the settings needed to start the server.
type Config struct {
	Port                      string
	LogLevel                  string
	MetadataDBPath            string
	LyricsDBPath              string
	DBMmapSize                int64
	DBCacheSizeKB             int64
	DBMaxOpenConns            int
	RateLimitPerSec           int
	RateLimitPerMin           int
	TrustProxy                bool
	FallbackPerMin            int
	FallbackMaxQueue          int
	FallbackQueueWaitMS       int
	CoverRefreshEnabled       bool
	CoverRefreshAfterDays     int
	CoverRefreshStartHour     int
	CoverRefreshEndHour       int
	CoverRefreshMaxRows       int
	CoverRefreshMaxRecheck    int
	RequestLogEnabled         bool
	RequestLogDBPath          string
	RequestLogRetentionDays   int
	RequestLogUAOptimize      bool
	RequestLogUASaveUnknown   bool
	RequestsTodayEnabled      bool
	StatsEndpoints            []string
	LRCLIBFallbackEnabled     bool
	LRCLIBBaseURL             string
	LRCLIBUserAgent           string
	LRCLIBTimeoutMS           int
	RichLyricsEnabled         bool
	RichLyricsBaseURL         string
	RichLyricsUserAgent       string
	RichLyricsTimeoutMS       int
	AppleMusicEnabled         bool
	AppleMusicCatalogBaseURL  string
	AppleMusicLyricsBaseURL   string
	AppleMusicStorefront      string
	AppleMusicUserAgent       string
	AppleMusicMediaUserTokens []string
	AppleMusicTimeoutMS       int
	MusixmatchEnabled         bool
	MusixmatchBaseURL         string
	MusixmatchAPIKey          string
	MusixmatchUserAgent       string
	MusixmatchTimeoutMS       int
	BetterLyricsEnabled       bool
	BetterLyricsBaseURL       string
	BetterLyricsUserAgent     string
	BetterLyricsTimeoutMS     int
	KugouEnabled              bool
	KugouSearchBaseURL        string
	KugouLyricsBaseURL        string
	KugouUserAgent            string
	KugouTimeoutMS            int
	LyricsPlusEnabled         bool
	LyricsPlusAPIBaseURL      string
	LyricsPlusMirrors         []string
	LyricsPlusUserAgent       string
	LyricsPlusTimeoutMS       int
	Limusic                   LyricsSource
	LrcRed                    LyricsSource
	SimpMusic                 LyricsSource
	Paxsenix                  LyricsSource
	NetEase                   LyricsSource
	AMLL                      LyricsSource
	YouTubeLyricsEnabled      bool
	YouTubeSubtitleEnabled    bool
	YouTubeBaseURL            string
	YouTubeAPIKey             string
	YouTubeUserAgent          string
	YouTubeTimeoutMS          int
	MetadataFallbackEnabled   bool
	ITunesBaseURL             string
	DeezerBaseURL             string
	MetadataTimeoutMS         int
	MetadataUserAgent         string

	CoverDBPath          string
	CoverFallbackEnabled bool
	LastfmBaseURL        string
	CoverTimeoutMS       int
	CoverUserAgent       string

	JobIdleGapMS            int
	UpstreamPaceMS          int
	UpstreamJobPaceMS       int
	UpstreamLyricsJobPaceMS int
}

// Load reads configuration from the environment (and a local .env file if
// present), applying defaults for unset variables. Every variable that is set
// but malformed is reported in the returned error; the Config is still fully
// populated (with defaults in place of the malformed values) so read-only
// tools can use it regardless.
func Load() (Config, error) {
	dotenvErr := LoadDotEnv(".env")
	e := &envReader{}
	cfg := Config{
		Port:                      e.str("PORT", defaultPort),
		LogLevel:                  e.str("LOG_LEVEL", defaultLogLevel),
		MetadataDBPath:            e.str("METADATA_DB_PATH", defaultMetadataDBPath),
		LyricsDBPath:              e.str("LYRICS_DB_PATH", defaultLyricsDBPath),
		DBMmapSize:                e.int64("DB_MMAP_SIZE", defaultDBMmapSize),
		DBCacheSizeKB:             e.int64("DB_CACHE_SIZE_KB", defaultDBCacheSizeKB),
		DBMaxOpenConns:            e.positive("DB_MAX_OPEN_CONNS", defaultDBMaxOpenConns),
		RateLimitPerSec:           e.positive("RATE_LIMIT_PER_SEC", defaultRateLimitPerSec),
		RateLimitPerMin:           e.positive("RATE_LIMIT_PER_MIN", defaultRateLimitPerMin),
		TrustProxy:                e.bool("TRUST_PROXY", defaultTrustProxy),
		FallbackPerMin:            e.positive("FALLBACK_PER_MIN", defaultFallbackPerMin),
		FallbackMaxQueue:          e.positive("FALLBACK_MAX_QUEUE", defaultFallbackMaxQueue),
		FallbackQueueWaitMS:       e.positive("FALLBACK_QUEUE_WAIT_MS", defaultFallbackQueueWaitMS),
		CoverRefreshEnabled:       e.bool("COVER_REFRESH_ENABLED", defaultCoverRefreshEnabled),
		CoverRefreshAfterDays:     e.positive("COVER_REFRESH_AFTER_DAYS", defaultCoverRefreshAfterDays),
		CoverRefreshStartHour:     e.hour("COVER_REFRESH_START_HOUR", defaultCoverRefreshStartHour),
		CoverRefreshEndHour:       e.hour("COVER_REFRESH_END_HOUR", defaultCoverRefreshEndHour),
		CoverRefreshMaxRows:       e.positive("COVER_REFRESH_MAX_ROWS", defaultCoverRefreshMaxRows),
		CoverRefreshMaxRecheck:    e.positive("COVER_REFRESH_MAX_RECHECK", defaultCoverRefreshMaxRecheck),
		RequestLogEnabled:         e.bool("REQUEST_LOG_ENABLED", defaultRequestLogEnabled),
		RequestLogDBPath:          e.str("REQUEST_LOG_DB_PATH", defaultRequestLogDBPath),
		RequestLogRetentionDays:   e.retentionDays("REQUEST_LOG_RETENTION_DAYS", defaultRequestLogRetentionDays),
		RequestLogUAOptimize:      e.bool("REQUEST_LOG_UA_OPTIMIZE", defaultRequestLogUAOptimize),
		RequestLogUASaveUnknown:   e.bool("REQUEST_LOG_UA_SAVE_UNKNOWN", defaultRequestLogUASaveUnknown),
		RequestsTodayEnabled:      e.bool("REQUESTS_TODAY_ENABLED", defaultRequestsTodayEnabled),
		StatsEndpoints:            e.statsEndpoints("STATS_ENDPOINTS"),
		LRCLIBFallbackEnabled:     e.bool("LRCLIB_FALLBACK_ENABLED", defaultLRCLIBFallbackEnabled),
		LRCLIBBaseURL:             e.str("LRCLIB_BASE_URL", defaultLRCLIBBaseURL),
		LRCLIBUserAgent:           e.str("LRCLIB_USER_AGENT", defaultUserAgent),
		LRCLIBTimeoutMS:           e.positive("LRCLIB_TIMEOUT_MS", defaultLRCLIBTimeoutMS),
		RichLyricsEnabled:         e.bool("RICH_LYRICS_ENABLED", defaultRichLyricsEnabled),
		RichLyricsBaseURL:         e.str("RICH_LYRICS_BASE_URL", defaultRichLyricsBaseURL),
		RichLyricsUserAgent:       e.str("RICH_LYRICS_USER_AGENT", defaultUserAgent),
		RichLyricsTimeoutMS:       e.positive("RICH_LYRICS_TIMEOUT_MS", defaultRichLyricsTimeoutMS),
		AppleMusicEnabled:         e.bool("APPLE_MUSIC_ENABLED", defaultAppleMusicEnabled),
		AppleMusicCatalogBaseURL:  e.str("APPLE_MUSIC_CATALOG_BASE_URL", defaultAppleMusicCatalogBaseURL),
		AppleMusicLyricsBaseURL:   e.str("APPLE_MUSIC_LYRICS_BASE_URL", defaultAppleMusicLyricsBaseURL),
		AppleMusicStorefront:      e.str("APPLE_MUSIC_STOREFRONT", defaultAppleMusicStorefront),
		AppleMusicUserAgent:       e.str("APPLE_MUSIC_USER_AGENT", defaultUserAgent),
		AppleMusicMediaUserTokens: e.list("APPLE_MUSIC_MEDIA_USER_TOKENS"),
		AppleMusicTimeoutMS:       e.positive("APPLE_MUSIC_TIMEOUT_MS", defaultAppleMusicTimeoutMS),
		MusixmatchEnabled:         e.bool("MUSIXMATCH_ENABLED", defaultMusixmatchEnabled),
		MusixmatchBaseURL:         e.str("MUSIXMATCH_BASE_URL", defaultMusixmatchBaseURL),
		MusixmatchAPIKey:          e.str("MUSIXMATCH_API_KEY", ""),
		MusixmatchUserAgent:       e.str("MUSIXMATCH_USER_AGENT", defaultUserAgent),
		MusixmatchTimeoutMS:       e.positive("MUSIXMATCH_TIMEOUT_MS", defaultMusixmatchTimeoutMS),
		BetterLyricsEnabled:       e.bool("BETTERLYRICS_ENABLED", defaultBetterLyricsEnabled),
		BetterLyricsBaseURL:       e.str("BETTERLYRICS_BASE_URL", defaultBetterLyricsBaseURL),
		BetterLyricsUserAgent:     e.str("BETTERLYRICS_USER_AGENT", defaultUserAgent),
		BetterLyricsTimeoutMS:     e.positive("BETTERLYRICS_TIMEOUT_MS", defaultBetterLyricsTimeoutMS),
		KugouEnabled:              e.bool("KUGOU_ENABLED", defaultKugouEnabled),
		KugouSearchBaseURL:        e.str("KUGOU_SEARCH_BASE_URL", defaultKugouSearchBaseURL),
		KugouLyricsBaseURL:        e.str("KUGOU_LYRICS_BASE_URL", defaultKugouLyricsBaseURL),
		KugouUserAgent:            e.str("KUGOU_USER_AGENT", defaultUserAgent),
		KugouTimeoutMS:            e.positive("KUGOU_TIMEOUT_MS", defaultKugouTimeoutMS),
		LyricsPlusEnabled:         e.bool("LYRICSPLUS_ENABLED", defaultLyricsPlusEnabled),
		LyricsPlusAPIBaseURL:      e.str("LYRICSPLUS_API_BASE_URL", defaultLyricsPlusAPIBaseURL),
		LyricsPlusMirrors:         e.list("LYRICSPLUS_MIRRORS"),
		LyricsPlusUserAgent:       e.str("LYRICSPLUS_USER_AGENT", defaultUserAgent),
		LyricsPlusTimeoutMS:       e.positive("LYRICSPLUS_TIMEOUT_MS", defaultLyricsPlusTimeoutMS),
		Limusic:                   e.lyricsSource("LIMUSIC", defaultLimusicBaseURL, "", defaultUserAgent),
		LrcRed:                    e.lyricsSource("LRCRED", defaultLrcRedBaseURL, "", defaultUserAgent),
		SimpMusic:                 e.lyricsSource("SIMPMUSIC", defaultSimpMusicBaseURL, "", defaultSimpMusicUserAgent),
		Paxsenix:                  e.lyricsSource("PAXSENIX", defaultPaxsenixBaseURL, defaultPaxsenixSearchBaseURL, defaultUserAgent),
		NetEase:                   e.lyricsSource("NETEASE", defaultNetEaseBaseURL, "", defaultUserAgent),
		AMLL:                      e.lyricsSource("AMLL", defaultAMLLBaseURL, "", defaultUserAgent),
		YouTubeLyricsEnabled:      e.bool("YOUTUBE_LYRICS_ENABLED", defaultYouTubeLyricsEnabled),
		YouTubeSubtitleEnabled:    e.bool("YOUTUBE_SUBTITLE_ENABLED", defaultYouTubeSubtitleEnabled),
		YouTubeBaseURL:            e.str("YOUTUBE_BASE_URL", defaultYouTubeBaseURL),
		YouTubeAPIKey:             e.str("YOUTUBE_API_KEY", ""),
		YouTubeUserAgent:          e.str("YOUTUBE_USER_AGENT", defaultUserAgent),
		YouTubeTimeoutMS:          e.positive("YOUTUBE_TIMEOUT_MS", defaultYouTubeTimeoutMS),
		MetadataFallbackEnabled:   e.bool("METADATA_FALLBACK_ENABLED", defaultMetadataFallbackEnabled),
		ITunesBaseURL:             e.str("ITUNES_BASE_URL", defaultITunesBaseURL),
		DeezerBaseURL:             e.str("DEEZER_BASE_URL", defaultDeezerBaseURL),
		MetadataTimeoutMS:         e.positive("METADATA_TIMEOUT_MS", defaultMetadataTimeoutMS),
		MetadataUserAgent:         e.str("METADATA_USER_AGENT", defaultUserAgent),

		CoverDBPath:          e.str("COVER_DB_PATH", defaultCoverDBPath),
		CoverFallbackEnabled: e.bool("COVER_FALLBACK_ENABLED", defaultCoverFallbackEnabled),
		LastfmBaseURL:        e.str("LASTFM_BASE_URL", defaultLastfmBaseURL),
		CoverTimeoutMS:       e.positive("COVER_TIMEOUT_MS", defaultCoverTimeoutMS),
		CoverUserAgent:       e.str("COVER_USER_AGENT", defaultUserAgent),

		JobIdleGapMS:            e.positive("JOB_IDLE_GAP_MS", defaultJobIdleGapMS),
		UpstreamPaceMS:          e.optionalPositive("UPSTREAM_PACE_MS", defaultUpstreamPaceMS),
		UpstreamJobPaceMS:       e.positive("UPSTREAM_JOB_PACE_MS", defaultUpstreamJobPaceMS),
		UpstreamLyricsJobPaceMS: e.positive("UPSTREAM_LYRICS_JOB_PACE_MS", defaultLyricsJobPaceMS),
	}
	if dotenvErr != nil {
		e.errs = append([]error{fmt.Errorf("read .env: %w", dotenvErr)}, e.errs...)
	}
	return cfg, errors.Join(e.errs...)
}

// LoadAndValidate loads environment configuration and fails when a supplied
// value is malformed or the resulting configuration is unsafe to run.
func LoadAndValidate() (Config, error) {
	cfg, err := Load()
	if err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks values that affect server, database, and upstream behavior.
func (c Config) Validate() error {
	port, err := strconv.Atoi(strings.TrimSpace(c.Port))
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("PORT must be a number between 1 and 65535")
	}
	if !slices.Contains([]string{"debug", "info", "warn", "error"}, strings.TrimSpace(c.LogLevel)) {
		return fmt.Errorf("LOG_LEVEL must be one of debug, info, warn, or error")
	}
	if strings.TrimSpace(c.MetadataDBPath) == "" {
		return fmt.Errorf("METADATA_DB_PATH must not be empty")
	}
	if strings.TrimSpace(c.LyricsDBPath) == "" {
		return fmt.Errorf("LYRICS_DB_PATH must not be empty")
	}
	if strings.TrimSpace(c.CoverDBPath) == "" {
		return fmt.Errorf("COVER_DB_PATH must not be empty")
	}
	if c.MetadataDBPath == c.LyricsDBPath || c.MetadataDBPath == c.CoverDBPath || c.LyricsDBPath == c.CoverDBPath {
		return fmt.Errorf("METADATA_DB_PATH, LYRICS_DB_PATH, and COVER_DB_PATH must be different")
	}
	if c.DBMmapSize <= 0 {
		return fmt.Errorf("DB_MMAP_SIZE must be positive")
	}
	if c.DBMaxOpenConns < 1 {
		return fmt.Errorf("DB_MAX_OPEN_CONNS must be positive")
	}
	if c.RateLimitPerSec < 1 || c.RateLimitPerMin < 1 {
		return fmt.Errorf("rate limits must be positive")
	}
	if c.FallbackPerMin < 1 {
		return fmt.Errorf("FALLBACK_PER_MIN must be positive")
	}
	if c.FallbackMaxQueue < 1 {
		return fmt.Errorf("FALLBACK_MAX_QUEUE must be positive")
	}
	if c.FallbackQueueWaitMS < 1000 {
		return fmt.Errorf("FALLBACK_QUEUE_WAIT_MS must be at least 1000")
	}
	if c.CoverRefreshAfterDays < 1 {
		return fmt.Errorf("COVER_REFRESH_AFTER_DAYS must be positive")
	}
	if c.CoverRefreshStartHour < 0 || c.CoverRefreshStartHour > 23 || c.CoverRefreshEndHour < 0 || c.CoverRefreshEndHour > 23 {
		return fmt.Errorf("COVER_REFRESH_START_HOUR and COVER_REFRESH_END_HOUR must be between 0 and 23")
	}
	if c.CoverRefreshMaxRows < 1 {
		return fmt.Errorf("COVER_REFRESH_MAX_ROWS must be positive")
	}
	if c.CoverRefreshMaxRecheck < 1 {
		return fmt.Errorf("COVER_REFRESH_MAX_RECHECK must be positive")
	}
	if strings.TrimSpace(c.RequestLogDBPath) == "" {
		return fmt.Errorf("REQUEST_LOG_DB_PATH must not be empty")
	}
	if c.RequestLogRetentionDays < 0 {
		return fmt.Errorf("REQUEST_LOG_RETENTION_DAYS must be zero or positive")
	}
	if c.LRCLIBTimeoutMS < 1 || c.RichLyricsTimeoutMS < 1 || c.AppleMusicTimeoutMS < 1 || c.MusixmatchTimeoutMS < 1 || c.MetadataTimeoutMS < 1 || c.CoverTimeoutMS < 1 {
		return fmt.Errorf("upstream timeouts must be positive")
	}
	if c.BetterLyricsTimeoutMS < 1 || c.KugouTimeoutMS < 1 || c.LyricsPlusTimeoutMS < 1 || c.YouTubeTimeoutMS < 1 {
		return fmt.Errorf("lyrics provider timeouts must be positive")
	}
	if strings.TrimSpace(c.LRCLIBUserAgent) == "" {
		return fmt.Errorf("LRCLIB_USER_AGENT must not be empty")
	}
	for _, source := range c.LyricsSources() {
		if err := source.validate(); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{
		"BETTERLYRICS_USER_AGENT": c.BetterLyricsUserAgent,
		"KUGOU_USER_AGENT":        c.KugouUserAgent,
		"LYRICSPLUS_USER_AGENT":   c.LyricsPlusUserAgent,
		"YOUTUBE_USER_AGENT":      c.YouTubeUserAgent,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", name)
		}
	}
	if strings.TrimSpace(c.RichLyricsUserAgent) == "" {
		return fmt.Errorf("RICH_LYRICS_USER_AGENT must not be empty")
	}
	for name, value := range map[string]string{
		"LRCLIB_BASE_URL":              c.LRCLIBBaseURL,
		"RICH_LYRICS_BASE_URL":         c.RichLyricsBaseURL,
		"APPLE_MUSIC_CATALOG_BASE_URL": c.AppleMusicCatalogBaseURL,
		"APPLE_MUSIC_LYRICS_BASE_URL":  c.AppleMusicLyricsBaseURL,
		"MUSIXMATCH_BASE_URL":          c.MusixmatchBaseURL,
		"ITUNES_BASE_URL":              c.ITunesBaseURL,
		"DEEZER_BASE_URL":              c.DeezerBaseURL,
		"LASTFM_BASE_URL":              c.LastfmBaseURL,
		"BETTERLYRICS_BASE_URL":        c.BetterLyricsBaseURL,
		"KUGOU_SEARCH_BASE_URL":        c.KugouSearchBaseURL,
		"KUGOU_LYRICS_BASE_URL":        c.KugouLyricsBaseURL,
		"YOUTUBE_BASE_URL":             c.YouTubeBaseURL,
	} {
		baseURL, err := url.Parse(strings.TrimSpace(value))
		if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" {
			return fmt.Errorf("%s must be an http or https URL", name)
		}
	}
	if value := strings.TrimSpace(c.LyricsPlusAPIBaseURL); value != "" {
		baseURL, err := url.Parse(value)
		if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" {
			return fmt.Errorf("LYRICSPLUS_API_BASE_URL must be empty or an http or https URL")
		}
	}
	if strings.TrimSpace(c.MetadataUserAgent) == "" {
		return fmt.Errorf("METADATA_USER_AGENT must not be empty")
	}
	if strings.TrimSpace(c.CoverUserAgent) == "" {
		return fmt.Errorf("COVER_USER_AGENT must not be empty")
	}
	return nil
}

// defaultUserAgent identifies this server to every upstream provider unless a
// provider-specific *_USER_AGENT overrides it.
var defaultUserAgent = "music-utils/" + version.Version + " (+https://gru0.dev)"

// statsEndpointNames is the complete set of servable /api/stats/* endpoints.
var statsEndpointNames = []string{"metadata", "lyrics", "covers", "total", "songs", "providers"}

// envReader reads typed environment variables. An unset (or blank) variable
// yields the default; a set but malformed one also yields the default and is
// recorded in errs, so one startup reports every bad value at once.
type envReader struct {
	errs []error
}

func (e *envReader) fail(name, format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf("%s "+format, append([]any{name}, args...)...))
}

func (e *envReader) raw(name string) (string, bool) {
	value := strings.TrimSpace(os.Getenv(name))
	return value, value != ""
}

func (e *envReader) str(name, fallback string) string {
	if value, ok := e.raw(name); ok {
		return value
	}
	return fallback
}

func (e *envReader) intAtLeast(name string, fallback, minimum int, requirement string) int {
	value, ok := e.raw(name)
	if !ok {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < minimum {
		e.fail(name, "must be %s, got %q", requirement, value)
		return fallback
	}
	return parsed
}

// positive reads an integer that must be at least 1.
func (e *envReader) positive(name string, fallback int) int {
	return e.intAtLeast(name, fallback, 1, "a positive integer")
}

// optionalPositive reads an integer where 0 means "not set" and the caller
// picks the behavior instead.
func (e *envReader) optionalPositive(name string, fallback int) int {
	return e.intAtLeast(name, fallback, 0, "zero or a positive integer")
}

// retentionDays reads REQUEST_LOG_RETENTION_DAYS, where 0 and -1 both mean
// "keep forever"; -1 is normalized to 0.
func (e *envReader) retentionDays(name string, fallback int) int {
	return max(e.intAtLeast(name, fallback, -1, "an integer >= -1 (0 or -1 keeps forever)"), 0)
}

// hour reads a 0-23 hour of the day.
func (e *envReader) hour(name string, fallback int) int {
	parsed := e.intAtLeast(name, fallback, 0, "an hour between 0 and 23")
	if parsed > 23 {
		e.fail(name, "must be an hour between 0 and 23, got %d", parsed)
		return fallback
	}
	return parsed
}

func (e *envReader) int64(name string, fallback int64) int64 {
	value, ok := e.raw(name)
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		e.fail(name, "must be an integer, got %q", value)
		return fallback
	}
	return parsed
}

func (e *envReader) bool(name string, fallback bool) bool {
	value, ok := e.raw(name)
	if !ok {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		e.fail(name, "must be a boolean, got %q", value)
		return fallback
	}
	return parsed
}

// list reads a comma-separated list, dropping blank entries.
func (e *envReader) list(name string) []string {
	value, ok := e.raw(name)
	if !ok {
		return nil
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// statsEndpoints reads STATS_ENDPOINTS: a comma-separated, case-insensitive
// list of /api/stats/* endpoints to serve, where "all" selects every one and
// unset selects none. Unknown names are reported as errors.
func (e *envReader) statsEndpoints(name string) []string {
	var endpoints []string
	for _, token := range e.list(name) {
		token = strings.ToLower(token)
		if token == "all" {
			return slices.Clone(statsEndpointNames)
		}
		if !slices.Contains(statsEndpointNames, token) {
			e.fail(name, "may only contain %s, or all; got %q", strings.Join(statsEndpointNames, ", "), token)
			continue
		}
		if !slices.Contains(endpoints, token) {
			endpoints = append(endpoints, token)
		}
	}
	return endpoints
}

// LyricsSource is the configuration shared by the lyricsrc-family providers
// (Limusic, LrcRed, SimpMusic, Paxsenix, NetEase, AMLL). Each reads
// <PREFIX>_ENABLED, <PREFIX>_BASE_URL, <PREFIX>_USER_AGENT and
// <PREFIX>_TIMEOUT_MS; Paxsenix also reads PAXSENIX_SEARCH_BASE_URL.
type LyricsSource struct {
	Prefix        string
	Enabled       bool
	BaseURL       string
	SearchBaseURL string
	UserAgent     string
	TimeoutMS     int
}

// Timeout is the source's request timeout.
func (s LyricsSource) Timeout() time.Duration {
	return time.Duration(s.TimeoutMS) * time.Millisecond
}

// LyricsSources lists every lyricsrc-family provider's configuration.
func (c Config) LyricsSources() []LyricsSource {
	return []LyricsSource{c.Limusic, c.LrcRed, c.SimpMusic, c.Paxsenix, c.NetEase, c.AMLL}
}

func (e *envReader) lyricsSource(prefix, baseURL, searchBaseURL, userAgent string) LyricsSource {
	source := LyricsSource{
		Prefix:    prefix,
		Enabled:   e.bool(prefix+"_ENABLED", true),
		BaseURL:   e.str(prefix+"_BASE_URL", baseURL),
		UserAgent: e.str(prefix+"_USER_AGENT", userAgent),
		TimeoutMS: e.positive(prefix+"_TIMEOUT_MS", defaultLyricsSourceTimeoutMS),
	}
	if searchBaseURL != "" {
		source.SearchBaseURL = e.str(prefix+"_SEARCH_BASE_URL", searchBaseURL)
	}
	return source
}

func (s LyricsSource) validate() error {
	if s.TimeoutMS < 1 {
		return fmt.Errorf("%s_TIMEOUT_MS must be positive", s.Prefix)
	}
	if strings.TrimSpace(s.UserAgent) == "" {
		return fmt.Errorf("%s_USER_AGENT must not be empty", s.Prefix)
	}
	urls := map[string]string{s.Prefix + "_BASE_URL": s.BaseURL}
	if s.Prefix == "PAXSENIX" {
		urls[s.Prefix+"_SEARCH_BASE_URL"] = s.SearchBaseURL
	}
	for name, value := range urls {
		baseURL, err := url.Parse(strings.TrimSpace(value))
		if err != nil || (baseURL.Scheme != "http" && baseURL.Scheme != "https") || baseURL.Host == "" {
			return fmt.Errorf("%s must be an http or https URL", name)
		}
	}
	return nil
}
