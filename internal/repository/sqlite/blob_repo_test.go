package sqlite

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBlobRepository_UpsertAndGet(t *testing.T) {
	t.Parallel()

	db := setupTestDB(t)
	repo := NewBlobRepository(db)
	ctx := context.Background()

	hash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	path := "/data/ab/cd/abcdef"

	isNew, err := repo.UpsertWithRefIncrement(ctx, hash, 1024, path)
	require.NoError(t, err)
	require.True(t, isNew)

	got, err := repo.GetByHash(ctx, hash)
	require.NoError(t, err)
	require.Equal(t, int64(1024), got.Size)
	require.Equal(t, int32(1), got.RefCount)
}

// Identical content uploaded in parallel must count every reference.
func TestBlobRepository_ConcurrentUpsertsCountEveryReference(t *testing.T) {
	t.Parallel()

	repo := NewBlobRepository(setupTestDB(t))
	ctx := context.Background()
	hash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"

	const n = 50
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			_, err := repo.UpsertWithRefIncrement(ctx, hash, 1, "/x")
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	refs, err := repo.GetRefCount(ctx, hash)
	require.NoError(t, err)
	require.EqualValues(t, n, refs)
}
