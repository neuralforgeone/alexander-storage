// Package handler provides HTTP handlers for Alexander Storage API.
package handler

import (
	"net/http"
	"strings"

	"github.com/rs/zerolog"

	"github.com/prn-tf/alexander-storage/internal/auth"
	"github.com/prn-tf/alexander-storage/internal/metrics"
	"github.com/prn-tf/alexander-storage/internal/middleware"
)

// Router handles HTTP routing for the S3-compatible API and web console.
type Router struct {
	bucketHandler     *BucketHandler
	objectHandler     *ObjectHandler
	multipartHandler  *MultipartHandler
	dashboardHandler  *DashboardHandler
	dashboardHTTP     http.Handler
	healthChecker     *HealthChecker
	authMiddleware    func(http.Handler) http.Handler
	rateLimiter       *middleware.RateLimiter
	corsOrigins       []string
	tracing           *middleware.Tracing
	metricsMiddleware *middleware.MetricsMiddleware
	metrics           *metrics.Metrics
	logger            zerolog.Logger
}

// RouterConfig contains configuration for the router.
type RouterConfig struct {
	BucketHandler    *BucketHandler
	ObjectHandler    *ObjectHandler
	MultipartHandler *MultipartHandler
	DashboardHandler *DashboardHandler
	DashboardHTTP    http.Handler // pre-wrapped dashboard (CSRF etc.)
	HealthChecker    *HealthChecker
	AuthMiddleware   func(http.Handler) http.Handler
	RateLimiter      *middleware.RateLimiter
	CORSOrigins      []string // allowed browser origins; "*" = any; empty = CORS off
	Tracing          *middleware.Tracing
	Metrics          *metrics.Metrics
	Logger           zerolog.Logger
}

// NewRouter creates a new Router.
func NewRouter(config RouterConfig) *Router {
	var metricsMiddleware *middleware.MetricsMiddleware
	if config.Metrics != nil {
		metricsMiddleware = middleware.NewMetricsMiddleware(config.Metrics)
	}

	return &Router{
		bucketHandler:     config.BucketHandler,
		objectHandler:     config.ObjectHandler,
		multipartHandler:  config.MultipartHandler,
		dashboardHandler:  config.DashboardHandler,
		dashboardHTTP:     config.DashboardHTTP,
		healthChecker:     config.HealthChecker,
		authMiddleware:    config.AuthMiddleware,
		rateLimiter:       config.RateLimiter,
		corsOrigins:       config.CORSOrigins,
		tracing:           config.Tracing,
		metricsMiddleware: metricsMiddleware,
		metrics:           config.Metrics,
		logger:            config.Logger.With().Str("component", "router").Logger(),
	}
}

// Handler returns the main HTTP handler.
func (rt *Router) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health check endpoints (no auth)
	if rt.healthChecker != nil {
		mux.HandleFunc("/health", rt.healthChecker.HandleHealth)
		mux.HandleFunc("/healthz", rt.healthChecker.HandleLiveness)
		mux.HandleFunc("/readyz", rt.healthChecker.HandleReadiness)
	} else {
		mux.HandleFunc("/health", rt.handleHealth)
	}

	// Web console (session auth inside handlers; no S3 SigV4)
	if rt.dashboardHTTP != nil {
		mux.Handle("/dashboard", rt.dashboardHTTP)
		mux.Handle("/dashboard/", rt.dashboardHTTP)
	} else if rt.dashboardHandler != nil {
		h := rt.dashboardHandler.Handler()
		mux.Handle("/dashboard", h)
		mux.Handle("/dashboard/", h)
	}

	// S3 API — SigV4 auth required
	var s3 http.Handler = http.HandlerFunc(rt.handleS3Request)
	if rt.authMiddleware != nil {
		s3 = rt.authMiddleware(s3)
	}
	mux.Handle("/", s3)

	// Outer middleware chain (applies to everything including dashboard)
	// CORS wraps the mux so unauthenticated OPTIONS preflights never hit SigV4 auth.
	var handler http.Handler = middleware.CORS(rt.corsOrigins)(mux)
	if rt.rateLimiter != nil {
		handler = rt.rateLimiter.Middleware(handler)
	}
	if rt.metricsMiddleware != nil {
		handler = rt.metricsMiddleware.Middleware(handler)
	}
	if rt.tracing != nil {
		handler = rt.tracing.Middleware(handler)
	}
	return handler
}

