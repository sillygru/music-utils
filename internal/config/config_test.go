package config

import (
	"slices"
	"strings"
	"testing"
)

func TestLoadDefaultsAreValid(t *testing.T) {
	t.Chdir(t.TempDir()) // no .env
	cfg, err := LoadAndValidate()
	if err != nil {
		t.Fatalf("defaults do not validate: %v", err)
	}
	if cfg.Port != defaultPort || cfg.JobIdleGapMS != defaultJobIdleGapMS || cfg.StatsEndpoints != nil {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadReportsEveryMalformedValue(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("DB_MAX_OPEN_CONNS", "lots")
	t.Setenv("TRUST_PROXY", "maybe")
	t.Setenv("JOB_IDLE_GAP_MS", "0")
	t.Setenv("COVER_REFRESH_START_HOUR", "24")
	t.Setenv("STATS_ENDPOINTS", "metadata,bogus")

	cfg, err := Load()
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"DB_MAX_OPEN_CONNS", "TRUST_PROXY", "JOB_IDLE_GAP_MS", "COVER_REFRESH_START_HOUR", "STATS_ENDPOINTS"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error does not mention %s: %v", name, err)
		}
	}
	// Malformed values fall back to defaults so read-only tools can proceed.
	if cfg.DBMaxOpenConns != defaultDBMaxOpenConns || cfg.TrustProxy != defaultTrustProxy {
		t.Errorf("malformed values did not fall back to defaults: %+v", cfg)
	}
	if !slices.Equal(cfg.StatsEndpoints, []string{"metadata"}) {
		t.Errorf("StatsEndpoints = %v", cfg.StatsEndpoints)
	}
	if _, err := LoadAndValidate(); err == nil {
		t.Fatal("LoadAndValidate accepted malformed values")
	}
}

func TestLoadParsesSpecialForms(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("REQUEST_LOG_RETENTION_DAYS", "-1")
	t.Setenv("COVER_REFRESH_START_HOUR", "0")
	t.Setenv("UPSTREAM_PACE_MS", "0")
	t.Setenv("STATS_ENDPOINTS", " Lyrics , lyrics,ALL ")
	t.Setenv("LYRICSPLUS_MIRRORS", "https://a.example, ,https://b.example")

	cfg, err := LoadAndValidate()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestLogRetentionDays != 0 {
		t.Errorf("retention -1 should mean keep forever (0), got %d", cfg.RequestLogRetentionDays)
	}
	if cfg.CoverRefreshStartHour != 0 {
		t.Errorf("midnight start hour lost: %d", cfg.CoverRefreshStartHour)
	}
	if !slices.Equal(cfg.StatsEndpoints, statsEndpointNames) {
		t.Errorf("STATS_ENDPOINTS=all gave %v", cfg.StatsEndpoints)
	}
	if !slices.Equal(cfg.LyricsPlusMirrors, []string{"https://a.example", "https://b.example"}) {
		t.Errorf("mirrors = %v", cfg.LyricsPlusMirrors)
	}
}

func TestValidateRejectsUnsafeCombinations(t *testing.T) {
	t.Chdir(t.TempDir())
	base, err := LoadAndValidate()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Config){
		"shared db path":   func(c *Config) { c.LyricsDBPath = c.MetadataDBPath },
		"bad log level":    func(c *Config) { c.LogLevel = "verbose" },
		"bad base url":     func(c *Config) { c.ITunesBaseURL = "ftp://example.com" },
		"short queue wait": func(c *Config) { c.FallbackQueueWaitMS = 10 },
	}
	for name, mutate := range cases {
		cfg := base
		mutate(&cfg)
		if cfg.Validate() == nil {
			t.Errorf("%s: Validate accepted it", name)
		}
	}
}

func TestDotEnvDoesNotOverrideEnvironment(t *testing.T) {
	t.Setenv("MU_TEST_SET", "from-env")
	t.Setenv("MU_TEST_UNSET", "")
	if err := parseAndSetDotEnv("# comment\nexport MU_TEST_SET=from-file\nMU_TEST_UNSET=\"quoted value\"\nnot a pair\n"); err != nil {
		t.Fatal(err)
	}
	e := &envReader{}
	if got := e.str("MU_TEST_SET", ""); got != "from-env" {
		t.Errorf("MU_TEST_SET = %q", got)
	}
	if got := e.str("MU_TEST_UNSET", ""); got != "quoted value" {
		t.Errorf("MU_TEST_UNSET = %q", got)
	}
}
