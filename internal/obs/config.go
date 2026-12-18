package obs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Config is the observability part of RSAP_HOME/config.json. Every field is optional; the zero
// value is the default: logs at info, payloads redacted, no metrics listener, no export.
type Config struct {
	LogLevel    string `json:"log_level,omitempty"`    // debug | info | warn | error
	LogPayloads bool   `json:"log_payloads,omitempty"` // debug switch, off; logs a warning when on (P18-R2)

	// MetricsPort > 0 serves Prometheus text on MetricsAddr:MetricsPort/metrics (P18-R3).
	// MetricsAddr defaults to 127.0.0.1. On any address that is not loopback the endpoint
	// requires "Authorization: Bearer <token>", the token being RSAP_HOME/metrics.token.
	MetricsPort int    `json:"metrics_port,omitempty"`
	MetricsAddr string `json:"metrics_addr,omitempty"`

	OTel struct {
		Endpoint string `json:"endpoint,omitempty"` // OTLP/HTTP JSON traces endpoint; "" = off
	} `json:"otel,omitempty"`
}

// ConfigFile is RSAP_HOME/config.json.
func ConfigFile(home string) string { return filepath.Join(home, "config.json") }

// LoadConfig reads home/config.json; a missing file is the default config.
func LoadConfig(home string) (Config, error) {
	var c Config
	b, err := os.ReadFile(ConfigFile(home))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", ConfigFile(home), err)
	}
	if c.LogLevel != "" {
		if _, err := ParseLevel(c.LogLevel); err != nil {
			return c, fmt.Errorf("%s: %w", ConfigFile(home), err)
		}
	}
	if c.MetricsPort < 0 || c.MetricsPort > 65535 {
		return c, fmt.Errorf("%s: metrics_port %d out of range", ConfigFile(home), c.MetricsPort)
	}
	return c, nil
}
