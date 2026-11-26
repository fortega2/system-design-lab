// Package config loads the application configuration from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"
)

const (
	defaultPort            = 8080
	defaultShutdownTimeout = 10 * time.Second
	defaultDBMaxConns      = 10
	maxDBMaxConns          = 1000
)

// Config holds every knob the lab app exposes. Each experiment changes
// behavior by setting environment variables, never by changing code.
type Config struct {
	Port         int
	InstanceName string
	LogLevel     slog.Level

	// ShutdownDelay is how long the app keeps serving (with /readyz failing)
	// after receiving SIGTERM, so a load balancer can stop routing to it.
	ShutdownDelay time.Duration
	// ShutdownTimeout bounds how long in-flight requests get to finish.
	ShutdownTimeout time.Duration

	// DatabaseURL enables the Postgres store and the /items routes. Empty
	// means the app runs without a database.
	DatabaseURL string
	// DatabaseReadURL sends reads to their own pool. Empty means the primary.
	DatabaseReadURL string
	// DBMaxConns is the size of the primary pool.
	DBMaxConns int32
	// DBReadMaxConns is the size of the read pool; defaults to DBMaxConns.
	DBReadMaxConns int32
	// DBTimeout bounds every query. 0 means no timeout.
	DBTimeout time.Duration
	// ReadyCheckDB makes /readyz ping the database, so every replica leaves
	// the load balancer when the database is down.
	ReadyCheckDB bool
	// ReadYourWrites is READ_YOUR_WRITES=lsn (default off); see store.Config.
	ReadYourWrites bool
}

// Load reads the configuration from the environment, applying defaults.
func Load() (Config, error) {
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}

	var errs []error
	cfg := Config{
		Port:            intEnv("PORT", defaultPort, &errs),
		InstanceName:    stringEnv("INSTANCE_NAME", hostname),
		LogLevel:        levelEnv("LOG_LEVEL", slog.LevelInfo, &errs),
		ShutdownDelay:   durationEnv("SHUTDOWN_DELAY", 0, &errs),
		ShutdownTimeout: durationEnv("SHUTDOWN_TIMEOUT", defaultShutdownTimeout, &errs),
		DatabaseURL:     stringEnv("DATABASE_URL", ""),
		DatabaseReadURL: stringEnv("DATABASE_READ_URL", ""),
		DBTimeout:       durationEnv("DB_TIMEOUT", 0, &errs),
		ReadyCheckDB:    boolEnv("READY_CHECK_DB", true, &errs),
	}

	if cfg.Port <= 0 || cfg.Port > 65535 {
		errs = append(errs, fmt.Errorf("PORT out of range: %d", cfg.Port))
	}

	switch v := stringEnv("READ_YOUR_WRITES", "off"); v {
	case "off":
	case "lsn":
		cfg.ReadYourWrites = true
	default:
		errs = append(errs, fmt.Errorf("READ_YOUR_WRITES must be off or lsn: %q", v))
	}

	if cfg.DatabaseReadURL != "" && cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_READ_URL needs DATABASE_URL: writes always go to the primary"))
	}

	maxConns := intEnv("DB_MAX_CONNS", defaultDBMaxConns, &errs)
	if maxConns < 1 || maxConns > maxDBMaxConns {
		errs = append(errs, fmt.Errorf("DB_MAX_CONNS out of range [1, %d]: %d", maxDBMaxConns, maxConns))
		maxConns = defaultDBMaxConns
	}
	cfg.DBMaxConns = int32(maxConns) // bounded above, cannot overflow

	readMaxConns := intEnv("DB_READ_MAX_CONNS", maxConns, &errs)
	if readMaxConns < 1 || readMaxConns > maxDBMaxConns {
		errs = append(errs, fmt.Errorf("DB_READ_MAX_CONNS out of range [1, %d]: %d", maxDBMaxConns, readMaxConns))
		readMaxConns = maxConns
	}
	cfg.DBReadMaxConns = int32(readMaxConns) // bounded above, cannot overflow

	return cfg, errors.Join(errs...)
}

func stringEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func intEnv(key string, def int, errs *[]error) int {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid integer %q", key, v))
		return def
	}
	return n
}

func boolEnv(key string, def bool, errs *[]error) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid boolean %q", key, v))
		return def
	}
	return b
}

func durationEnv(key string, def time.Duration, errs *[]error) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid duration %q", key, v))
		return def
	}
	return d
}

func levelEnv(key string, def slog.Level, errs *[]error) slog.Level {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(v)); err != nil {
		*errs = append(*errs, fmt.Errorf("%s: invalid level %q", key, v))
		return def
	}
	return lvl
}