// handleHealth handles health check requests.
func (rt *Router) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"healthy"}`))
}

// handleS3Request routes S3 API requests to appropriate handlers.
func (rt *Router) handleS3Request(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	query := r.URL.Query()

	// Root path - list all buckets
	if path == "/" {
		if r.Method == http.MethodGet {
			rt.bucketHandler.ListBuckets(w, r)
			return
		}
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
		return
	}

	// Extract bucket name and key from path
	// Path format: /{bucket} or /{bucket}/{key...}
	path = strings.TrimPrefix(path, "/")
	parts := strings.SplitN(path, "/", 2)
	bucketName := parts[0]
	var objectKey string
	if len(parts) > 1 {
		objectKey = parts[1]
	}

	// Object operations (when key is present)
	if objectKey != "" {
		rt.handleObjectRequest(w, r, bucketName, objectKey)
		return
	}

	// Bucket operations
	rt.handleBucketRequest(w, r, bucketName, query)
}

// handleBucketRequest routes bucket-level requests.
func (rt *Router) handleBucketRequest(w http.ResponseWriter, r *http.Request, bucketName string, query map[string][]string) {
	// Check for sub-resource operations
	if _, ok := query["versioning"]; ok {
		switch r.Method {
		case http.MethodGet:
			rt.bucketHandler.GetBucketVersioning(w, r)
		case http.MethodPut:
			rt.bucketHandler.PutBucketVersioning(w, r)
		default:
			writeError(w, S3Error{
				Code:           "MethodNotAllowed",
				Message:        "The specified method is not allowed against this resource.",
				HTTPStatusCode: http.StatusMethodNotAllowed,
			})
		}
		return
	}

	// PutBucketAcl (canned ACL via x-amz-acl header): PUT /{bucket}?acl
	if _, ok := query["acl"]; ok && r.Method == http.MethodPut {
		rt.bucketHandler.PutBucketACL(w, r)
		return
	}

	// Check for versions sub-resource (ListObjectVersions)
	if _, ok := query["versions"]; ok {
		if r.Method == http.MethodGet {
			rt.objectHandler.ListObjectVersions(w, r, bucketName)
			return
		}
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
		return
	}

	// Check for uploads sub-resource (ListMultipartUploads)
	if _, ok := query["uploads"]; ok {
		if r.Method == http.MethodGet {
			rt.multipartHandler.ListMultipartUploads(w, r, bucketName)
			return
		}
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
		return
	}

	// Multi-object delete: POST /{bucket}?delete=
	if _, ok := query["delete"]; ok {
		if r.Method == http.MethodPost {
			rt.objectHandler.DeleteObjects(w, r, bucketName)
			return
		}
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
		return
	}

	// Basic bucket operations
	switch r.Method {
	case http.MethodHead:
		rt.bucketHandler.HeadBucket(w, r)
	case http.MethodGet:
		rt.handleListObjects(w, r, bucketName)
	case http.MethodPut:
		rt.bucketHandler.CreateBucket(w, r)
	case http.MethodDelete:
		rt.bucketHandler.DeleteBucket(w, r)
	default:
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
	}
}

// handleObjectRequest routes object-level requests.
func (rt *Router) handleObjectRequest(w http.ResponseWriter, r *http.Request, bucketName, objectKey string) {
	query := r.URL.Query()

	// Check for multipart upload operations
	uploadID := query.Get("uploadId")
	_, hasUploads := query["uploads"]

	// InitiateMultipartUpload: POST /{bucket}/{key}?uploads
	if hasUploads && r.Method == http.MethodPost {
		rt.multipartHandler.InitiateMultipartUpload(w, r, bucketName, objectKey)
		return
	}

	// Operations that require uploadId
	if uploadID != "" {
		switch r.Method {
		case http.MethodPut:
			rt.multipartHandler.UploadPart(w, r, bucketName, objectKey)
			return
		case http.MethodPost:
			rt.multipartHandler.CompleteMultipartUpload(w, r, bucketName, objectKey)
			return
		case http.MethodDelete:
			rt.multipartHandler.AbortMultipartUpload(w, r, bucketName, objectKey)
			return
		case http.MethodGet:
			rt.multipartHandler.ListParts(w, r, bucketName, objectKey)
			return
		}
	}

	// Standard object operations
	switch r.Method {
	case http.MethodGet:
		rt.objectHandler.GetObject(w, r, bucketName, objectKey)
	case http.MethodHead:
		rt.objectHandler.HeadObject(w, r, bucketName, objectKey)
	case http.MethodPut:
		if r.Header.Get("x-amz-copy-source") != "" {
			rt.objectHandler.CopyObject(w, r, bucketName, objectKey)
			return
		}
		rt.objectHandler.PutObject(w, r, bucketName, objectKey)
	case http.MethodDelete:
		rt.objectHandler.DeleteObject(w, r, bucketName, objectKey)
	default:
		writeError(w, S3Error{
			Code:           "MethodNotAllowed",
			Message:        "The specified method is not allowed against this resource.",
			HTTPStatusCode: http.StatusMethodNotAllowed,
		})
	}
}

// handleListObjects handles ListObjects requests.
func (rt *Router) handleListObjects(w http.ResponseWriter, r *http.Request, bucketName string) {
	query := r.URL.Query()
	if query.Get("list-type") == "2" {
		rt.objectHandler.ListObjectsV2(w, r, bucketName)
		return
	}
	rt.objectHandler.ListObjects(w, r, bucketName)
}

// CreateAuthMiddleware creates an authentication middleware using the provided store.
func CreateAuthMiddleware(store auth.AccessKeyStore, config auth.Config) func(http.Handler) http.Handler {
	return auth.Middleware(store, config)
}
