package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"go-microservice/models"
)

const (
	// Bucket creation backoff: starts at ensureBaseDelay, doubles, and stops
	// growing at ensureMaxDelay. There is no overall deadline on purpose.
	ensureBaseDelay = 250 * time.Millisecond
	ensureMaxDelay  = 5 * time.Second

	// An audit batch is written at most auditAttempts times in total.
	auditAttempts  = 3
	auditBaseDelay = 250 * time.Millisecond

	contentTypeNDJSON = "application/x-ndjson"
	contentTypeJSON   = "application/json"

	// Operation names reported to the observer and the error callback.
	opEnsureBucket = "ensure_bucket"
	opPutAudit     = "put_audit"
	opPutExport    = "put_export"
)

// ErrStorageUnavailable is returned when the bucket is not ready yet.
var ErrStorageUnavailable = errors.New("storage unavailable")

// ObjectStore is the object storage the integration service writes to.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, body []byte, contentType string) error
}

// MinioStore is an ObjectStore backed by a MinIO (S3 compatible) server.
// The client keeps its own internal retries for network errors; they are left
// on so a short MinIO hiccup does not cost a whole batch.
type MinioStore struct {
	client *minio.Client
	bucket string
}

// NewMinioStore builds a store for one bucket. It does not contact the server.
func NewMinioStore(endpoint, accessKey, secretKey, bucket string, useSSL bool) (*MinioStore, error) {
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		// A fixed region saves a bucket location lookup before the first request.
		Region: "us-east-1",
	})
	if err != nil {
		return nil, fmt.Errorf("create s3 client for %q: %w", endpoint, err)
	}
	return &MinioStore{client: client, bucket: bucket}, nil
}

// EnsureBucket creates the bucket unless it already exists.
func (m *MinioStore) EnsureBucket(ctx context.Context) error {
	exists, err := m.client.BucketExists(ctx, m.bucket)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	err = m.client.MakeBucket(ctx, m.bucket, minio.MakeBucketOptions{})
	// Another replica may have created it between the two calls.
	if err != nil && minio.ToErrorResponse(err).Code == "BucketAlreadyOwnedByYou" {
		return nil
	}
	return err
}

// Put stores body under key.
func (m *MinioStore) Put(ctx context.Context, key string, body []byte, contentType string) error {
	_, err := m.client.PutObject(ctx, m.bucket, key, bytes.NewReader(body), int64(len(body)),
		minio.PutObjectOptions{ContentType: contentType})
	return err
}

// Option customizes an IntegrationService; mostly useful in tests.
type Option func(*IntegrationService)

// WithNow replaces the clock used for object keys.
func WithNow(now func() time.Time) Option {
	return func(s *IntegrationService) { s.now = now }
}

// WithSleep replaces the cancellable sleep used between retries.
func WithSleep(sleep func(ctx context.Context, d time.Duration) error) Option {
	return func(s *IntegrationService) { s.sleep = sleep }
}

// WithObserve sets a callback that sees every storage operation with its
// result ("ok" or "error").
func WithObserve(observe func(op, result string)) Option {
	return func(s *IntegrationService) { s.observe = observe }
}

// WithOnError sets a callback invoked when an operation finally fails.
func WithOnError(onError func(op string, err error)) Option {
	return func(s *IntegrationService) { s.onError = onError }
}

// IntegrationService writes audit batches and user exports to object storage.
// All methods are safe for concurrent use.
type IntegrationService struct {
	store  ObjectStore
	bucket string
	log    *slog.Logger

	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
	observe func(op, result string)
	onError func(op string, err error)

	ready atomic.Bool
	seq   atomic.Int64
	// done is closed when the bucket loop started by Start exits.
	done chan struct{}
}

