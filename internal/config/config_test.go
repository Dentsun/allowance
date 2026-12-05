package config_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Dentsun/allowance/internal/config"
)

const password = "s3cr3t-pw"

// A fake key of the minimum length.
const jwtKey = "unit-test-jwt-key-0123456789abcdef"

// A fake master key of the minimum length.
const masterKey = "unit-test-master-key-0123456789abc"

func setEnv(t *testing.T, databaseURL, httpPort string) {
	t.Helper()
	t.Setenv("ALLOWANCE_DATABASE_URL", databaseURL)
	t.Setenv("ALLOWANCE_HTTP_PORT", httpPort)
	t.Setenv("ALLOWANCE_JWT_KEY", jwtKey)
	t.Setenv("ALLOWANCE_MASTER_KEY", masterKey)
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := "postgres://allowance:allowance@localhost:5433/allowance?sslmode=disable"; cfg.DatabaseURL != want { //nolint:gosec // the local Compose credentials, not a secret
		t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, want)
	}
	if cfg.HTTPPort != 8081 {
		t.Errorf("HTTPPort = %d, want 8081", cfg.HTTPPort)
	}
	if cfg.HTTPHost != "127.0.0.1" {
		t.Errorf("HTTPHost = %q, want 127.0.0.1", cfg.HTTPHost)
	}
}

func TestLoadOverrides(t *testing.T) {
	url := "postgres://u:" + password + "@db.example:6543/other?sslmode=disable"
	setEnv(t, url, "9090")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseURL != url {
		t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, url)
	}
	if cfg.HTTPPort != 9090 {
		t.Errorf("HTTPPort = %d, want 9090", cfg.HTTPPort)
	}
}

func TestLoadHTTPHostOverride(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_HTTP_HOST", "0.0.0.0")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HTTPHost != "0.0.0.0" {
		t.Errorf("HTTPHost = %q, want 0.0.0.0", cfg.HTTPHost)
	}
}

func TestLoadRejectsBadHTTPPort(t *testing.T) {
	for _, port := range []string{"abc", "0", "70000", "-1"} {
		t.Run(port, func(t *testing.T) {
			setEnv(t, "", port)
			if _, err := config.Load(); err == nil {
				t.Fatalf("Load accepted port %q", port)
			}
		})
	}
}

func TestLoadRejectsBadDatabaseURL(t *testing.T) {
	setEnv(t, "postgres://allowance:"+password+"@local host:5433/db", "")
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted an unparseable database URL")
	}
	if strings.Contains(err.Error(), password) {
		t.Errorf("error leaks the password: %v", err)
	}
}

func TestConfigNeverPrintsDatabasePassword(t *testing.T) {
	setEnv(t, "postgres://allowance:"+password+"@localhost:5433/allowance?sslmode=disable", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}

	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()

	for name, out := range outputs {
		if strings.Contains(out, password) {
			t.Errorf("%s leaks the password: %s", name, out)
		}
	}
}

func TestLoadReadsJWTKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.JWTKey) != jwtKey {
		t.Errorf("JWTKey = %q, want %q", cfg.JWTKey, jwtKey)
	}
}

func TestLoadRequiresJWTKey(t *testing.T) {
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_JWT_KEY", "")
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted a missing ALLOWANCE_JWT_KEY")
	}
	if !strings.Contains(err.Error(), "ALLOWANCE_JWT_KEY") {
		t.Errorf("error does not name the variable: %v", err)
	}
}

func TestLoadRejectsShortJWTKey(t *testing.T) {
	short := "short-key-value-31-bytes-abcdefg"[:31]
	setEnv(t, "", "")
	t.Setenv("ALLOWANCE_JWT_KEY", short)
	_, err := config.Load()
	if err == nil {
		t.Fatal("Load accepted a 31-byte key")
	}
	if !strings.Contains(err.Error(), "ALLOWANCE_JWT_KEY") || strings.Contains(err.Error(), short) {
		t.Errorf("error must name the variable and not hold its value: %v", err)
	}
}

func TestConfigNeverPrintsJWTKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()
	for name, out := range outputs {
		if strings.Contains(out, jwtKey) {
			t.Errorf("%s leaks the JWT key: %s", name, out)
		}
	}
}

func TestLoadReadsMasterKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.MasterKey) != masterKey {
		t.Errorf("MasterKey = %q, want %q", cfg.MasterKey, masterKey)
	}
}

func TestLoadRejectsMissingOrShortMasterKey(t *testing.T) {
	for name, value := range map[string]string{"missing": "", "31 bytes": masterKey[:31]} {
		t.Run(name, func(t *testing.T) {
			setEnv(t, "", "")
			t.Setenv("ALLOWANCE_MASTER_KEY", value)
			_, err := config.Load()
			if err == nil {
				t.Fatal("Load accepted it")
			}
			if !strings.Contains(err.Error(), "ALLOWANCE_MASTER_KEY") || (value != "" && strings.Contains(err.Error(), value)) {
				t.Errorf("error must name the variable and not hold its value: %v", err)
			}
		})
	}
}

func TestConfigNeverPrintsMasterKey(t *testing.T) {
	setEnv(t, "", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		outputs[verb] = fmt.Sprintf(verb, cfg)
		outputs[verb+" pointer"] = fmt.Sprintf(verb, &cfg)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("loaded", "config", cfg)
	outputs["slog"] = buf.String()
	for name, out := range outputs {
		if strings.Contains(out, masterKey) {
			t.Errorf("%s leaks the master key: %s", name, out)
		}
	}
}
