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
	// Пауза между попытками создать бакет начинается с ensureBaseDelay,
	// удваивается и перестаёт расти на ensureMaxDelay. Общего срока намеренно нет.
	ensureBaseDelay = 250 * time.Millisecond
	ensureMaxDelay  = 5 * time.Second

	// Пачка аудита записывается не больше auditAttempts раз за всё время.
	auditAttempts  = 3
	auditBaseDelay = 250 * time.Millisecond

	contentTypeNDJSON = "application/x-ndjson"
	contentTypeJSON   = "application/json"

	// Имена операций, они же метка op в s3_operations_total и Action в событиях ошибок.
	opEnsureBucket = "ensure_bucket"
	opPutAudit     = "put_audit"
	opPutExport    = "put_export"
)

// ErrStorageUnavailable возвращается, пока бакет не готов.
var ErrStorageUnavailable = errors.New("storage unavailable")

// ObjectStore это объектное хранилище, в которое пишет сервис интеграции.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, body []byte, contentType string) error
}

// MinioStore реализует ObjectStore поверх MinIO, S3-совместимого
// сервера. Встроенные повторы клиента при сетевых ошибках оставлены
// включёнными, чтобы короткий сбой MinIO не стоил целой пачки.
type MinioStore struct {
	client *minio.Client
	bucket string
}

// NewMinioStore создаёт хранилище для одного бакета. К серверу при этом не обращается.
func NewMinioStore(endpoint, accessKey, secretKey, bucket string, useSSL bool) (*MinioStore, error) {
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: useSSL,
		// Фиксированный регион избавляет от запроса
		// расположения бакета перед первым обращением.
		Region: "us-east-1",
	})
	if err != nil {
		return nil, fmt.Errorf("create s3 client for %q: %w", endpoint, err)
	}
	return &MinioStore{client: client, bucket: bucket}, nil
}

func (m *MinioStore) EnsureBucket(ctx context.Context) error {
	exists, err := m.client.BucketExists(ctx, m.bucket)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	err = m.client.MakeBucket(ctx, m.bucket, minio.MakeBucketOptions{})
	// Другая реплика могла создать бакет между двумя вызовами.
	if err != nil && minio.ToErrorResponse(err).Code == "BucketAlreadyOwnedByYou" {
		return nil
	}
	return err
}

func (m *MinioStore) Put(ctx context.Context, key string, body []byte, contentType string) error {
	_, err := m.client.PutObject(ctx, m.bucket, key, bytes.NewReader(body), int64(len(body)),
		minio.PutObjectOptions{ContentType: contentType})
	return err
}

// Option настраивает IntegrationService, в основном в тестах.
type Option func(*IntegrationService)

// WithNow подменяет часы, по которым строятся ключи объектов.
func WithNow(now func() time.Time) Option {
	return func(s *IntegrationService) { s.now = now }
}

// WithSleep подменяет прерываемую паузу между повторами.
func WithSleep(sleep func(ctx context.Context, d time.Duration) error) Option {
	return func(s *IntegrationService) { s.sleep = sleep }
}

// WithObserve задаёт колбэк, который видит каждую
// операцию с хранилищем и её результат, ok или error.
func WithObserve(observe func(op, result string)) Option {
	return func(s *IntegrationService) { s.observe = observe }
}

// WithOnError задаёт колбэк на окончательный сбой операции, после всех повторов.
func WithOnError(onError func(op string, err error)) Option {
	return func(s *IntegrationService) { s.onError = onError }
}

// IntegrationService пишет пачки аудита и выгрузки пользователей в
// объектное хранилище. Все методы безопасны для конкурентного вызова.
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
	// done закрывается, когда завершается цикл создания бакета, запущенный из Start.
	done chan struct{}
}

// NewIntegrationService возвращает сервис поверх store. Имя бакета нужно
// только для журнала и Bucket(), а в какой бакет писать, store знает сам.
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

// Start создаёт бакет в фоне и повторяет попытки, пока не получится или
// пока не отменён ctx. HTTP тем временем уже работает, и Ready возвращает
// false, пока бакета нет. Start вызывается не больше одного раза.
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

// Ready сообщает, создан ли бакет. Метод безопасен на nil-получателе,
// поэтому typed nil, лежащий в интерфейсе, читается как неготовый сервис.
func (s *IntegrationService) Ready() bool {
	return s != nil && s.ready.Load()
}

func (s *IntegrationService) Bucket() string {
	if s == nil {
		return ""
	}
	return s.bucket
}

// PutAuditBatch записывает lines (JSON-документы без перевода строки в конце)
// одним объектом JSONL и возвращает его ключ. Всего делается три попытки.
func (s *IntegrationService) PutAuditBatch(ctx context.Context, lines [][]byte) (key string, err error) {
	if len(lines) == 0 {
		return "", nil
	}
	var body bytes.Buffer
	for _, l := range lines {
		body.Write(l)
		body.WriteByte('\n')
	}
	// Ключ задаётся до первой попытки, чтобы повторы
	// перезаписывали тот же объект, а не плодили дубликаты.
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

// ExportUsers записывает снимок пользователей одним JSON-массивом и возвращает
// ключ объекта. Попытка одна, потому что у запроса клиента есть срок.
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
	// Миллисекунды и случайный суффикс нужны, чтобы две
	// выгрузки в один момент не перезаписали друг друга.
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
