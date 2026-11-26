package services

import "context"

// ObjectStore is the object storage the integration service writes to.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	Put(ctx context.Context, key string, body []byte, contentType string) error
}
