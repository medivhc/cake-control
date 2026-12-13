package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// Config 是进程级运行时配置；策略不放在这里。
type Config struct {
	DBPath          string    `json:"db_path"`
	Listen          string    `json:"listen"`
	DataplaneSocket string    `json:"dataplane_socket"`
	TickMS          int       `json:"tick_ms"`
	ApplyTimeoutMS  int       `json:"apply_timeout_ms"`
	LogLevel        string    `json:"log_level"`
	Retention       Retention `json:"retention"`
}

// Retention 是本地保留策略，0 表示使用内置默认。
type Retention struct {
	AuditDays     int `json:"audit_days"`
	EventsDays    int `json:"events_days"`
	SamplesDays   int `json:"samples_days"`
	TelemetryDays int `json:"telemetry_days"`
}

// Default 返回保守的运行时默认值。
func Default() Config {
	return Config{
		DBPath:          "state.db",
		Listen:          "",
		DataplaneSocket: "",
		TickMS:          250,
		ApplyTimeoutMS:  5000,
		LogLevel:        "info",
		Retention: Retention{
			AuditDays:     180,
			EventsDays:    30,
			SamplesDays:   7,
			TelemetryDays: 90,
		},
	}
}

// Load 读取 JSON 配置（W-02 以 JSON 为最小可实现格式）。
// TODO(W-14): 支持设计中的 YAML 配置，并保持 JSON 兼容。
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("config: decode %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 检查明显非法值；平台相关校验留给 W-14。
func (c Config) Validate() error {
	if c.DBPath == "" {
		return errors.New("config: db_path is required")
	}
	if c.TickMS <= 0 {
		return fmt.Errorf("config: tick_ms must be > 0, got %d", c.TickMS)
	}
	if c.ApplyTimeoutMS <= 0 {
		return fmt.Errorf("config: apply_timeout_ms must be > 0, got %d", c.ApplyTimeoutMS)
	}
	return nil
}
