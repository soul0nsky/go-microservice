package utils

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestConfig_Defaults(t *testing.T) {
	c, err := LoadConfig(envFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		HTTPAddr:           ":8080",
		RateLimit:          1000,
		RateBurst:          100,
		S3Endpoint:         "minio:9000",
		S3Bucket:           "users-audit",
		S3AccessKey:        "minioadmin",
		S3SecretKey:        "minioadmin",
		S3UseSSL:           false,
		AuditMode:          "object",
		AuditBatchSize:     100,
		AuditFlushInterval: 5 * time.Second,
		LogLevel:           "info",
		ShutdownTimeout:    10 * time.Second,
	}
	if c != want {
		t.Fatalf("got %+v, want %+v", c, want)
	}
}

func TestConfig_EnvOverride(t *testing.T) {
	c, err := LoadConfig(envFrom(map[string]string{
		"HTTP_ADDR":            ":9999",
		"RATE_LIMIT":           "1000000",
		"RATE_BURST":           "10",
		"S3_ENDPOINT":          "s3.local:9000",
		"S3_BUCKET":            "b",
		"S3_USE_SSL":           "true",
		"AUDIT_MODE":           "batch",
		"AUDIT_BATCH_SIZE":     "7",
		"AUDIT_FLUSH_INTERVAL": "250ms",
		"LOG_LEVEL":            "debug",
		"SHUTDOWN_TIMEOUT":     "3s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":9999" || c.RateLimit != 1_000_000 || c.RateBurst != 10 ||
		c.S3Endpoint != "s3.local:9000" || c.S3Bucket != "b" || !c.S3UseSSL ||
		c.AuditMode != "batch" || c.AuditBatchSize != 7 || c.AuditFlushInterval != 250*time.Millisecond ||
		c.LogLevel != "debug" || c.ShutdownTimeout != 3*time.Second {
		t.Fatalf("unexpected config %+v", c)
	}
}

func TestConfig_InvalidValue(t *testing.T) {
	cases := []struct{ name, value string }{
		{"RATE_LIMIT", "abc"},
		{"RATE_LIMIT", "0"},
		{"RATE_LIMIT", "-5"},
		{"RATE_LIMIT", "NaN"},
		{"RATE_LIMIT", "Inf"},
		{"RATE_BURST", "0"},
		{"RATE_BURST", "-1"},
		{"RATE_BURST", "1.5"},
		{"S3_USE_SSL", "maybe"},
		{"AUDIT_MODE", "stream"},
		{"AUDIT_BATCH_SIZE", "x"},
		{"AUDIT_BATCH_SIZE", "0"},
		{"AUDIT_FLUSH_INTERVAL", "soon"},
		{"AUDIT_FLUSH_INTERVAL", "-1s"},
		{"SHUTDOWN_TIMEOUT", "10"},
	}
	for _, tc := range cases {
		_, err := LoadConfig(envFrom(map[string]string{tc.name: tc.value}))
		if err == nil {
			t.Errorf("%s=%q: want error", tc.name, tc.value)
			continue
		}
		if !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s=%q: error %q does not name the variable", tc.name, tc.value, err)
		}
	}
}

func TestConfig_SecretsNotLogged(t *testing.T) {
	c, err := LoadConfig(envFrom(map[string]string{
		"S3_ACCESS_KEY": "AKIA-very-secret-id",
		"S3_SECRET_KEY": "very-secret-key-value",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("service starting", "config", c)
	out := buf.String()
	if strings.Contains(out, "very-secret") || strings.Contains(out, "AKIA") {
		t.Fatalf("credentials leaked into log: %s", out)
	}
	if !strings.Contains(out, "s3_bucket") {
		t.Fatalf("config fields missing from log: %s", out)
	}
}
