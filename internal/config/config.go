package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"scraper-kit/internal/domain"
)

// Config is the root application configuration loaded from config.yaml and environment variables.
type Config struct {
	App      AppConfig      `yaml:"app"`
	Defaults DefaultsConfig `yaml:"defaults"`
	Proxies  []string       `yaml:"proxies"`
	Export   ExportConfig   `yaml:"export"`
	Sources  []SourceConfig `yaml:"sources"`

	// Env-backed fields (never stored in YAML).
	TelegramToken  string `yaml:"-"`
	TelegramChatID string `yaml:"-"`
	DBPath         string `yaml:"-"`
}

// AppConfig holds process-wide settings.
type AppConfig struct {
	Mode           string `yaml:"mode"` // batch | watch
	LogLevel       string `yaml:"log_level"`
	DebugDumpDir   string `yaml:"debug_dump_dir"`
	DebugDumpLimit int    `yaml:"debug_dump_limit"`
}

// DefaultsConfig defines fallback operational policies inherited by each source.
type DefaultsConfig struct {
	Interval            time.Duration        `yaml:"interval"`
	Workers             int                  `yaml:"workers"`
	RPS                 float64              `yaml:"rps"`
	MinRPS              float64              `yaml:"min_rps"`
	MaxRPS              float64              `yaml:"max_rps"`
	RetryMax            int                  `yaml:"retry_max"`
	RetryBaseDelay      time.Duration        `yaml:"retry_base_delay"`
	Timeout             time.Duration        `yaml:"timeout"`
	MinPriceDropPercent float64              `yaml:"min_price_drop_percent"`
	UserAgents          []string             `yaml:"user_agents"`
	CircuitBreaker      CircuitBreakerConfig `yaml:"circuit_breaker"`
	QualityGate         QualityGateConfig    `yaml:"quality_gate"`
}

// CircuitBreakerConfig governs automatic pausing on repeated errors or access blocks.
type CircuitBreakerConfig struct {
	FailureThreshold int           `yaml:"failure_threshold"`
	Cooldown         time.Duration `yaml:"cooldown"`
}

// QualityGateConfig protects the database from broken layouts and corrupt parses.
type QualityGateConfig struct {
	MinItemsPerPage     int     `yaml:"min_items_per_page"`
	MinValidPriceRatio  float64 `yaml:"min_valid_price_ratio"`
	MaxPriceDropAnomaly float64 `yaml:"max_price_drop_anomaly"`
}

// ExportConfig controls batch output file generation.
type ExportConfig struct {
	Format string `yaml:"format"` // xlsx | csv
	Dir    string `yaml:"dir"`
}

// SourceConfig configures a single scraping target and its overrides.
type SourceConfig struct {
	Name                string            `yaml:"name"`
	Adapter             string            `yaml:"adapter"`
	Enabled             bool              `yaml:"enabled"`
	ProfilePath         string            `yaml:"profile"`
	Fetcher             domain.FetchMode  `yaml:"fetcher"`
	FallbackFetchers    []domain.FetchMode `yaml:"fallback_fetchers"`
	StartURLs           []string          `yaml:"start_urls"`
	Interval            time.Duration     `yaml:"interval"`
	Workers             int               `yaml:"workers"`
	RPS                 float64           `yaml:"rps"`
	MinRPS              float64           `yaml:"min_rps"`
	MaxRPS              float64           `yaml:"max_rps"`
	MaxPages            int               `yaml:"max_pages"`
	MaxItems            int               `yaml:"max_items"`
	MinPriceDropPercent float64           `yaml:"min_price_drop_percent"`
	ExportColumns       []string           `yaml:"export_columns"`
	QualityGate         *QualityGateConfig `yaml:"quality_gate"`
}

