package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config 是进程级运行时配置；策略不放在这里。
//
// W-14 起支持 YAML（默认）与既有 JSON；字段名保持 snake_case 兼容。
type Config struct {
	DBPath          string `json:"db_path" yaml:"db_path"`
	Listen          string `json:"listen" yaml:"listen"`
	Socket          string `json:"socket" yaml:"socket"`
	AuthToken       string `json:"auth_token" yaml:"auth_token"`
	DataplaneSocket string `json:"dataplane_socket" yaml:"dataplane_socket"`
	TickMS          int    `json:"tick_ms" yaml:"tick_ms"`
	ApplyTimeoutMS  int    `json:"apply_timeout_ms" yaml:"apply_timeout_ms"`
	// RequireDataPlane 控制 /v1/readyz 是否要求至少一个数据面在线（§11.2）。
	RequireDataPlane bool      `json:"require_dataplane" yaml:"require_dataplane"`
	LogLevel         string    `json:"log_level" yaml:"log_level"`
	Retention        Retention `json:"retention" yaml:"retention"`
}

// Retention 是本地保留策略，0 表示使用内置默认。
type Retention struct {
	AuditDays     int `json:"audit_days" yaml:"audit_days"`
	EventsDays    int `json:"events_days" yaml:"events_days"`
	SamplesDays   int `json:"samples_days" yaml:"samples_days"`
	TelemetryDays int `json:"telemetry_days" yaml:"telemetry_days"`
}

// Default 返回保守的运行时默认值。
func Default() Config {
	return Config{
		DBPath:           "state.db",
		Listen:           "",
		Socket:           "",
		AuthToken:        "",
		DataplaneSocket:  "",
		TickMS:           250,
		ApplyTimeoutMS:   5000,
		RequireDataPlane: true,
		LogLevel:         "info",
		Retention: Retention{
			AuditDays:     180,
			EventsDays:    30,
			SamplesDays:   7,
			TelemetryDays: 90,
		},
	}
}

// Load 读取 JSON 或 YAML 配置。YAML 由 .yaml/.yml 后缀选择，其余仍按 JSON
// 解析以保持 W-02..W-13 的配置兼容。
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg := Default()
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("config: decode YAML %s: %w", path, err)
		}
	default:
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("config: decode JSON %s: %w", path, err)
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate 检查运行时可配置项。平台路径/权限由 platform 与 server 校验。
func (c Config) Validate() error {
	if strings.TrimSpace(c.DBPath) == "" {
		return errors.New("config: db_path is required")
	}
	if c.TickMS <= 0 {
		return fmt.Errorf("config: tick_ms must be > 0, got %d", c.TickMS)
	}
	if c.ApplyTimeoutMS <= 0 {
		return fmt.Errorf("config: apply_timeout_ms must be > 0, got %d", c.ApplyTimeoutMS)
	}
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: log_level must be debug|info|warn|error, got %q", c.LogLevel)
	}
	if c.Retention.AuditDays < 0 || c.Retention.EventsDays < 0 ||
		c.Retention.SamplesDays < 0 || c.Retention.TelemetryDays < 0 {
		return errors.New("config: retention days must be >= 0")
	}
	if strings.TrimSpace(c.Listen) != "" {
		if strings.TrimSpace(c.AuthToken) == "" {
			return errors.New("config: listen (TCP dev mode) requires auth_token")
		}
		host, port, err := net.SplitHostPort(c.Listen)
		if err != nil {
			return fmt.Errorf("config: listen must be host:port: %w", err)
		}
		if port == "" {
			return errors.New("config: listen port is required")
		}
		if host == "" {
			return errors.New("config: listen host is required (loopback only; remote requires mTLS)")
		}
		if !strings.EqualFold(host, "localhost") {
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return fmt.Errorf("config: listen host %q is not loopback; remote access requires mTLS", host)
			}
		}
	}
	return nil
}
