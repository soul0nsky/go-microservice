package utils

import (
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"
)

// Config хранит настройки сервиса из переменных окружения.
type Config struct {
	HTTPAddr           string
	RateLimit          float64
	RateBurst          int
	S3Endpoint         string
	S3Bucket           string
	S3AccessKey        string
	S3SecretKey        string
	S3UseSSL           bool
	AuditMode          string
	AuditBatchSize     int
	AuditFlushInterval time.Duration
	LogLevel           string
	ShutdownTimeout    time.Duration
}

// LoadConfig собирает Config через getenv. Пустая переменная заменяется значением по
// умолчанию, поэтому сервис стартует без файла .env. Неверное значение даёт ошибку с
// именем переменной, и опечатка останавливает запуск, а не проходит незамеченной.
func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{
		HTTPAddr:           str(getenv, "HTTP_ADDR", ":8080"),
		S3Endpoint:         str(getenv, "S3_ENDPOINT", "minio:9000"),
		S3Bucket:           str(getenv, "S3_BUCKET", "users-audit"),
		S3AccessKey:        str(getenv, "S3_ACCESS_KEY", "minioadmin"),
		S3SecretKey:        str(getenv, "S3_SECRET_KEY", "minioadmin"),
		AuditMode:          str(getenv, "AUDIT_MODE", "object"),
		LogLevel:           str(getenv, "LOG_LEVEL", "info"),
		AuditFlushInterval: 5 * time.Second,
		ShutdownTimeout:    10 * time.Second,
	}

	var err error
	// Имена RATE_LIMIT и RATE_BURST и умолчания 1000 и 100 заданы новой редакцией задания.
	if c.RateLimit, err = floatVar(getenv, "RATE_LIMIT", 1000); err != nil {
		return Config{}, err
	}
	if c.RateLimit <= 0 {
		return Config{}, fmt.Errorf("RATE_LIMIT: must be greater than 0, got %v", c.RateLimit)
	}
	if c.RateBurst, err = intVar(getenv, "RATE_BURST", 100); err != nil {
		return Config{}, err
	}
	if c.RateBurst < 1 {
		return Config{}, fmt.Errorf("RATE_BURST: must be at least 1, got %d", c.RateBurst)
	}
	// object пишет каждую операцию отдельным JSON-объектом, как в задании;
	// batch копит события и пишет пачку одним объектом JSONL.
	if c.AuditMode != "object" && c.AuditMode != "batch" {
		return Config{}, fmt.Errorf("AUDIT_MODE: want object or batch, got %q", c.AuditMode)
	}
	if c.AuditBatchSize, err = intVar(getenv, "AUDIT_BATCH_SIZE", 100); err != nil {
		return Config{}, err
	}
	if c.AuditBatchSize < 1 {
		return Config{}, fmt.Errorf("AUDIT_BATCH_SIZE: must be at least 1, got %d", c.AuditBatchSize)
	}
	if c.AuditFlushInterval, err = durationVar(getenv, "AUDIT_FLUSH_INTERVAL", c.AuditFlushInterval); err != nil {
		return Config{}, err
	}
	if c.S3UseSSL, err = boolVar(getenv, "S3_USE_SSL", false); err != nil {
		return Config{}, err
	}
	if c.ShutdownTimeout, err = durationVar(getenv, "SHUTDOWN_TIMEOUT", c.ShutdownTimeout); err != nil {
		return Config{}, err
	}
	return c, nil
}

// LogValue реализует slog.LogValuer и не включает ключи S3, поэтому
// запись всего Config в журнал при старте их не раскрывает.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("http_addr", c.HTTPAddr),
		slog.Float64("rate_limit", c.RateLimit),
		slog.Int("rate_burst", c.RateBurst),
		slog.String("s3_endpoint", c.S3Endpoint),
		slog.String("s3_bucket", c.S3Bucket),
		slog.Bool("s3_use_ssl", c.S3UseSSL),
		slog.String("audit_mode", c.AuditMode),
		slog.Int("audit_batch_size", c.AuditBatchSize),
		slog.Duration("audit_flush_interval", c.AuditFlushInterval),
		slog.String("log_level", c.LogLevel),
		slog.Duration("shutdown_timeout", c.ShutdownTimeout),
	)
}

func str(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}

func intVar(getenv func(string) string, key string, def int) (int, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: want a non-negative integer, got %q", key, v)
	}
	return n, nil
}

func floatVar(getenv func(string) string, key string, def float64) (float64, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	// NaN проходит любые сравнения, поэтому отсекается отдельно, как и Inf.
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s: want a non-negative number, got %q", key, v)
	}
	return f, nil
}

func boolVar(getenv func(string) string, key string, def bool) (bool, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: want a boolean, got %q", key, v)
	}
	return b, nil
}

func durationVar(getenv func(string) string, key string, def time.Duration) (time.Duration, error) {
	v := getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: want a positive duration like 5s, got %q", key, v)
	}
	return d, nil
}
