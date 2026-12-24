package kustomize

import "context"

// HoldSchemaGate takes the schema gate as another build would and returns the function
// that frees it, so tests can make a caller wait for admission.
func HoldSchemaGate(ctx context.Context) (func(), error) {
	return enterSchemaGate(ctx, schemaReaders)
}
