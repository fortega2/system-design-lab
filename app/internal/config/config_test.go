package config

import (
	"log/slog"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	// Empty means unset: keep the caller's environment out of the defaults.
	for _, key := range []string{
		"PORT", "LOG_LEVEL", "SHUTDOWN_DELAY", "SHUTDOWN_TIMEOUT",
		"DATABASE_URL", "DATABASE_READ_URL", "DB_TIMEOUT", "DB_MAX_CONNS", "DB_READ_MAX_CONNS", "READY_CHECK_DB",
		"READ_YOUR_WRITES",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("INSTANCE_NAME", "test-1")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != 8080 {
		t.Errorf("Port = %d, want 8080", cfg.Port)
	}
	if cfg.InstanceName != "test-1" {
		t.Errorf("InstanceName = %q, want %q", cfg.InstanceName, "test-1")
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want INFO", cfg.LogLevel)
	}
	if cfg.ShutdownTimeout != 10*time.Second {
		t.Errorf("ShutdownTimeout = %v, want 10s", cfg.ShutdownTimeout)
	}
	if cfg.DatabaseURL != "" || cfg.DBMaxConns != 10 || cfg.DBTimeout != 0 {
		t.Errorf("db config = (%q, %d, %v), want (\"\", 10, 0)", cfg.DatabaseURL, cfg.DBMaxConns, cfg.DBTimeout)
	}
	if !cfg.ReadyCheckDB {
		t.Error("ReadyCheckDB = false, want true")
	}
	if cfg.DatabaseReadURL != "" || cfg.DBReadMaxConns != 10 || cfg.ReadYourWrites {
		t.Errorf("read config = (%q, %d, %t), want (\"\", 10, false)", cfg.DatabaseReadURL, cfg.DBReadMaxConns, cfg.ReadYourWrites)
	}
}

func TestLoadOverrides(t *testing.T) {
	t.Setenv("PORT", "9000")
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("SHUTDOWN_DELAY", "5s")
	t.Setenv("READY_CHECK_DB", "false")
	t.Setenv("DATABASE_URL", "postgres://primary/lab")
	t.Setenv("DATABASE_READ_URL", "postgres://replica/lab")
	t.Setenv("READ_YOUR_WRITES", "lsn")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if cfg.Port != 9000 {
		t.Errorf("Port = %d, want 9000", cfg.Port)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Errorf("LogLevel = %v, want DEBUG", cfg.LogLevel)
	}
	if cfg.ShutdownDelay != 5*time.Second {
		t.Errorf("ShutdownDelay = %v, want 5s", cfg.ShutdownDelay)
	}
	if cfg.ReadyCheckDB {
		t.Error("ReadyCheckDB = true, want false")
	}
	if cfg.DatabaseReadURL != "postgres://replica/lab" {
		t.Errorf("DatabaseReadURL = %q, want postgres://replica/lab", cfg.DatabaseReadURL)
	}
	if !cfg.ReadYourWrites {
		t.Error("ReadYourWrites = false, want true for READ_YOUR_WRITES=lsn")
	}
}

func TestLoadInvalid(t *testing.T) {
	tests := []struct {
		name, key, value string
	}{
		{name: "non numeric port", key: "PORT", value: "abc"},
		{name: "port out of range", key: "PORT", value: "70000"},
		{name: "bad duration", key: "SHUTDOWN_DELAY", value: "5 seconds"},
		{name: "bad level", key: "LOG_LEVEL", value: "loud"},
		{name: "zero db conns", key: "DB_MAX_CONNS", value: "0"},
		{name: "too many db conns", key: "DB_MAX_CONNS", value: "5000"},
		{name: "zero read conns", key: "DB_READ_MAX_CONNS", value: "0"},
		{name: "too many read conns", key: "DB_READ_MAX_CONNS", value: "5000"},
		{name: "bad db timeout", key: "DB_TIMEOUT", value: "fast"},
		{name: "bad ready check db", key: "READY_CHECK_DB", value: "maybe"},
		{name: "bad read your writes", key: "READ_YOUR_WRITES", value: "always"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.key, tt.value)
			if _, err := Load(); err == nil {
				t.Errorf("Load() with %s=%q: want error, got nil", tt.key, tt.value)
			}
		})
	}
}

func TestLoadReadURLWithoutPrimary(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_READ_URL", "postgres://replica/lab")

	if _, err := Load(); err == nil {
		t.Error("Load() with DATABASE_READ_URL but no DATABASE_URL: want error, got nil")
	}
}

func TestLoadReadMaxConns(t *testing.T) {
	tests := []struct {
		name, readMax string
		want          int32
	}{
		{name: "defaults to DB_MAX_CONNS", readMax: "", want: 20},
		{name: "own size", readMax: "5", want: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DB_MAX_CONNS", "20")
			t.Setenv("DB_READ_MAX_CONNS", tt.readMax)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if cfg.DBReadMaxConns != tt.want {
				t.Errorf("DBReadMaxConns = %d, want %d", cfg.DBReadMaxConns, tt.want)
			}
		})
	}
}
