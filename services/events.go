package services

import (
	"context"
	"encoding/json"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

const (
	KindUser  = "user"
	KindError = "error"
)

// Действия событий. У KindError в Action вместо них
// лежит код ошибки API или имя операции S3.
const (
	ActionCreate = "CREATE"
	ActionUpdate = "UPDATE"
	ActionDelete = "DELETE"
)

// Имена воркеров, они же значения метки worker в метриках.
const (
	WorkerAudit  = "audit"
	WorkerNotify = "notify"
	WorkerErrors = "errors"
)

const (
	resultOK      = "ok"
	resultDropped = "dropped"
	resultPanic   = "panic"
)

// Режимы журнала операций в S3.
const (
	// AuditModeObject пишет каждое событие отдельным JSON-объектом.
	// Это сценарий из задания и режим по умолчанию.
	AuditModeObject = "object"
	// AuditModeBatch копит события и пишет их одним объектом JSONL: один
	// запрос в S3 на BatchSize событий вместо BatchSize запросов.
	AuditModeBatch = "batch"
)

// auditPutTimeout ограничивает одну запись в S3 вместе с повторами, объекта или
// пачки. Записи, начатые после Shutdown, идут ещё и под его контекстом.
const auditPutTimeout = 10 * time.Second

// Event это одна запись, которую обработчики передают фоновым воркерам.
type Event struct {
	Kind   string `json:"kind"`
	Action string `json:"action"`
	UserID int64  `json:"user_id,omitempty"`
	// Email нужен только воркеру уведомлений. В JSON он не попадает, поэтому
	// в журнал операций в S3 персональные данные пользователя не уходят.
	Email     string    `json:"-"`
	Code      int       `json:"code,omitempty"`
	Err       string    `json:"error,omitempty"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// AuditSink сохраняет журнал операций и возвращает ключ объекта. PutAuditEvent
// пишет одно событие отдельным JSON-объектом, PutAuditBatch пишет пачку одним
// объектом JSONL, где каждая строка это одно Event в JSON без перевода строки
// в конце. Повторы делает сам приёмник, а диспетчер считает возвращённую
// ошибку потерей события или пачки.
type AuditSink interface {
	PutAuditEvent(ctx context.Context, ev Event) (key string, err error)
	PutAuditBatch(ctx context.Context, lines [][]byte) (key string, err error)
}

// Observer получает счётчики воркеров, result принимает значения ok, dropped или panic.
type Observer interface {
	WorkerEvent(worker, result string)
}

// DispatcherConfig задаёт размеры очередей воркеров и режим журнала операций.
// BatchSize и FlushInterval действуют только в режиме AuditModeBatch.
type DispatcherConfig struct {
	AuditBuffer   int
	NotifyBuffer  int
	ErrorsBuffer  int
	AuditMode     string
	BatchSize     int
	FlushInterval time.Duration
}

// DefaultDispatcherConfig возвращает рабочие размеры,
// ими же заменяются неположительные значения.
func DefaultDispatcherConfig() DispatcherConfig {
	return DispatcherConfig{
		AuditBuffer:   4096,
		NotifyBuffer:  1024,
		ErrorsBuffer:  1024,
		AuditMode:     AuditModeObject,
		BatchSize:     100,
		FlushInterval: 5 * time.Second,
	}
}

// withDefaults заменяет неположительные значения и незнакомый режим. С нулевым
// буфером терялось бы каждое событие, а неположительный интервал вызвал бы
// панику в time.NewTicker.
func (c DispatcherConfig) withDefaults() DispatcherConfig {
	def := DefaultDispatcherConfig()
	if c.AuditBuffer <= 0 {
		c.AuditBuffer = def.AuditBuffer
	}
	if c.NotifyBuffer <= 0 {
		c.NotifyBuffer = def.NotifyBuffer
	}
	if c.ErrorsBuffer <= 0 {
		c.ErrorsBuffer = def.ErrorsBuffer
	}
	if c.AuditMode != AuditModeBatch {
		c.AuditMode = AuditModeObject
	}
	if c.BatchSize <= 0 {
		c.BatchSize = def.BatchSize
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = def.FlushInterval
	}
	return c
}

type noopObserver struct{}

func (noopObserver) WorkerEvent(string, string) {}

// Dispatcher раздаёт события трём постоянным фоновым воркерам: аудиту,
// уведомлениям и ошибкам. Обработчики воркеры никогда не ждут.
type Dispatcher struct {
	cfg  DispatcherConfig
	log  *slog.Logger
	sink AuditSink
	obs  Observer

	auditCh  chan Event
	notifyCh chan Event
	errorsCh chan Event

	// mu упорядочивает Publish и Shutdown. Отправка в закрытый
	// канал вызывает панику, поэтому каналы закрываются только
	// тогда, когда ни один Publish не держит блокировку на чтение.
	mu       sync.RWMutex
	closed   bool
	started  bool
	stopCtx  context.Context // задаётся до закрытия каналов
	wg       sync.WaitGroup
	dropped  atomic.Uint64
	errMu    sync.Mutex
	errCount map[int]uint64

	// beforeHandle это хук для тестов, он выполняется внутри recover для каждого события.
	beforeHandle func(worker string, ev Event)
}

// NewDispatcher создаёт очереди. События, опубликованные
// до Start, ждут в буферах. sink и obs могут быть nil.
func NewDispatcher(cfg DispatcherConfig, log *slog.Logger, sink AuditSink, obs Observer) *Dispatcher {
	cfg = cfg.withDefaults()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if obs == nil {
		obs = noopObserver{}
	}
	return &Dispatcher{
		cfg:      cfg,
		log:      log,
		sink:     sink,
		obs:      obs,
		auditCh:  make(chan Event, cfg.AuditBuffer),
		notifyCh: make(chan Event, cfg.NotifyBuffer),
		errorsCh: make(chan Event, cfg.ErrorsBuffer),
		errCount: make(map[int]uint64),
	}
}

// Start запускает воркеры. Повторный вызов и вызов после Shutdown ничего не делают.
func (d *Dispatcher) Start() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started || d.closed {
		return
	}
	d.started = true
	d.wg.Add(3)
	go d.runAudit()
	go d.runNotify()
	go d.runErrors()
	d.log.Info("dispatcher started")
}

// Publish ставит ev в очередь без блокировки. Его можно
// вызывать на nil Dispatcher и после Shutdown. Событие, которое
// не удалось поставить в очередь, учитывается как dropped.
func (d *Dispatcher) Publish(ev Event) {
	if d == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	var targets [2]string
	n := 0
	switch ev.Kind {
	case KindUser:
		switch ev.Action {
		case ActionCreate, ActionDelete:
			targets[0], targets[1], n = WorkerAudit, WorkerNotify, 2
		default:
			targets[0], n = WorkerAudit, 1
		}
	default:
		// KindError и любой неизвестный вид. Лишняя строка
		// в журнале ошибок лучше молча потерянного события.
		targets[0], n = WorkerErrors, 1
	}
	for _, w := range targets[:n] {
		d.send(w, ev)
	}
}

// send вызывается только под d.mu на чтение.
func (d *Dispatcher) send(worker string, ev Event) {
	if d.closed {
		d.drop(worker)
		return
	}
	select {
	case d.queue(worker) <- ev:
	default:
		d.drop(worker)
	}
}

func (d *Dispatcher) drop(worker string) {
	d.dropped.Add(1)
	d.obs.WorkerEvent(worker, resultDropped)
}

func (d *Dispatcher) queue(worker string) chan Event {
	switch worker {
	case WorkerAudit:
		return d.auditCh
	case WorkerNotify:
		return d.notifyCh
	case WorkerErrors:
		return d.errorsCh
	}
	return nil
}

// QueueLen возвращает число событий в очереди воркера, для неизвестного воркера 0.
func (d *Dispatcher) QueueLen(worker string) int {
	if d == nil {
		return 0
	}
	if ch := d.queue(worker); ch != nil {
		return len(ch)
	}
	return 0
}

// ErrorCounts возвращает копию счётчиков событий-ошибок по кодам.
func (d *Dispatcher) ErrorCounts() map[int]uint64 {
	d.errMu.Lock()
	defer d.errMu.Unlock()
	out := make(map[int]uint64, len(d.errCount))
	for k, v := range d.errCount {
		out[k] = v
	}
	return out
}

// Shutdown перестаёт принимать события, даёт воркерам дочитать очереди и ждёт
// их или ctx. Записи аудита, начатые после вызова, идут под ctx, поэтому
// срок вызывающего ограничивает дочитывание очереди. Запись, начатая раньше,
// живёт не дольше auditPutTimeout. Повторный вызов безопасен.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.stopCtx = ctx
	close(d.auditCh)
	close(d.notifyCh)
	close(d.errorsCh)
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		d.log.Info("dispatcher stopped", "dropped", d.dropped.Load())
		return nil
	case <-ctx.Done():
		d.log.Warn("dispatcher shutdown interrupted", "dropped", d.dropped.Load(), "error", ctx.Err())
		return ctx.Err()
	}
}

// guard выполняет fn и превращает панику в строку журнала и счётчик panic,
// чтобы одно плохое событие не убило воркер, ведь паника в горутине роняет
// весь процесс. Возвращает true, если fn завершилась штатно.
func (d *Dispatcher) guard(worker string, fn func()) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			d.log.Error("worker panic recovered",
				"worker", worker, "panic", v, "stack", string(debug.Stack()))
			d.obs.WorkerEvent(worker, resultPanic)
			ok = false
		}
	}()
	fn()
	return true
}

// safe обрабатывает одно событие под guard и при успехе учитывает его как ok.
func (d *Dispatcher) safe(worker string, ev Event, fn func()) {
	okRun := d.guard(worker, func() {
		if d.beforeHandle != nil {
			d.beforeHandle(worker, ev)
		}
		fn()
	})
	if okRun {
		d.obs.WorkerEvent(worker, resultOK)
	}
}

func (d *Dispatcher) runNotify() {
	defer d.wg.Done()
	for ev := range d.notifyCh {
		d.safe(WorkerNotify, ev, func() {
			d.log.Info("notification sent",
				"user_id", ev.UserID,
				"email", ev.Email,
				"action", ev.Action,
				"request_id", ev.RequestID)
		})
	}
}

func (d *Dispatcher) runErrors() {
	defer d.wg.Done()
	for ev := range d.errorsCh {
		d.safe(WorkerErrors, ev, func() {
			d.errMu.Lock()
			d.errCount[ev.Code]++
			d.errMu.Unlock()

			// Предупреждение только для 4xx. 5xx, паники и сбои S3
			// (у них нет HTTP-статуса, code 0) пишутся как ошибки.
			level := slog.LevelError
			if ev.Code >= 400 && ev.Code < 500 {
				level = slog.LevelWarn
			}
			d.log.Log(context.Background(), level, "error event",
				"code", ev.Code,
				"action", ev.Action,
				"error", ev.Err,
				"request_id", ev.RequestID)
		})
	}
}

// runAudit это горутина журнала операций. Счётчик worker_events_total{result="ok"}
// значит, что событие обработано без паники; неудачная запись в S3 видна в
// s3_operations_total{op="put_audit",result="error"} и в журнале.
// Одна постоянная горутина с очередью,
// а не новая на каждый запрос: поток к S3 ограничен, а обработчик не ждёт
// записи и сразу отвечает клиенту.
func (d *Dispatcher) runAudit() {
	defer d.wg.Done()
	if d.cfg.AuditMode == AuditModeBatch {
		d.runAuditBatch()
		return
	}
	// Режим object: на каждое событие POST, PUT или DELETE отдельный JSON-объект.
	for ev := range d.auditCh {
		d.safe(WorkerAudit, ev, func() {
			d.logAudit(ev)
			d.storeEvent(ev)
		})
	}
}

func (d *Dispatcher) logAudit(ev Event) {
	d.log.Info("audit", "action", ev.Action, "user_id", ev.UserID, "request_id", ev.RequestID)
}

// putCtx возвращает контекст одной записи в S3. После Shutdown он
// наследует срок завершения, чтобы дочитывание очереди не тянулось дольше.
func (d *Dispatcher) putCtx() (context.Context, context.CancelFunc) {
	parent := context.Background()
	d.mu.RLock()
	if d.stopCtx != nil {
		parent = d.stopCtx
	}
	d.mu.RUnlock()
	return context.WithTimeout(parent, auditPutTimeout)
}

// storeEvent пишет одно событие. Неудачная запись попадает в журнал, событие
// отбрасывается: повторы уже сделал приёмник.
func (d *Dispatcher) storeEvent(ev Event) {
	if d.sink == nil {
		d.log.Info("audit object skipped", "action", ev.Action, "user_id", ev.UserID)
		return
	}
	ctx, cancel := d.putCtx()
	defer cancel()
	key, err := d.sink.PutAuditEvent(ctx, ev)
	if err != nil {
		d.log.Error("audit object lost", "action", ev.Action, "user_id", ev.UserID, "error", err)
		return
	}
	d.log.Info("audit object stored", "action", ev.Action, "user_id", ev.UserID, "key", key)
}

// runAuditBatch копит события и отправляет пачку, когда набралось BatchSize
// событий или прошёл FlushInterval. При остановке уходит остаток.
func (d *Dispatcher) runAuditBatch() {
	ticker := time.NewTicker(d.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]Event, 0, d.cfg.BatchSize)
	for {
		select {
		case ev, ok := <-d.auditCh:
			if !ok {
				d.flush(batch)
				return
			}
			d.safe(WorkerAudit, ev, func() {
				d.logAudit(ev)
				batch = append(batch, ev)
			})
			if len(batch) >= d.cfg.BatchSize {
				d.flush(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			d.flush(batch)
			batch = batch[:0]
		}
	}
}

// flush отправляет пачку в приёмник. Неудачная пачка пишется в журнал и отбрасывается.
func (d *Dispatcher) flush(batch []Event) {
	if len(batch) == 0 {
		return
	}
	if d.sink == nil {
		d.log.Info("audit batch skipped", "events", len(batch))
		return
	}
	lines := make([][]byte, 0, len(batch))
	for _, ev := range batch {
		line, err := json.Marshal(ev)
		if err != nil {
			d.log.Error("audit event not encoded", "action", ev.Action, "error", err)
			continue
		}
		lines = append(lines, line)
	}
	ctx, cancel := d.putCtx()
	defer cancel()
	var (
		key string
		err error
	)
	ran := d.guard(WorkerAudit, func() {
		key, err = d.sink.PutAuditBatch(ctx, lines)
	})
	switch {
	case !ran:
		d.log.Error("audit batch lost", "events", len(batch), "error", "sink panicked")
	case err != nil:
		d.log.Error("audit batch lost", "events", len(batch), "error", err)
	default:
		d.log.Info("audit batch stored", "events", len(batch), "key", key)
	}
}
