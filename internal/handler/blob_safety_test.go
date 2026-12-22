package handler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/prn-tf/alexander-storage/internal/config"
	"github.com/prn-tf/alexander-storage/internal/domain"
	"github.com/prn-tf/alexander-storage/internal/lock"
	"github.com/prn-tf/alexander-storage/internal/repository"
	"github.com/prn-tf/alexander-storage/internal/repository/bootstrap"
	"github.com/prn-tf/alexander-storage/internal/service"
)

// hookBlobs runs a callback once at the points where GC and uploads can interleave.
type hookBlobs struct {
	repository.BlobRepository
	afterList, beforeUpsert func()
}

func (h *hookBlobs) ListOrphans(ctx context.Context, grace time.Duration, limit int) ([]*domain.Blob, error) {
	blobs, err := h.BlobRepository.ListOrphans(ctx, grace, limit)
	if f := h.afterList; f != nil {
		h.afterList = nil
		f()
	}
	return blobs, err
}

func (h *hookBlobs) UpsertWithRefIncrement(ctx context.Context, hash string, size int64, path string) (bool, error) {
	if f := h.beforeUpsert; f != nil {
		h.beforeUpsert = nil
		f()
	}
	return h.BlobRepository.UpsertWithRefIncrement(ctx, hash, size, path)
}

// hookObjects pauses requests between reading an object and changing it.
type hookObjects struct {
	repository.ObjectRepository
	afterGet func()
}

func (h *hookObjects) GetByKey(ctx context.Context, bucketID int64, key string) (*domain.Object, error) {
	obj, err := h.ObjectRepository.GetByKey(ctx, bucketID, key)
	if h.afterGet != nil {
		h.afterGet()
	}
	return obj, err
}

func (h *hookObjects) DeleteLatest(ctx context.Context, bucketID int64, key string) (*string, error) {
	if h.afterGet != nil {
		h.afterGet()
	}
	return h.ObjectRepository.DeleteLatest(ctx, bucketID, key)
}

// inParallel runs f twice so that both runs have reached the object before one goes on.
func (e *testEnv) inParallel(f func(i int)) {
	var readers, done sync.WaitGroup
	var reads atomic.Int32
	readers.Add(2)
	e.objs.afterGet = func() {
		if reads.Add(1) <= 2 {
			readers.Done()
			readers.Wait()
		}
	}
	for i := range 2 {
		done.Go(func() { f(i) })
	}
	done.Wait()
	e.objs.afterGet = nil
}

// forEachDB runs the test on SQLite and, when ALEXANDER_TEST_POSTGRES_DSN is set, on
// a throwaway PostgreSQL database.
func forEachDB(t *testing.T, test func(t *testing.T, env *testEnv)) {
	t.Run("sqlite", func(t *testing.T) {
		res, err := bootstrap.CreateSQLite(context.Background(), config.DatabaseConfig{Path: ":memory:"}, zerolog.Nop())
		require.NoError(t, err)
		test(t, newTestEnv(t, res, nil))
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("ALEXANDER_TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("ALEXANDER_TEST_POSTGRES_DSN is not set")
		}
		test(t, newTestEnv(t, newPostgres(t, dsn), nil))
	})
}

func newPostgres(t *testing.T, dsn string) *repository.CreateRepositoriesResult {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	name := fmt.Sprintf("alexander_test_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})

	c := admin.Config()
	res, err := bootstrap.CreatePostgres(ctx, config.DatabaseConfig{
		Host: c.Host, Port: int(c.Port), User: c.User, Password: c.Password, Database: name,
		SSLMode: "disable", MaxOpenConns: 10,
	}, zerolog.Nop())
	require.NoError(t, err)

	target := c.Copy()
	target.Database = name
	conn, err := pgx.ConnectConfig(ctx, target)
	require.NoError(t, err)
	defer conn.Close(ctx)
	files, err := filepath.Glob("../../migrations/postgres/*.up.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		sql, err := os.ReadFile(f)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, string(sql))
		require.NoError(t, err, f)
	}
	return res
}

func (e *testEnv) bucket(t *testing.T, name string) {
	t.Helper()
	_, err := e.client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(name)})
	require.NoError(t, err)
}

func (e *testEnv) put(bucket, key, body string) error {
	_, err := e.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader([]byte(body)),
	})
	return err
}

func (e *testEnv) putIfAbsent(bucket, key, body string) error {
	_, err := e.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader([]byte(body)), IfNoneMatch: aws.String("*"),
	})
	return err
}

