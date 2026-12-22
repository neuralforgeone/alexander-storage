package handler_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/prn-tf/alexander-storage/internal/auth"
	"github.com/prn-tf/alexander-storage/internal/config"
	"github.com/prn-tf/alexander-storage/internal/domain"
	"github.com/prn-tf/alexander-storage/internal/handler"
	"github.com/prn-tf/alexander-storage/internal/lock"
	"github.com/prn-tf/alexander-storage/internal/pkg/crypto"
	"github.com/prn-tf/alexander-storage/internal/repository"
	"github.com/prn-tf/alexander-storage/internal/repository/bootstrap"
	"github.com/prn-tf/alexander-storage/internal/service"
	"github.com/prn-tf/alexander-storage/internal/storage/filesystem"
)

// newTestServer boots the real router on in-memory SQLite + temp filesystem storage.
func newTestServer(t *testing.T, corsOrigins []string) (*httptest.Server, *s3.Client) {
	t.Helper()
	res, err := bootstrap.CreateSQLite(context.Background(), config.DatabaseConfig{Path: ":memory:"}, zerolog.Nop())
	require.NoError(t, err)
	env := newTestEnv(t, res, corsOrigins)
	return env.srv, env.client
}

// testEnv is a running server plus the pieces tests need to look behind the API.
type testEnv struct {
	srv    *httptest.Server
	client *s3.Client
	blobs  *hookBlobs
	objs   *hookObjects
	store  *filesystem.Storage
}

// newTestEnv boots the real router on the given database + temp filesystem storage.
func newTestEnv(t *testing.T, res *repository.CreateRepositoriesResult, corsOrigins []string) *testEnv {
	t.Helper()
	ctx := context.Background()
	log := zerolog.Nop()
	t.Cleanup(func() { _ = res.Database.Close() })
	repos := res.Repos
	blobs := &hookBlobs{BlobRepository: repos.Blob}
	repos.Blob = blobs
	objs := &hookObjects{ObjectRepository: repos.Object}
	repos.Object = objs

	enc, err := crypto.NewEncryptor([]byte("0123456789abcdef0123456789abcdef"))
	require.NoError(t, err)
	store, err := filesystem.NewStorage(filesystem.Config{DataDir: t.TempDir(), TempDir: t.TempDir()}, log)
	require.NoError(t, err)
	locker := lock.NewMemoryLocker()

	iam := service.NewIAMService(repos.AccessKey, repos.User, enc, log)
	bucketSvc := service.NewBucketService(repos.Bucket, log)
	objSvc := service.NewObjectService(repos.Object, repos.Blob, repos.Bucket, store, locker, log)
	mpSvc := service.NewMultipartService(repos.Multipart, repos.Object, repos.Blob, repos.Bucket, store, locker, log)

	user := domain.NewUser("prntf", "prntf@example.com", "x")
	require.NoError(t, repos.User.Create(ctx, user))
	key, err := iam.CreateAccessKey(ctx, service.CreateAccessKeyInput{UserID: user.ID})
	require.NoError(t, err)

	authMW := handler.CreateAuthMiddleware(service.NewAccessKeyStoreAdapter(iam), auth.Config{
		Region: "us-east-1", Service: "s3", SkipPaths: []string{"/health"},
		BucketACLChecker: service.NewBucketACLAdapter(bucketSvc),
	})
	rt := handler.NewRouter(handler.RouterConfig{
		BucketHandler:    handler.NewBucketHandler(bucketSvc, log),
		ObjectHandler:    handler.NewObjectHandler(objSvc, log),
		MultipartHandler: handler.NewMultipartHandler(mpSvc, log),
		AuthMiddleware:   authMW,
		CORSOrigins:      corsOrigins,
		Logger:           log,
	})
	srv := httptest.NewServer(rt.Handler())
	t.Cleanup(srv.Close)

	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(srv.URL),
		Region:       "us-east-1",
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretKey, ""),
	})
	return &testEnv{srv: srv, client: client, blobs: blobs, objs: objs, store: store}
}

// reply is a response with the body already read and closed.
type reply struct {
	StatusCode int
	Header     http.Header
}

func httpDo(t *testing.T, method, url string, body []byte, hdr map[string]string) (reply, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	require.NoError(t, err)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header}, b
}

