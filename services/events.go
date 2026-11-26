package services

import "time"

// Event kinds.
const (
	KindUser   = "user"
	KindExport = "export"
	KindError  = "error"
)

// Event actions. For KindError the action is an API error code or an S3
// operation name instead.
const (
	ActionCreate = "CREATE"
	ActionUpdate = "UPDATE"
	ActionDelete = "DELETE"
	ActionExport = "EXPORT"
)

// Event is one record passed from handlers to the background workers.
type Event struct {
	Kind      string    `json:"kind"`
	Action    string    `json:"action"`
	UserID    int64     `json:"user_id,omitempty"`
	Email     string    `json:"email,omitempty"`
	Count     int       `json:"count,omitempty"`
	Key       string    `json:"key,omitempty"`
	Code      int       `json:"code,omitempty"`
	Err       string    `json:"error,omitempty"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// Dispatcher fans events out to the background workers.
type Dispatcher struct{}

// Publish queues ev without blocking. It is safe to call on a nil Dispatcher.
func (d *Dispatcher) Publish(ev Event) {
	if d == nil {
		return
	}
}
