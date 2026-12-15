# Using Alexander with prntf (browser uploads, presigned URLs)

Alexander speaks SigV4 with path-style addressing. Use `aws-sdk-go-v2` or `minio-go` with path-style enabled.

## 1. Buckets

```bash
# private bucket for files and videos (presigned access only)
aws --endpoint-url https://s3.example.com s3api create-bucket --bucket prntf-files

# public-read bucket for embeddable images (anonymous GET/HEAD)
aws --endpoint-url https://s3.example.com s3api create-bucket --bucket prntf-media --acl public-read
# or later: aws s3api put-bucket-acl --bucket prntf-media --acl public-read
```

Only canned ACLs (`private`, `public-read`, `public-read-write`) are supported; there is no `GET ?acl`. Anonymous requests on `public-read` buckets may only read. Do not use `public-read-write`.

## 2. CORS (server-wide)

Browsers need CORS for presigned `PUT`. It is configured per server, not per bucket (no `?cors` API):

```yaml
cors:
  allowed_origins: ["https://prn.tf"]   # "*" allows any origin; empty disables CORS
```

or `ALEXANDER_CORS_ALLOWED_ORIGINS=https://prn.tf,https://www.prn.tf`.

For allowed origins, `OPTIONS` preflights are answered without authentication and responses carry `Access-Control-Allow-Origin` and expose `ETag` (needed to complete multipart uploads). If a reverse proxy sits in front, do not add its own CORS headers.

## 3. Presigned multipart upload

`CreateMultipartUpload` (server side) -> presigned `UploadPart` URLs (browser `PUT`, read the `ETag` response header) -> `CompleteMultipartUpload` (or `AbortMultipartUpload`). Every part except the last must be at least 5 MiB.

## 4. Presigned GET

`response-content-type`, `response-content-disposition`, `response-cache-control`, `response-expires`, `response-content-language` and `response-content-encoding` are honored on `GET`/`HEAD`. As on AWS, they are rejected with `400 InvalidRequest` on anonymous requests, so use them only with presigned/signed requests.

## 5. Usage and quota

Alexander has no usage API. Quota stays in prntf; for disk usage monitor the host (`df`, node_exporter) or sum object sizes with `ListObjectsV2`.
