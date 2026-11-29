// Package config holds the Keeper's environment-driven configuration.
package config

import (
	"fmt"
	"os"
	"strconv"
)

type Config struct {
	PGDSN       string
	ListenAddr  string
	MetricsAddr string
	LogLevel    string
	LogFormat   string
	AutoMigrate bool

	// HiveName is written into every token and must match on verification, so
	// two installations that share a key still refuse each other's tokens.
	HiveName string
	// SigningKeyFile holds the Keeper's secret signing key (ADR-0002).
	SigningKeyFile string
	// TrustedKeysFile optionally lists further public keys to accept, one per
	// line, so tokens signed by a previous key survive a rotation.
	TrustedKeysFile string
	// InsecureDevAuth accepts every request without a token. Off by default.
	InsecureDevAuth bool
}

// FromEnv reads HIVED_* environment variables, applying the defaults
// documented in README.md / CONTRIBUTING.md.
func FromEnv() (Config, error) {
	c := Config{
		PGDSN:       getenv("HIVED_PG_DSN", "postgres://hived:hived@localhost:5432/hived?sslmode=disable"),
		ListenAddr:  getenv("HIVED_LISTEN_ADDR", ":8080"),
		MetricsAddr: getenv("HIVED_METRICS_ADDR", ":9090"),
		LogLevel:    getenv("HIVED_LOG_LEVEL", "info"),
		LogFormat:   getenv("HIVED_LOG_FORMAT", "json"),
		AutoMigrate: true,

		HiveName:        getenv("HIVED_HIVE_NAME", "default"),
		SigningKeyFile:  os.Getenv("HIVED_SIGNING_KEY_FILE"),
		TrustedKeysFile: os.Getenv("HIVED_TRUSTED_KEYS_FILE"),
	}
	if v := os.Getenv("HIVED_INSECURE_DEV_AUTH"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_INSECURE_DEV_AUTH: %w", err)
		}
		c.InsecureDevAuth = b
	}
	if v := os.Getenv("HIVED_AUTO_MIGRATE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("config: HIVED_AUTO_MIGRATE: %w", err)
		}
		c.AutoMigrate = b
	}
	return c, nil
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