func (e *testEnv) delete(t *testing.T, bucket, key string) {
	t.Helper()
	_, err := e.client.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
}

func (e *testEnv) requireContent(t *testing.T, bucket, key, want string) {
	t.Helper()
	out, err := e.client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	defer out.Body.Close()
	got, err := io.ReadAll(out.Body)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}

// startMultipart uploads the parts in order and returns the pending completion.
func (e *testEnv) startMultipart(t *testing.T, client *s3.Client, bucket, key string, parts ...string) *s3.CompleteMultipartUploadInput {
	t.Helper()
	ctx := context.Background()
	mp, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	require.NoError(t, err)
	done := &types.CompletedMultipartUpload{}
	for i, body := range parts {
		n := aws.Int32(int32(i + 1))
		out, err := client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: aws.String(bucket), Key: aws.String(key), UploadId: mp.UploadId, PartNumber: n, Body: bytes.NewReader([]byte(body)),
		})
		require.NoError(t, err)
		done.Parts = append(done.Parts, types.CompletedPart{ETag: out.ETag, PartNumber: n})
	}
	return &s3.CompleteMultipartUploadInput{Bucket: aws.String(bucket), Key: aws.String(key), UploadId: mp.UploadId, MultipartUpload: done}
}

// gc runs one collection in which every unreferenced blob is past its grace period.
func (e *testEnv) gc() service.GCResult {
	return service.NewGarbageCollector(e.blobs, e.store, lock.NewNoOpLocker(), nil, zerolog.Nop(), service.GCConfig{
		Interval: time.Hour, GracePeriod: -time.Minute, BatchSize: 1000,
	}).RunOnce(context.Background())
}

func (e *testEnv) filesOnDisk(t *testing.T) int {
	t.Helper()
	n := 0
	require.NoError(t, filepath.WalkDir(e.store.GetDataDir(), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return err
	}))
	return n
}

func requireS3Error(t *testing.T, err error, code string) {
	t.Helper()
	var apiErr interface {
		error
		ErrorCode() string
	}
	require.Error(t, err)
	require.True(t, errors.As(err, &apiErr), "%v", err)
	require.Equal(t, code, apiErr.ErrorCode())
}

// Over HTTPS an SDK client built from config.LoadDefaultConfig sends parts
// aws-chunked with a trailing checksum.
func TestUploadPart_DecodesAWSChunkedBody(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		tls := httptest.NewTLSServer(env.srv.Config.Handler)
		t.Cleanup(tls.Close)
		client := s3.New(env.client.Options(), func(o *s3.Options) {
			o.BaseEndpoint = aws.String(tls.URL)
			o.HTTPClient = tls.Client()
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenSupported
		})
		env.bucket(t, "files")

		_, err := client.CompleteMultipartUpload(context.Background(),
			env.startMultipart(t, client, "files", "a.bin", "first part|", "second part"))
		require.NoError(t, err)
		env.requireContent(t, "files", "a.bin", "first part|second part")
	})
}

func TestGC_KeepsBlobReusedAfterListing(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "old", "same bytes"))
		env.delete(t, "files", "old")

		var putErr error
		env.blobs.afterList = func() { putErr = env.put("files", "new", "same bytes") }
		res := env.gc()

		require.NoError(t, putErr)
		require.Zero(t, res.Errors)
		env.requireContent(t, "files", "new", "same bytes")
	})
}

// The upload has already skipped writing the file as a duplicate when GC removes it.
func TestGC_BlobRemovedWhileUploadHoldsNoReference(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "old", "same bytes"))
		env.delete(t, "files", "old")

		env.blobs.beforeUpsert = func() { env.gc() }
		require.NoError(t, env.put("files", "new", "same bytes")) // the SDK retries the 500
		env.requireContent(t, "files", "new", "same bytes")
	})
}

func TestGC_FreesDeletedAndOverwrittenObjects(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "deleted", "one"))
		env.delete(t, "files", "deleted")
		require.NoError(t, env.put("files", "kept", "two"))
		require.NoError(t, env.put("files", "kept", "three"))

		res := env.gc()
		require.Zero(t, res.Errors)
		require.Equal(t, 1, env.filesOnDisk(t))
		env.requireContent(t, "files", "kept", "three")
	})
}

func TestGC_KeepsContentSharedWithConcurrentlyDeletedObject(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "kept", "same bytes"))
		require.NoError(t, env.put("files", "deleted", "same bytes"))

		env.inParallel(func(int) { env.delete(t, "files", "deleted") })

		env.gc()
		env.requireContent(t, "files", "kept", "same bytes")
	})
}