func TestPrntfFlow(t *testing.T) {
	srv, client := newTestServer(t, []string{"https://prn.tf"})
	ctx := context.Background()
	pre := s3.NewPresignClient(client)

	// Private bucket for files, public-read bucket (via x-amz-acl) for embeddable media.
	_, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("files")})
	require.NoError(t, err)
	_, err = client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("media"), ACL: types.BucketCannedACLPublicRead})
	require.NoError(t, err)

	t.Run("presigned multipart upload in 3 parts", func(t *testing.T) {
		const partSize = 5 << 20
		data := make([]byte, 3*partSize)
		for i := range data {
			data[i] = byte(i * 7)
		}
		mp, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("files"), Key: aws.String("v/clip.bin")})
		require.NoError(t, err)

		var parts []types.CompletedPart
		for i := 0; i < 3; i++ {
			n := int32(i + 1)
			ps, err := pre.PresignUploadPart(ctx, &s3.UploadPartInput{
				Bucket: aws.String("files"), Key: aws.String("v/clip.bin"), UploadId: mp.UploadId, PartNumber: aws.Int32(n),
			})
			require.NoError(t, err)
			resp, body := httpDo(t, http.MethodPut, ps.URL, data[i*partSize:(i+1)*partSize], nil)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			etag := resp.Header.Get("ETag")
			require.NotEmpty(t, etag)
			parts = append(parts, types.CompletedPart{ETag: aws.String(etag), PartNumber: aws.Int32(n)})
		}
		_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
			Bucket: aws.String("files"), Key: aws.String("v/clip.bin"), UploadId: mp.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
		})
		require.NoError(t, err)

		// Presigned GET with response-content-* overrides.
		g, err := pre.PresignGetObject(ctx, &s3.GetObjectInput{
			Bucket: aws.String("files"), Key: aws.String("v/clip.bin"),
			ResponseContentDisposition: aws.String(`attachment; filename="clip.bin"`),
			ResponseContentType:        aws.String("video/mp4"),
			ResponseCacheControl:       aws.String("private, max-age=60"),
		})
		require.NoError(t, err)
		resp, body := httpDo(t, http.MethodGet, g.URL, nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, `attachment; filename="clip.bin"`, resp.Header.Get("Content-Disposition"))
		require.Equal(t, "video/mp4", resp.Header.Get("Content-Type"))
		require.Equal(t, "private, max-age=60", resp.Header.Get("Cache-Control"))
		require.True(t, bytes.Equal(data, body))

		// Anonymous GET on a private bucket is denied.
		resp, _ = httpDo(t, http.MethodGet, srv.URL+"/files/v/clip.bin", nil, nil)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("public-read anonymous GET", func(t *testing.T) {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String("media"), Key: aws.String("i/a.png"), Body: bytes.NewReader([]byte("png!")), ContentType: aws.String("image/png"),
		})
		require.NoError(t, err)
		resp, body := httpDo(t, http.MethodGet, srv.URL+"/media/i/a.png", nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "png!", string(body))
		require.Equal(t, "image/png", resp.Header.Get("Content-Type"))
		resp, _ = httpDo(t, http.MethodHead, srv.URL+"/media/i/a.png", nil, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)

		// AWS behaviour: response-* overrides are rejected when anonymous.
		resp, _ = httpDo(t, http.MethodGet, srv.URL+"/media/i/a.png?response-content-disposition=attachment", nil, nil)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)

		// Anonymous writes stay denied on public-read.
		resp, _ = httpDo(t, http.MethodPut, srv.URL+"/media/i/b.png", []byte("x"), nil)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	})

	t.Run("delete object", func(t *testing.T) {
		_, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("media"), Key: aws.String("i/a.png")})
		require.NoError(t, err)
		resp, _ := httpDo(t, http.MethodGet, srv.URL+"/media/i/a.png", nil, nil)
		require.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("CORS preflight", func(t *testing.T) {
		hdr := map[string]string{
			"Origin":                         "https://prn.tf",
			"Access-Control-Request-Method":  "PUT",
			"Access-Control-Request-Headers": "content-type",
		}
		resp, _ := httpDo(t, http.MethodOptions, srv.URL+"/files/v/x?partNumber=1&uploadId=u", nil, hdr)
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		require.Equal(t, "https://prn.tf", resp.Header.Get("Access-Control-Allow-Origin"))
		require.Contains(t, resp.Header.Get("Access-Control-Allow-Methods"), "PUT")
		require.Equal(t, "content-type", resp.Header.Get("Access-Control-Allow-Headers"))

		// ETag is exposed on real responses; unknown origins get no CORS headers.
		resp, _ = httpDo(t, http.MethodGet, srv.URL+"/media/none", nil, map[string]string{"Origin": "https://prn.tf"})
		require.Contains(t, resp.Header.Get("Access-Control-Expose-Headers"), "ETag")
		hdr["Origin"] = "https://evil.example"
		resp, _ = httpDo(t, http.MethodOptions, srv.URL+"/files/v/x", nil, hdr)
		require.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"))
	})
}