// NewIntegrationService returns a service over store. The bucket name is only
// used for log lines and for Bucket(); the store itself knows which bucket it
// writes to.
func NewIntegrationService(store ObjectStore, bucket string, log *slog.Logger, opts ...Option) *IntegrationService {
	s := &IntegrationService{
		store:   store,
		bucket:  bucket,
		log:     log,
		now:     time.Now,
		sleep:   sleepCtx,
		observe: func(string, string) {},
		onError: func(string, error) {},
		done:    make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start creates the bucket in the background, retrying until it succeeds or
// ctx is cancelled. The service can be used for HTTP meanwhile: Ready reports
// false until the bucket exists. Start must be called at most once.
func (s *IntegrationService) Start(ctx context.Context) {
	go s.ensureBucketLoop(ctx)
}

func (s *IntegrationService) ensureBucketLoop(ctx context.Context) {
	defer close(s.done)
	delay := ensureBaseDelay
	for attempt := 1; ; attempt++ {
		err := s.store.EnsureBucket(ctx)
		if err == nil {
			s.observe(opEnsureBucket, "ok")
			s.ready.Store(true)
			s.log.Info("s3 bucket ready", "bucket", s.bucket, "attempts", attempt)
			return
		}
		s.observe(opEnsureBucket, "error")
		s.log.Warn("s3 bucket attempt failed", "bucket", s.bucket, "attempt", attempt,
			"error", err, "retry_in", delay.String())
		if s.sleep(ctx, delay) != nil {
			s.log.Warn("s3 bucket not ready", "bucket", s.bucket, "attempts", attempt)
			return
		}
		delay = min(delay*2, ensureMaxDelay)
	}
}

// Ready reports whether the bucket has been created. It is safe on a nil
// receiver, so a typed nil stored in an interface reads as "not ready".
func (s *IntegrationService) Ready() bool {
	return s != nil && s.ready.Load()
}

// Bucket returns the bucket name.
func (s *IntegrationService) Bucket() string {
	if s == nil {
		return ""
	}
	return s.bucket
}

// PutAuditBatch writes lines (JSON documents without a trailing newline) as
// one JSONL object and returns its key. It makes three attempts in total.
func (s *IntegrationService) PutAuditBatch(ctx context.Context, lines [][]byte) (key string, err error) {
	if len(lines) == 0 {
		return "", nil
	}
	var body bytes.Buffer
	for _, l := range lines {
		body.Write(l)
		body.WriteByte('\n')
	}
	// The key is fixed before the first attempt so that retries overwrite the
	// same object instead of leaving duplicates.
	now := s.now().UTC()
	key = fmt.Sprintf("audit/%s-%d.jsonl", now.Format("2006/01/02/150405"), s.seq.Add(1))

	delay := auditBaseDelay
	for attempt := 1; ; attempt++ {
		err = s.store.Put(ctx, key, body.Bytes(), contentTypeNDJSON)
		if err == nil {
			s.observe(opPutAudit, "ok")
			return key, nil
		}
		if attempt == auditAttempts || s.sleep(ctx, delay) != nil {
			break
		}
		delay *= 2
	}
	err = fmt.Errorf("put audit batch %s: %w", key, err)
	s.observe(opPutAudit, "error")
	s.onError(opPutAudit, err)
	return "", err
}

// ExportUsers writes a snapshot of users as one JSON array and returns the
// object key. There is a single attempt: the caller's request has a deadline.
func (s *IntegrationService) ExportUsers(ctx context.Context, users []models.User) (key string, err error) {
	if !s.Ready() {
		return "", ErrStorageUnavailable
	}
	if users == nil {
		users = []models.User{}
	}
	body, err := json.Marshal(users)
	if err != nil {
		return "", fmt.Errorf("encode users: %w", err)
	}
	// Milliseconds plus a random suffix: two exports in the same moment must
	// not overwrite each other.
	var suffix [2]byte
	_, _ = rand.Read(suffix[:])
	key = fmt.Sprintf("exports/users-%s-%s.json", s.now().UTC().Format("20060102T150405.000Z"), hex.EncodeToString(suffix[:]))

	if err := s.store.Put(ctx, key, body, contentTypeJSON); err != nil {
		err = fmt.Errorf("put export %s: %w", key, err)
		s.observe(opPutExport, "error")
		s.onError(opPutExport, err)
		return "", err
	}
	s.observe(opPutExport, "ok")
	return key, nil
}
