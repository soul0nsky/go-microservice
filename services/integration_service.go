package services

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	// Пауза между попытками создать бакет начинается с ensureBaseDelay,
	// удваивается и перестаёт расти на ensureMaxDelay. Общего срока намеренно нет.
	ensureBaseDelay = 250 * time.Millisecond
	ensureMaxDelay  = 5 * time.Second

	// Объект аудита записывается не больше auditAttempts раз.
	auditAttempts  = 3
	auditBaseDelay = 250 * time.Millisecond

	contentTypeJSON   = "application/json"
	contentTypeNDJSON = "application/x-ndjson"

	// Имена операций, они же метка op в s3_operations_total и Action в событиях ошибок.
	opEnsureBucket = "ensure_bucket"
	opPutAudit     = "put_audit"
)

// ObjectStore это объектное хранилище, в которое пишет сервис интеграции.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, body []byte, contentType string) error
}

// MinioStore реализует ObjectStore поверх MinIO, S3-совместимого
// сервера. Встроенные повторы клиента при сетевых ошибках оставлены
// включёнными, чтобы короткий сбой MinIO не стоил записи журнала.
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

// IntegrationService ведёт журнал операций в объектном хранилище: на каждое
// событие POST, PUT или DELETE один JSON-объект или, в режиме пачек, одна
// строка общего объекта JSONL. Самих пользователей в S3 нет, они живут в памяти
// сервиса. Все методы безопасны для конкурентного вызова.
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
// только для журнала, а в какой бакет писать, store знает сам.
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

// PutAuditEvent записывает событие отдельным JSON-объектом и возвращает его
// ключ, например audit/2026/12/03/153012.123456-create-42-7.json: дата, время
// с микросекундами, операция, id пользователя и порядковый номер. Номер не
// даёт двум операциям в одну микросекунду перезаписать друг друга. Всего
// делается три попытки.
func (s *IntegrationService) PutAuditEvent(ctx context.Context, ev Event) (key string, err error) {
	body, err := json.Marshal(ev)
	if err != nil {
		return "", fmt.Errorf("encode audit event: %w", err)
	}
	at := ev.At
	if at.IsZero() {
		at = s.now()
	}
	key = fmt.Sprintf("audit/%s-%s-%d-%d.json",
		at.UTC().Format("2006/01/02/150405.000000"), strings.ToLower(ev.Action), ev.UserID, s.seq.Add(1))
	if err := s.put(ctx, key, body, contentTypeJSON); err != nil {
		return "", err
	}
	return key, nil
}

// PutAuditBatch записывает lines (JSON-документы без перевода строки в конце)
// одним объектом JSONL и возвращает его ключ, например
// audit/2026/12/03/153012-batch-7.jsonl. Всего делается три попытки.
func (s *IntegrationService) PutAuditBatch(ctx context.Context, lines [][]byte) (key string, err error) {
	if len(lines) == 0 {
		return "", nil
	}
	var body bytes.Buffer
	for _, l := range lines {
		body.Write(l)
		body.WriteByte('\n')
	}
	key = fmt.Sprintf("audit/%s-batch-%d.jsonl", s.now().UTC().Format("2006/01/02/150405"), s.seq.Add(1))
	if err := s.put(ctx, key, body.Bytes(), contentTypeNDJSON); err != nil {
		return "", err
	}
	return key, nil
}

// put пишет объект под заранее выбранным ключом: повторы перезаписывают тот же
// объект, а не плодят дубликаты. Пауза между попытками растёт вдвое.
func (s *IntegrationService) put(ctx context.Context, key string, body []byte, contentType string) error {
	var err error
	delay := auditBaseDelay
	for attempt := 1; ; attempt++ {
		err = s.store.Put(ctx, key, body, contentType)
		if err == nil {
			s.observe(opPutAudit, "ok")
			return nil
		}
		if attempt == auditAttempts || s.sleep(ctx, delay) != nil {
			break
		}
		delay *= 2
	}
	err = fmt.Errorf("put audit object %s: %w", key, err)
	s.observe(opPutAudit, "error")
	s.onError(opPutAudit, err)
	return err
}