func TestGC_KeepsContentSharedWithConcurrentlyOverwrittenObject(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "kept", "same bytes"))
		require.NoError(t, env.put("files", "busy", "same bytes"))

		var errs [2]error
		env.inParallel(func(i int) { errs[i] = env.put("files", "busy", fmt.Sprint("writer ", i)) })
		require.NoError(t, errors.Join(errs[:]...))

		env.gc()
		env.requireContent(t, "files", "kept", "same bytes")
		require.Equal(t, 2, env.filesOnDisk(t))
	})
}

func TestGC_KeepsContentSharedWithObjectOverwrittenDuringDelete(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "kept", "same bytes"))
		require.NoError(t, env.put("files", "busy", "same bytes"))

		env.objs.afterGet = func() {
			env.objs.afterGet = nil
			require.NoError(t, env.put("files", "busy", "new bytes"))
		}
		env.delete(t, "files", "busy")

		env.gc()
		env.requireContent(t, "files", "kept", "same bytes")
	})
}

func TestGC_KeepsContentSharedWithVersionDeletedTwice(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		ctx := context.Background()
		env.bucket(t, "files")
		_, err := env.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
			Bucket:                  aws.String("files"),
			VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
		})
		require.NoError(t, err)
		require.NoError(t, env.put("files", "kept", "same bytes"))
		v1, err := env.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("files"), Key: aws.String("doc"), Body: bytes.NewReader([]byte("same bytes")),
		})
		require.NoError(t, err)

		for range 2 {
			_, err := env.client.DeleteObject(ctx, &s3.DeleteObjectInput{
				Bucket: aws.String("files"), Key: aws.String("doc"), VersionId: v1.VersionId,
			})
			require.NoError(t, err)
		}

		env.gc()
		env.requireContent(t, "files", "kept", "same bytes")
	})
}

func TestGC_KeepsOldVersionsOfSuspendedBucket(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		ctx := context.Background()
		versioning := func(status types.BucketVersioningStatus) {
			_, err := env.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
				Bucket: aws.String("files"), VersioningConfiguration: &types.VersioningConfiguration{Status: status},
			})
			require.NoError(t, err)
		}
		env.bucket(t, "files")
		versioning(types.BucketVersioningStatusEnabled)
		v1, err := env.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("files"), Key: aws.String("doc"), Body: bytes.NewReader([]byte("version one")),
		})
		require.NoError(t, err)
		versioning(types.BucketVersioningStatusSuspended)
		require.NoError(t, env.put("files", "doc", "version two"))

		env.gc()
		out, err := env.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("files"), Key: aws.String("doc"), VersionId: v1.VersionId})
		require.NoError(t, err)
		defer out.Body.Close()
		got, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.Equal(t, "version one", string(got))
	})
}

func TestCompleteMultipartUpload_FreesParts(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		ctx := context.Background()
		env.bucket(t, "files")
		_, err := env.client.CompleteMultipartUpload(ctx, env.startMultipart(t, env.client, "files", "two", "first|", "second"))
		require.NoError(t, err)
		// A single part is the same blob as the finished object.
		_, err = env.client.CompleteMultipartUpload(ctx, env.startMultipart(t, env.client, "files", "one", "only part"))
		require.NoError(t, err)

		res := env.gc()
		require.Zero(t, res.Errors)
		require.Equal(t, 2, env.filesOnDisk(t))
		env.requireContent(t, "files", "two", "first|second")
		env.requireContent(t, "files", "one", "only part")
	})
}

func TestAbortMultipartUpload_FreesParts(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "shared", "same"))
		in := env.startMultipart(t, env.client, "files", "mp", "same", "same", "other")
		_, err := env.client.AbortMultipartUpload(context.Background(), &s3.AbortMultipartUploadInput{
			Bucket: in.Bucket, Key: in.Key, UploadId: in.UploadId,
		})
		require.NoError(t, err)

		res := env.gc()
		require.Zero(t, res.Errors)
		require.Equal(t, 1, env.filesOnDisk(t))
		env.requireContent(t, "files", "shared", "same")
	})
}

