package sqlite

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/prn-tf/alexander-storage/internal/domain"
)

func newFileDB(t *testing.T, maxConns int) *DB {
	t.Helper()
	ctx := context.Background()
	cfg := DefaultConfig(filepath.Join(t.TempDir(), "test.db"))
	cfg.MaxOpenConns = maxConns
	cfg.MaxIdleConns = maxConns
	cfg.BusyTimeout = 7000
	db, err := NewDB(ctx, cfg, zerolog.Nop())
	require.NoError(t, err)
	require.NoError(t, db.Migrate(ctx))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// The driver (modernc.org/sqlite) only honours _pragma=..., so assert the
// pragmas really took effect on every pooled connection.
func TestNewDB_AppliesPragmas(t *testing.T) {
	db := newFileDB(t, 4)
	ctx := context.Background()

	// Hold several connections at once so each one is checked.
	var conns []interface{ Close() error }
	for i := 0; i < 4; i++ {
		c, err := db.DB().Conn(ctx)
		require.NoError(t, err)
		conns = append(conns, c)

		var mode string
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode))
		require.Equal(t, "wal", mode)

		var timeout int
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout))
		require.Equal(t, 7000, timeout)
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func TestNewDB_ConcurrentWritesNoBusy(t *testing.T) {
	db := newFileDB(t, 8)
	repo := NewBucketRepository(db)
	ctx := context.Background()

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- repo.Create(ctx, domain.NewBucket(1, fmt.Sprintf("bucket-%02d", i)))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}
