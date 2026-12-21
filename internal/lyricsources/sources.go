// Package lyricsources builds the configured lyricsrc-family providers. The
// live server and the lyrics backfill both build them here, so a provider is
// added in one place and appears in every fan-out.
package lyricsources

import (
	"fmt"
	"time"

	"github.com/sillygru/music-utils/internal/amll"
	"github.com/sillygru/music-utils/internal/config"
	"github.com/sillygru/music-utils/internal/limusic"
	"github.com/sillygru/music-utils/internal/lrcred"
	"github.com/sillygru/music-utils/internal/lyricsrc"
	"github.com/sillygru/music-utils/internal/netease"
	"github.com/sillygru/music-utils/internal/pacer"
	"github.com/sillygru/music-utils/internal/paxsenix"
	"github.com/sillygru/music-utils/internal/simpmusic"
)

// Source is one built provider.
type Source struct {
	// Name is the provider's name in the ledger, logs and the pacing lease.
	Name string
	// VideoKeyed providers answer only when a YouTube video ID is supplied, so
	// the backfill (which has none) skips them.
	VideoKeyed bool
	Provider   lyricsrc.Provider
}

type spec struct {
	name       string
	videoKeyed bool
	interval   time.Duration
	source     func(config.Config) config.LyricsSource
	build      func(src config.LyricsSource, userAgent string, pace pacer.Waiter) (lyricsrc.Provider, error)
}

// specs is the provider order. It is also the backfill's tie-break order: when
// two providers return equally good lyrics, the earlier one is kept.
var specs = []spec{
	{name: lrcred.LeaseName, interval: lrcred.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.LrcRed },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return lrcred.NewWithPacer(s.BaseURL, ua, s.Timeout(), p)
		}},
	{name: amll.LeaseName, interval: amll.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.AMLL },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return amll.NewWithPacer(s.BaseURL, ua, s.Timeout(), p)
		}},
	{name: paxsenix.LeaseName, interval: paxsenix.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.Paxsenix },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return paxsenix.NewWithPacer(s.BaseURL, s.SearchBaseURL, ua, s.Timeout(), p)
		}},
	{name: netease.LeaseName, interval: netease.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.NetEase },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return netease.NewWithPacer(s.BaseURL, ua, s.Timeout(), p)
		}},
	{name: limusic.LeaseName, videoKeyed: true, interval: limusic.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.Limusic },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return limusic.NewWithPacer(s.BaseURL, ua, s.Timeout(), p)
		}},
	{name: simpmusic.LeaseName, videoKeyed: true, interval: simpmusic.RequestInterval, source: func(c config.Config) config.LyricsSource { return c.SimpMusic },
		build: func(s config.LyricsSource, ua string, p pacer.Waiter) (lyricsrc.Provider, error) {
			return simpmusic.NewWithPacer(s.BaseURL, ua, s.Timeout(), p)
		}},
}

// Build returns every enabled provider. pace returns the pacer for a provider
// given its lease name and default interval; videoKeyed controls whether
// video-keyed providers are included at all. Providers that fail to configure
// are skipped and reported in errs.
func Build(cfg config.Config, includeVideoKeyed bool, pace func(name string, interval time.Duration) pacer.Waiter) (sources []Source, errs []error) {
	for _, s := range specs {
		src := s.source(cfg)
		if !src.Enabled || (s.videoKeyed && !includeVideoKeyed) {
			continue
		}
		provider, err := s.build(src, src.UserAgent, pace(s.name, s.interval))
		if err != nil {
			errs = append(errs, fmt.Errorf("configure %s: %w", s.name, err))
			continue
		}
		sources = append(sources, Source{Name: s.name, VideoKeyed: s.videoKeyed, Provider: provider})
	}
	return sources, errs
}