// Clients retry a slow completion while the first one still runs.
func TestCompleteMultipartUpload_ConcurrentRetriesKeepObject(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "shared", "only part"))
		in := env.startMultipart(t, env.client, "files", "mp", "only part")

		var wg sync.WaitGroup
		var succeeded atomic.Int32
		for range 8 {
			wg.Go(func() {
				if _, err := env.client.CompleteMultipartUpload(context.Background(), in); err == nil {
					succeeded.Add(1)
				}
			})
		}
		wg.Wait()
		require.Positive(t, succeeded.Load())

		env.gc()
		env.requireContent(t, "files", "mp", "only part")
		env.delete(t, "files", "mp")
		env.gc()
		env.requireContent(t, "files", "shared", "only part")
	})
}

func TestIfNoneMatch_PutObject(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.putIfAbsent("files", "lock", "first"))
		requireS3Error(t, env.putIfAbsent("files", "lock", "second"), "PreconditionFailed")
		env.requireContent(t, "files", "lock", "first")

		// The refused body is not kept.
		env.gc()
		require.Equal(t, 1, env.filesOnDisk(t))

		env.delete(t, "files", "lock")
		require.NoError(t, env.putIfAbsent("files", "lock", "third"))
		env.requireContent(t, "files", "lock", "third")

		_, err := env.client.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String("files"), Key: aws.String("lock"), Body: bytes.NewReader([]byte("x")), IfNoneMatch: aws.String(`"etag"`),
		})
		requireS3Error(t, err, "NotImplemented")
		env.requireContent(t, "files", "lock", "third")
	})
}

func TestIfNoneMatch_VersionedBucketDeleteMarker(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		_, err := env.client.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{
			Bucket:                  aws.String("files"),
			VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
		})
		require.NoError(t, err)
		require.NoError(t, env.putIfAbsent("files", "lock", "first"))
		requireS3Error(t, env.putIfAbsent("files", "lock", "second"), "PreconditionFailed")
		env.delete(t, "files", "lock")
		require.NoError(t, env.putIfAbsent("files", "lock", "third"))
		env.requireContent(t, "files", "lock", "third")
	})
}

func TestIfNoneMatch_OneConcurrentWriterWins(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "lock", "earlier holder"))
		env.delete(t, "files", "lock")

		var wg sync.WaitGroup
		var succeeded atomic.Int32
		for i := range 16 {
			wg.Go(func() {
				if err := env.putIfAbsent("files", "lock", fmt.Sprint("writer ", i)); err == nil {
					succeeded.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, succeeded.Load())
	})
}

func TestIfNoneMatch_CompleteMultipartUpload(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		env.bucket(t, "files")
		in := env.startMultipart(t, env.client, "files", "mp", "part")
		in.IfNoneMatch = aws.String("*")
		require.NoError(t, env.put("files", "mp", "already here"))

		_, err := env.client.CompleteMultipartUpload(context.Background(), in)
		requireS3Error(t, err, "PreconditionFailed")
		env.requireContent(t, "files", "mp", "already here")
	})
}

func TestCopyObject_OverwritesInVersionedBucket(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		ctx := context.Background()
		env.bucket(t, "files")
		_, err := env.client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{
			Bucket:                  aws.String("files"),
			VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
		})
		require.NoError(t, err)
		require.NoError(t, env.put("files", "src", "source"))
		require.NoError(t, env.put("files", "dst", "old"))

		_, err = env.client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket: aws.String("files"), Key: aws.String("dst"), CopySource: aws.String("files/src"),
		})
		require.NoError(t, err)
		env.requireContent(t, "files", "dst", "source")
	})
}

func TestIfNoneMatch_CopyObject(t *testing.T) {
	forEachDB(t, func(t *testing.T, env *testEnv) {
		ctx := context.Background()
		env.bucket(t, "files")
		require.NoError(t, env.put("files", "src", "source"))
		require.NoError(t, env.put("files", "dst", "already here"))
		in := &s3.CopyObjectInput{
			Bucket: aws.String("files"), Key: aws.String("dst"), CopySource: aws.String("files/src"), IfNoneMatch: aws.String("*"),
		}

		_, err := env.client.CopyObject(ctx, in)
		requireS3Error(t, err, "PreconditionFailed")
		env.requireContent(t, "files", "dst", "already here")

		env.delete(t, "files", "dst")
		_, err = env.client.CopyObject(ctx, in)
		require.NoError(t, err)

		// The refused copy left no reference behind and the accepted one holds its own.
		env.delete(t, "files", "src")
		env.gc()
		env.requireContent(t, "files", "dst", "source")
		env.delete(t, "files", "dst")
		env.gc()
		require.Zero(t, env.filesOnDisk(t))
	})
}