// Load reads YAML configuration from path and merges environment overrides.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}

	cfg.applyDefaults()
	cfg.applyEnv()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.App.Mode == "" {
		c.App.Mode = "batch"
	}
	if c.App.LogLevel == "" {
		c.App.LogLevel = "info"
	}
	if c.App.DebugDumpDir == "" {
		c.App.DebugDumpDir = "./data/debug"
	}
	if c.App.DebugDumpLimit <= 0 {
		c.App.DebugDumpLimit = 30
	}

	if c.Defaults.Interval <= 0 {
		c.Defaults.Interval = 10 * time.Minute
	}
	if c.Defaults.Workers <= 0 {
		c.Defaults.Workers = 4
	}
	if c.Defaults.RPS <= 0 {
		c.Defaults.RPS = 1.0
	}
	if c.Defaults.MinRPS <= 0 {
		c.Defaults.MinRPS = 0.2
	}
	if c.Defaults.MaxRPS <= 0 {
		c.Defaults.MaxRPS = c.Defaults.RPS * 2
	}
	if c.Defaults.RetryMax <= 0 {
		c.Defaults.RetryMax = 3
	}
	if c.Defaults.RetryBaseDelay <= 0 {
		c.Defaults.RetryBaseDelay = 1 * time.Second
	}
	if c.Defaults.Timeout <= 0 {
		c.Defaults.Timeout = 20 * time.Second
	}
	if c.Defaults.MinPriceDropPercent <= 0 {
		c.Defaults.MinPriceDropPercent = 5
	}
	if len(c.Defaults.UserAgents) == 0 {
		c.Defaults.UserAgents = []string{
			"ScraperKit/1.0 (+https://github.com/scraper-kit)",
		}
	}
	if c.Defaults.CircuitBreaker.FailureThreshold <= 0 {
		c.Defaults.CircuitBreaker.FailureThreshold = 5
	}
	if c.Defaults.CircuitBreaker.Cooldown <= 0 {
		c.Defaults.CircuitBreaker.Cooldown = 15 * time.Minute
	}
	if c.Defaults.QualityGate.MinValidPriceRatio <= 0 {
		c.Defaults.QualityGate.MinValidPriceRatio = 0.7
	}
	if c.Defaults.QualityGate.MaxPriceDropAnomaly <= 0 {
		c.Defaults.QualityGate.MaxPriceDropAnomaly = 95
	}

	if c.Export.Format == "" {
		c.Export.Format = "xlsx"
	}
	if c.Export.Dir == "" {
		c.Export.Dir = "./data/exports"
	}

	for i := range c.Sources {
		s := &c.Sources[i]
		if s.Adapter == "" {
			s.Adapter = s.Name
		}
		if s.Fetcher == "" {
			s.Fetcher = domain.FetchModeHTTP
		}
		if s.Interval <= 0 {
			s.Interval = c.Defaults.Interval
		}
		if s.Workers <= 0 {
			s.Workers = c.Defaults.Workers
		}
		if s.RPS <= 0 {
			s.RPS = c.Defaults.RPS
		}
		if s.MinRPS <= 0 {
			s.MinRPS = c.Defaults.MinRPS
		}
		if s.MaxRPS <= 0 {
			s.MaxRPS = maxFloat(c.Defaults.MaxRPS, s.RPS)
		}
		if s.MinPriceDropPercent <= 0 {
			s.MinPriceDropPercent = c.Defaults.MinPriceDropPercent
		}
		if s.MaxPages <= 0 {
			s.MaxPages = 50
		}
	}
}

func (c *Config) applyEnv() {
	c.TelegramToken = strings.TrimSpace(os.Getenv("TELEGRAM_TOKEN"))
	c.TelegramChatID = strings.TrimSpace(os.Getenv("TELEGRAM_CHAT_ID"))
	c.DBPath = strings.TrimSpace(os.Getenv("DB_PATH"))
	if c.DBPath == "" {
		c.DBPath = "./data/scraper.db"
	}
}

// Validate ensures the loaded configuration is consistent.
func (c *Config) Validate() error {
	switch c.App.Mode {
	case "batch", "watch":
	default:
		return fmt.Errorf("invalid app.mode %q: expected batch or watch", c.App.Mode)
	}

	switch strings.ToLower(c.Export.Format) {
	case "xlsx", "csv":
	default:
		return fmt.Errorf("invalid export.format %q: expected xlsx or csv", c.Export.Format)
	}

	if len(c.Sources) == 0 {
		return fmt.Errorf("config must define at least one source")
	}

	seen := make(map[string]struct{}, len(c.Sources))
	for _, s := range c.Sources {
		if strings.TrimSpace(s.Name) == "" {
			return fmt.Errorf("source name must not be empty")
		}
		if _, dup := seen[s.Name]; dup {
			return fmt.Errorf("duplicate source name %q", s.Name)
		}
		seen[s.Name] = struct{}{}
	}
	return nil
}

// EffectiveQualityGate resolves source-level overrides over defaults.
func (c *Config) EffectiveQualityGate(s SourceConfig) QualityGateConfig {
	qg := c.Defaults.QualityGate
	if s.QualityGate != nil {
		if s.QualityGate.MinItemsPerPage > 0 {
			qg.MinItemsPerPage = s.QualityGate.MinItemsPerPage
		}
		if s.QualityGate.MinValidPriceRatio > 0 {
			qg.MinValidPriceRatio = s.QualityGate.MinValidPriceRatio
		}
		if s.QualityGate.MaxPriceDropAnomaly > 0 {
			qg.MaxPriceDropAnomaly = s.QualityGate.MaxPriceDropAnomaly
		}
	}
	return qg
}

// RuntimeConfig converts a SourceConfig into the domain-level runtime struct.
func (s SourceConfig) RuntimeConfig() domain.SourceRuntimeConfig {
	return domain.SourceRuntimeConfig{
		Name:                s.Name,
		Adapter:             s.Adapter,
		ProfilePath:         s.ProfilePath,
		DefaultMode:         s.Fetcher,
		FallbackModes:       s.FallbackFetchers,
		StartURLs:           s.StartURLs,
		MaxPages:            s.MaxPages,
		MaxItems:            s.MaxItems,
		MinPriceDropPercent: s.MinPriceDropPercent,
		ExportColumns:       s.ExportColumns,
	}
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
