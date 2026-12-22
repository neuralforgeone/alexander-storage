package service

import (
	"context"
	"fmt"
	"io"

	"github.com/prn-tf/alexander-storage/internal/repository"
	"github.com/prn-tf/alexander-storage/internal/storage"
)

// storeBlob writes content and takes one reference to it, returning its hash.
//
// Store skips writing content that is already on disk, but until the reference is
// taken GC may still remove an old unreferenced copy. The reference rules that out
// from then on, so checking the content once afterwards is enough.
func storeBlob(ctx context.Context, backend storage.Backend, blobs repository.BlobRepository, body io.Reader, size int64) (string, error) {
	contentHash, err := backend.Store(ctx, body, size)
	if err != nil {
		return "", fmt.Errorf("failed to store content: %w", err)
	}
	if _, err := blobs.UpsertWithRefIncrement(ctx, contentHash, size, backend.GetPath(contentHash)); err != nil {
		return "", fmt.Errorf("failed to upsert blob %s: %w", contentHash, err)
	}
	exists, err := backend.Exists(ctx, contentHash)
	if err == nil && !exists {
		err = storage.ErrBlobNotFound
	}
	if err != nil {
		_, _ = blobs.DecrementRef(ctx, contentHash)
		return "", fmt.Errorf("stored blob %s is not readable: %w", contentHash, err)
	}
	return contentHash, nil
}
