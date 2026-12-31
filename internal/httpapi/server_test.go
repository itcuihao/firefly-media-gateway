package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"firefly-media-gateway/internal/media"
	"firefly-media-gateway/internal/provider"
)

type mockRepository struct {
	asset media.Asset
}

func (r *mockRepository) Create(ctx context.Context, input media.CreateAssetInput) (media.Asset, error) {
	return r.asset, nil
}
func (r *mockRepository) GetByID(ctx context.Context, id string) (media.Asset, error) {
	return r.asset, nil
}
func (r *mockRepository) GetActiveBySHA256(ctx context.Context, sha256 string) (media.Asset, error) {
	return r.asset, nil
}
func (r *mockRepository) CountActiveBySHA256(ctx context.Context, sha256 string) (int, error) {
	return 1, nil
}
func (r *mockRepository) MarkDeleted(ctx context.Context, id string) (media.Asset, error) {
	return r.asset, nil
}
func (r *mockRepository) List(ctx context.Context, filter media.ListFilter) ([]media.Asset, error) {
	return []media.Asset{r.asset}, nil
}
func (r *mockRepository) Count(ctx context.Context, filter media.ListFilter) (int, error) {
	return 1, nil
}
func (r *mockRepository) GetStats(ctx context.Context, filter media.ListFilter) (media.MediaStats, error) {
	return media.MediaStats{
		TotalCount: 1,
		TotalBytes: r.asset.SizeBytes,
		Images: media.MediaTypeStats{
			Count:   1,
			Bytes:   r.asset.SizeBytes,
			Percent: 100,
		},
	}, nil
}
func (r *mockRepository) GetDistinctProjects(ctx context.Context, onlyPublic bool, privateRules []string, allowedProjects []string) ([]string, error) {
	return nil, nil
}
func (r *mockRepository) GetDistinctUsages(ctx context.Context, onlyPublic bool, privateRules []string) ([]string, error) {
	return nil, nil
}
func (r *mockRepository) SaveChunks(ctx context.Context, assetID string, chunks []media.Chunk) error {
	return nil
}
func (r *mockRepository) GetChunks(ctx context.Context, assetID string) ([]media.Chunk, error) {
	return nil, nil
}
func (r *mockRepository) DeleteChunks(ctx context.Context, assetID string) error {
	return nil
}
func (r *mockRepository) CreateAssetWithChunks(ctx context.Context, input media.CreateAssetInput, chunks []media.Chunk) (media.Asset, error) {
	return r.Create(ctx, input)
}
func (r *mockRepository) DeleteAssetWithChunks(ctx context.Context, id string) (media.Asset, error) {
	return r.MarkDeleted(ctx, id)
}

type mockProvider struct {
	url string
}

func (p *mockProvider) Name() string {
	return "mock"
}
func (p *mockProvider) Upload(ctx context.Context, in provider.UploadInput) (provider.UploadResult, error) {
	return provider.UploadResult{}, nil
}
func (p *mockProvider) GetAccess(ctx context.Context, providerFileID string, bucketOrChat *string) (provider.AccessResult, error) {
	return provider.AccessResult{
		URL: p.url,
	}, nil
}
func (p *mockProvider) Delete(ctx context.Context, fileID string, bucketOrChat *string) error {
	return nil
}

func TestDynamicWebPConversion(t *testing.T) {
	// 1. Create a dummy PNG image
	img := image.NewRGBA(image.Rect(0, 0, 10, 10))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{0, 255, 0, 255}}, image.Point{}, draw.Src)

	// 2. Start a test server that serves this PNG
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, img)
	}))
	defer ts.Close()

	// 3. Clean up cache dir
	cacheDir := "data/cache"
	_ = os.RemoveAll(cacheDir)
	defer os.RemoveAll(cacheDir)

	// 4. Setup mock repository and provider
	repo := &mockRepository{
		asset: media.Asset{
			ID:        "test-img",
			Provider:  "mock",
			MIMEType:  "image/png",
			SizeBytes: 100,
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: ts.URL}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")

	logger := log.New(io.Discard, "", 0)
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)

	// 5. Test Case 1: Cold cache miss with Accept: image/webp returns original immediately (non-blocking)
	//    and warms data/cache/webp/test-img.webp asynchronously in the background.
	reqCold := httptest.NewRequest("GET", "/api/v1/media/test-img", nil)
	reqCold.Header.Set("Accept", "image/webp")
	reqCold.SetPathValue("mediaId", "test-img")

	rrCold := httptest.NewRecorder()
	srv.serveMediaBinary(rrCold, reqCold)

	if rrCold.Code != http.StatusOK {
		t.Fatalf("expected status 200 on cold miss, got %d", rrCold.Code)
	}
	if ct := rrCold.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("expected original image/png on cold miss for minimal TTFB, got %q", ct)
	}
	if cc := rrCold.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("expected cold fallback to bypass cache, got %q", cc)
	}

	// Wait for background WebP generation into data/cache/webp/
	cacheFile := filepath.Join(cacheDir, "webp", "test-img.webp")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(cacheFile); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(cacheFile); os.IsNotExist(err) {
		t.Fatalf("expected async webp cache file %q to be created, but it was not", cacheFile)
	}

	// Test Case 1b: Subsequent request with Accept: image/webp serves cached WebP
	req := httptest.NewRequest("GET", "/api/v1/media/test-img", nil)
	req.Header.Set("Accept", "image/webp")
	req.SetPathValue("mediaId", "test-img")

	rr := httptest.NewRecorder()
	srv.serveMediaBinary(rr, req)

	resp := rr.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType != "image/webp" {
		t.Errorf("expected Content-Type image/webp, got %q", contentType)
	}

	// Verify Cache-Control header
	cc := resp.Header.Get("Cache-Control")
	if !strings.Contains(cc, "immutable") {
		t.Errorf("expected Cache-Control to contain immutable, got %q", cc)
	}

	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Errorf("expected ETag header to be set, got empty")
	}

	reqHead := httptest.NewRequest("HEAD", "/api/v1/media/test-img", nil)
	reqHead.Header.Set("Accept", "image/webp")
	reqHead.SetPathValue("mediaId", "test-img")
	rrHead := httptest.NewRecorder()
	srv.serveMediaBinary(rrHead, reqHead)
	if got := rrHead.Header().Get("Content-Type"); got != "image/webp" {
		t.Errorf("expected HEAD to describe the negotiated WebP, got %q", got)
	}

	// Test Case 1b: If-None-Match 304 Not Modified
	req304 := httptest.NewRequest("GET", "/api/v1/media/test-img", nil)
	req304.Header.Set("Accept", "image/webp")
	req304.Header.Set("If-None-Match", etag)
	req304.SetPathValue("mediaId", "test-img")
	rr304 := httptest.NewRecorder()
	srv.serveMediaBinary(rr304, req304)
	if rr304.Code != http.StatusNotModified {
		t.Errorf("expected status 304 Not Modified, got %d", rr304.Code)
	}

	// 6. Test Case 2: Request with ?raw=true
	reqRaw := httptest.NewRequest("GET", "/api/v1/media/test-img?raw=true", nil)
	reqRaw.Header.Set("Accept", "image/webp")
	reqRaw.SetPathValue("mediaId", "test-img")

	rrRaw := httptest.NewRecorder()
	srv.serveMediaBinary(rrRaw, reqRaw)

	respRaw := rrRaw.Result()
	if respRaw.StatusCode != http.StatusOK {
		t.Fatalf("expected status 200, got %d", respRaw.StatusCode)
	}

	// The Content-Type should NOT be image/webp, it should be parsed from the proxy target (image/png)
	contentTypeRaw := respRaw.Header.Get("Content-Type")
	if strings.Contains(contentTypeRaw, "webp") {
		t.Errorf("expected raw PNG, got %q", contentTypeRaw)
	}
}

func TestWarmUploadedAssetAndDeleteCleanup(t *testing.T) {
	tempDir := t.TempDir()
	logger := log.New(io.Discard, "", 0)
	dc, err := NewDiskCache(tempDir, 10*1024*1024, logger)
	if err != nil {
		t.Fatalf("NewDiskCache failed: %v", err)
	}

	repo := &mockRepository{
		asset: media.Asset{
			ID:        "warm-img-1",
			Provider:  "mock",
			MIMEType:  "image/png",
			SizeBytes: 120,
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: "http://unused.local"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)
	srv.SetDiskCache(dc)

	// Create a real PNG temp file to simulate an uploaded image
	tmpFile, err := os.CreateTemp(tempDir, "upload-*.png")
	if err != nil {
		t.Fatalf("create temp png: %v", err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 20, 20))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.RGBA{10, 120, 240, 255}}, image.Point{}, draw.Src)
	if err := png.Encode(tmpFile, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	_, _ = tmpFile.Seek(0, io.SeekStart)

	// Trigger post-upload cache warming
	srv.WarmUploadedAsset(repo.asset, tmpFile)
	_ = tmpFile.Close()

	// Original file must be cached synchronously
	origPath := filepath.Join(tempDir, "files", "warm-img-1.bin")
	if _, err := os.Stat(origPath); os.IsNotExist(err) {
		t.Fatalf("expected uploaded file to be cached at %q", origPath)
	}

	// WebP variant should be generated asynchronously
	webpPath := dc.WebPPath("warm-img-1")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(webpPath); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(webpPath); os.IsNotExist(err) {
		t.Fatalf("expected async webp file at %q", webpPath)
	}

	// Delete should remove both original and webp cache files from disk
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/media/warm-img-1", nil)
	delReq.Header.Set("Authorization", "Bearer test-token")
	delReq.SetPathValue("mediaId", "warm-img-1")
	delRR := httptest.NewRecorder()
	srv.handleDelete(delRR, delReq)
	if delRR.Code != http.StatusOK {
		t.Fatalf("expected 200 OK from handleDelete, got %d", delRR.Code)
	}
	if _, err := os.Stat(origPath); !os.IsNotExist(err) {
		t.Errorf("expected %q to be deleted after handleDelete", origPath)
	}
	if _, err := os.Stat(webpPath); !os.IsNotExist(err) {
		t.Errorf("expected %q to be deleted after handleDelete", webpPath)
	}
}

func TestSingleflightWebPConversion(t *testing.T) {
	cacheDir := "data/cache"
	_ = os.RemoveAll(cacheDir)
	defer os.RemoveAll(cacheDir)

	repo := &mockRepository{
		asset: media.Asset{
			ID:        "concurrent-img",
			Provider:  "mock",
			MIMEType:  "image/png",
			SizeBytes: 100,
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{}

	var convertCount int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&convertCount, 1)
		time.Sleep(30 * time.Millisecond) // simulate upstream network latency

		img := image.NewRGBA(image.Rect(0, 0, 50, 50))
		for x := 0; x < 50; x++ {
			for y := 0; y < 50; y++ {
				img.Set(x, y, color.RGBA{R: uint8(x * 5), G: uint8(y * 5), B: 200, A: 255})
			}
		}
		w.Header().Set("Content-Type", "image/png")
		_ = png.Encode(w, img)
	}))
	defer mockServer.Close()
	prov.url = mockServer.URL

	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	logger := log.New(io.Discard, "", 0)
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)

	streamInfo := media.StreamInfo{
		StreamURL: mockServer.URL + "/test.png",
	}

	// Send 10 concurrent requests for the exact same uncached mediaID
	const concurrency = 10
	var wg sync.WaitGroup
	wg.Add(concurrency)

	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/api/v1/media/concurrent-img", nil)
			req.Header.Set("Accept", "image/webp")
			rr := httptest.NewRecorder()
			success := srv.tryServeWebPCache(rr, req, "concurrent-img", streamInfo, "", "public, max-age=31536000, immutable")
			if !success {
				t.Errorf("tryServeWebPCache failed")
			}
		}()
	}

	wg.Wait()

	// Singleflight must coalesce the 10 requests into at most 1 upstream call
	if got := atomic.LoadInt32(&convertCount); got != 1 {
		t.Errorf("expected singleflight to coalesce into 1 upstream call, got %d", got)
	}
}

func TestHeadRequestFastPath(t *testing.T) {
	repo := &mockRepository{
		asset: media.Asset{
			ID:        "head-test-media",
			Provider:  "mock",
			MIMEType:  "video/mp4",
			SizeBytes: 10485760, // 10MB
			Status:    media.StatusActive,
		},
	}
	var upstreamCalled int32
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&upstreamCalled, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close()

	prov := &mockProvider{url: mockServer.URL}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	logger := log.New(io.Discard, "", 0)
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)

	req := httptest.NewRequest("HEAD", "/api/v1/media/head-test-media", nil)
	req.SetPathValue("mediaId", "head-test-media")
	rr := httptest.NewRecorder()

	srv.serveMediaBinary(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for HEAD request, got %d", rr.Code)
	}
	if cl := rr.Header().Get("Content-Length"); cl != "10485760" {
		t.Errorf("expected Content-Length 10485760, got %q", cl)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("expected Content-Type video/mp4, got %q", ct)
	}
	if ar := rr.Header().Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("expected Accept-Ranges bytes, got %q", ar)
	}
	if bodyLen := rr.Body.Len(); bodyLen != 0 {
		t.Errorf("expected empty body for HEAD request, got %d bytes", bodyLen)
	}
	if calls := atomic.LoadInt32(&upstreamCalled); calls != 0 {
		t.Errorf("expected 0 upstream data calls for HEAD request, got %d", calls)
	}
}

func TestPrivateAssetCacheControl(t *testing.T) {
	repo := &mockRepository{
		asset: media.Asset{
			ID:        "secret-doc",
			Provider:  "mock",
			MIMEType:  "application/pdf",
			SizeBytes: 2048,
			Project:   "internal-secret",
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: "http://mock.url"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	logger := log.New(io.Discard, "", 0)

	// Configure private rule matching project "internal-secret"
	srv := NewServer(svc, "secret-token", "", "", "", "http://localhost:8080", []string{"internal-secret"}, "sqlite", "direct", "test-commit", logger)

	// Authorized HEAD request to verify private Cache-Control
	req := httptest.NewRequest("HEAD", "/api/v1/media/secret-doc", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.SetPathValue("mediaId", "secret-doc")
	rr := httptest.NewRecorder()

	srv.serveMediaBinary(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for authorized access, got %d", rr.Code)
	}
	cc := rr.Header().Get("Cache-Control")
	if !strings.Contains(cc, "private") || strings.Contains(cc, "public") {
		t.Errorf("expected private Cache-Control for private asset, got %q", cc)
	}
	if xab := rr.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("expected X-Accel-Buffering: no, got %q", xab)
	}
}

func TestPublicMediaAccelBufferingPolicy(t *testing.T) {
	repo := &mockRepository{
		asset: media.Asset{
			ID:        "public-img",
			Provider:  "mock",
			MIMEType:  "image/jpeg",
			SizeBytes: 2048,
			Project:   "default",
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: "http://mock.url"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	logger := log.New(io.Discard, "", 0)
	srv := NewServer(svc, "secret-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)

	// 1. Public non-chunked image GET/HEAD on /media/{id} should NOT set X-Accel-Buffering: no
	req := httptest.NewRequest(http.MethodHead, "/media/public-img", nil)
	req.SetPathValue("mediaId", "public-img")
	rr := httptest.NewRecorder()
	srv.serveMediaBinary(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rr.Code)
	}
	if xab := rr.Header().Get("X-Accel-Buffering"); xab != "" {
		t.Errorf("expected empty X-Accel-Buffering for public image route so Nginx proxy_cache can cache it, got %q", xab)
	}

	// 2. Explicit /stream route should still emit X-Accel-Buffering: no
	streamReq := httptest.NewRequest(http.MethodHead, "/media/public-img/stream", nil)
	streamReq.SetPathValue("mediaId", "public-img")
	streamRR := httptest.NewRecorder()
	srv.serveMediaBinary(streamRR, streamReq)
	if xab := streamRR.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("expected X-Accel-Buffering: no for /stream route, got %q", xab)
	}

	// 3. Range request should still emit X-Accel-Buffering: no
	rangeReq := httptest.NewRequest(http.MethodHead, "/media/public-img", nil)
	rangeReq.Header.Set("Range", "bytes=0-1023")
	rangeReq.SetPathValue("mediaId", "public-img")
	rangeRR := httptest.NewRecorder()
	srv.serveMediaBinary(rangeRR, rangeReq)
	if xab := rangeRR.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("expected X-Accel-Buffering: no for Range request, got %q", xab)
	}
}

func TestCORSAndStreamingHeaders(t *testing.T) {
	repo := &mockRepository{
		asset: media.Asset{
			ID:        "sample-media",
			Provider:  "mock",
			MIMEType:  "image/jpeg",
			SizeBytes: 1024,
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: "http://mock.url"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	logger := log.New(io.Discard, "", 0)
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", logger)
	handler := srv.Handler()

	// 1. OPTIONS preflight
	optReq := httptest.NewRequest(http.MethodOptions, "/api/v1/media/sample-media", nil)
	optReq.Header.Set("Origin", "https://example.com")
	optReq.Header.Set("Access-Control-Request-Method", "GET")
	optRR := httptest.NewRecorder()
	handler.ServeHTTP(optRR, optReq)

	if optRR.Code != http.StatusNoContent {
		t.Errorf("expected status 204 for OPTIONS preflight, got %d", optRR.Code)
	}
	if origin := optRR.Header().Get("Access-Control-Allow-Origin"); origin != "*" {
		t.Errorf("expected Access-Control-Allow-Origin: *, got %q", origin)
	}
	if maxAge := optRR.Header().Get("Access-Control-Max-Age"); maxAge != "86400" {
		t.Errorf("expected Access-Control-Max-Age: 86400, got %q", maxAge)
	}

	// 2. GET health check (non-media route) should also have wildcard CORS and exposed headers
	healthReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	healthRR := httptest.NewRecorder()
	handler.ServeHTTP(healthRR, healthReq)

	if origin := healthRR.Header().Get("Access-Control-Allow-Origin"); origin != "*" {
		t.Errorf("expected Access-Control-Allow-Origin: * on health route, got %q", origin)
	}
	expose := healthRR.Header().Get("Access-Control-Expose-Headers")
	if !strings.Contains(expose, "Content-Range") || !strings.Contains(expose, "ETag") {
		t.Errorf("expected Access-Control-Expose-Headers to include Content-Range and ETag, got %q", expose)
	}
	if vary := healthRR.Header().Get("Vary"); strings.Contains(vary, "Origin") {
		t.Errorf("expected no Vary: Origin header with wildcard CORS, got %q", vary)
	}

	// 3. GET /api/v1/media/stats
	statsReq := httptest.NewRequest(http.MethodGet, "/api/v1/media/stats", nil)
	statsRR := httptest.NewRecorder()
	handler.ServeHTTP(statsRR, statsReq)

	if statsRR.Code != http.StatusOK {
		t.Errorf("expected status 200 for /api/v1/media/stats, got %d", statsRR.Code)
	}
	if !strings.Contains(statsRR.Body.String(), `"total_count":1`) {
		t.Errorf("expected total_count: 1 in stats response, got %s", statsRR.Body.String())
	}

	// 4. GET /api/v1/auth/verify without token -> 401
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
	unauthRR := httptest.NewRecorder()
	handler.ServeHTTP(unauthRR, unauthReq)
	if unauthRR.Code != http.StatusUnauthorized {
		t.Errorf("expected status 401 for unauthenticated /api/v1/auth/verify, got %d", unauthRR.Code)
	}

	// 5. GET /api/v1/auth/verify with correct Bearer token -> 200
	authReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/verify", nil)
	authReq.Header.Set("Authorization", "Bearer test-token")
	authRR := httptest.NewRecorder()
	handler.ServeHTTP(authRR, authReq)
	if authRR.Code != http.StatusOK {
		t.Errorf("expected status 200 for authenticated /api/v1/auth/verify, got %d", authRR.Code)
	}
	if !strings.Contains(authRR.Body.String(), `"authenticated":true`) {
		t.Errorf("expected authenticated: true in response, got %s", authRR.Body.String())
	}
}

func TestSessionCoverResizeBeforeDedup(t *testing.T) {
	backend := newMemoryProvider()
	srv := newMediaTestServer(t, backend)
	handler := srv.Handler()
	original := coverFixture(t, color.White)
	rawHash := fmt.Sprintf("%x", sha256.Sum256(original))
	post := func(path string, body io.Reader, status int, out any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/"+path, body)
		req.Header.Set("Authorization", "Bearer test-token")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status || (out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	upload := func(options string) media.Asset {
		t.Helper()
		body := fmt.Sprintf(`{"fileName":"cover.png","usage":"cover","sizeBytes":%d%s}`, len(original), options)
		var session media.InitUploadOutput
		post("init", strings.NewReader(body), http.StatusOK, &session)
		if session.UploadID == "" {
			t.Fatal("unexpected deduplication before resizing")
		}
		post(session.UploadID+"/chunk?index=0", bytes.NewReader(original), http.StatusOK, nil)
		var asset media.Asset
		post(session.UploadID+"/complete", nil, http.StatusCreated, &asset)
		return asset
	}
	for _, flag := range []string{"no_resize", "skipResize"} {
		raw := upload(fmt.Sprintf(`,"%s":true`, flag))
		if raw.SHA256 == nil || *raw.SHA256 != rawHash || raw.MIMEType != "image/png" || raw.SizeBytes != int64(len(original)) {
			t.Fatalf("%s not honored: %+v", flag, raw)
		}
	}
	// The original is already stored. Its SHA must only verify the session, not bypass resizing.
	resized := upload(fmt.Sprintf(`,"sha256":%q`, rawHash))
	direct, err := srv.svc.Upload(context.Background(), media.UploadRequest{FileName: "cover.png", Reader: bytes.NewReader(original)})
	if err != nil {
		t.Fatal(err)
	}
	data := backend.files[direct.ProviderFileID]
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != 720 || resized.MIMEType != "image/jpeg" || resized.SizeBytes != int64(len(data)) ||
		resized.SHA256 == nil || *resized.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) || len(backend.files) != 2 {
		t.Fatalf("cover mismatch: %+v, width=%d objects=%d err=%v", resized, cfg.Width, len(backend.files), err)
	}
}

type unavailableProvider struct {
	mockProvider
	calls atomic.Int32
}

func (p *unavailableProvider) GetAccess(context.Context, string, *string) (provider.AccessResult, error) {
	p.calls.Add(1)
	return provider.AccessResult{}, errors.New("origin unavailable")
}

func TestCachedMediaWithoutProviderAccess(t *testing.T) {
	const original = "cached original"
	const webp = "cached WebP"
	repo := &mockRepository{asset: media.Asset{
		ID: "local", Status: media.StatusActive, Provider: "mock", MIMEType: "image/png", SizeBytes: int64(len(original)),
	}}
	p := &unavailableProvider{}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": p}, "mock", "")
	cache, err := NewDiskCache(t.TempDir(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{svc: svc, diskCache: cache, logger: log.New(io.Discard, "", 0)}
	handler := srv.Handler()
	check := func(method, accept, etag, byteRange string, status int, body string) {
		t.Helper()
		req := httptest.NewRequest(method, "/media/local", nil)
		req.Header.Set("Accept", accept)
		req.Header.Set("If-None-Match", etag)
		req.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != status || w.Body.String() != body || p.calls.Load() != 0 {
			t.Fatalf("%s %s: status=%d body=%q provider calls=%d", method, accept, w.Code, w.Body.String(), p.calls.Load())
		}
	}
	check("HEAD", "", "", "", 200, "")
	check("GET", "", `"local"`, "", 304, "")
	if err := os.WriteFile(cache.WebPPath("local"), []byte(webp), 0600); err != nil {
		t.Fatal(err)
	}
	check("GET", "image/webp", "", "", 200, webp)
	check("HEAD", "image/webp", "", "", 200, "")
	check("HEAD", "image/webp", `"webp-local"`, "", 304, "")
	if _, err := cache.PutFile("local.bin", strings.NewReader(original)); err != nil {
		t.Fatal(err)
	}
	check("GET", "", "", "", 200, original)
	check("HEAD", "", "", "", 200, "")
	check("GET", "", "", "bytes=0-5", 206, "cached")
}

func TestChunkedStreamRejectsInvalidMetadataBeforeHeaders(t *testing.T) {
	srv := &Server{}
	for _, info := range []media.StreamInfo{
		{TotalBytes: 10, ChunkCount: 1},
		{TotalBytes: 10, ResolveChunk: func(context.Context, int) (string, map[string]string, error) {
			t.Fatal("unexpected chunk resolution")
			return "", nil, nil
		}},
	} {
		for _, byteRange := range []string{"", "bytes=0-2"} {
			req := httptest.NewRequest(http.MethodGet, "/media/bad", nil)
			req.Header.Set("Range", byteRange)
			w := httptest.NewRecorder()
			srv.proxyChunkedMedia(w, req, info, "bad", "public")
			if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Range") != "" {
				t.Fatalf("invalid chunk metadata: %d %v", w.Code, w.Header())
			}
		}
	}
}

func TestLogsRedactCredentials(t *testing.T) {
	var logs bytes.Buffer
	srv := &Server{logger: log.New(&logs, "", 0), authToken: "expected"}
	req := httptest.NewRequest("GET", "/api/v1/auth/verify?token_sig=private-signature", nil)
	req.Header.Set("Authorization", "Bearer secret-header")
	srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	srv.writeError(httptest.NewRecorder(), req, 502, "upstream error", errors.New(
		"GET https://api.telegram.org/file/bot123:secret-file/image.jpg https://api.telegram.org/bot234:secret-api/getFile Bearer echoed/secret-echo"))
	for _, value := range []string{"secre", "private-signature", "123:", "234:"} {
		if strings.Contains(logs.String(), value) {
			t.Fatalf("credential leaked in logs: %s", logs.String())
		}
	}
}

func TestResolveWorkerProviderDoesNotLeakDefaultToken(t *testing.T) {
	var gotAuth []string
	var customAuth string

	defaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"file_id":"f1","group_id":"g1"}`))
	}))
	defer defaultSrv.Close()

	customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true,"file_id":"f2","group_id":"g2"}`))
	}))
	defer customSrv.Close()

	srv := &Server{
		workerBaseURL:   defaultSrv.URL,
		workerAuthToken: "server-secret-token",
	}

	// Custom URL without token must NOT receive server-secret-token
	reqCustom := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", nil)
	reqCustom.Header.Set("X-Worker-Base-URL", customSrv.URL)
	pCustom := srv.resolveWorkerProvider(reqCustom)
	if pCustom == nil {
		t.Fatalf("expected custom worker provider")
	}
	_, _ = pCustom.Upload(context.Background(), provider.UploadInput{
		FileName: "a.txt",
		MIMEType: "text/plain",
		Reader:   strings.NewReader("hi"),
	})
	if customAuth != "" {
		t.Fatalf("custom worker URL received leaked auth header: %q", customAuth)
	}

	// Matching default URL without token MAY inherit server-secret-token
	reqDefault := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", nil)
	reqDefault.Header.Set("X-Worker-Base-URL", defaultSrv.URL+"/")
	pDefault := srv.resolveWorkerProvider(reqDefault)
	_, _ = pDefault.Upload(context.Background(), provider.UploadInput{
		FileName: "b.txt",
		MIMEType: "text/plain",
		Reader:   strings.NewReader("hi"),
	})
	if len(gotAuth) == 0 || gotAuth[0] != "Bearer server-secret-token" {
		t.Fatalf("default worker URL expected inherited Bearer token, got %v", gotAuth)
	}
}

func TestWebPFallbackStreamsWhenLocalCacheMissing(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y * 3), B: 180, A: 255})
		}
	}
	var imgBuf bytes.Buffer
	if err := png.Encode(&imgBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	imgBytes := imgBuf.Bytes()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(imgBytes)
	}))
	defer origin.Close()

	repo := &mockRepository{
		asset: media.Asset{
			ID:        "webp-fallback",
			Provider:  "mock",
			MIMEType:  "image/png",
			SizeBytes: int64(len(imgBytes)),
			Status:    media.StatusActive,
		},
	}
	prov := &mockProvider{url: origin.URL}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	dc, err := NewDiskCache(t.TempDir(), 1024*1024, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("new disk cache: %v", err)
	}
	srv := &Server{
		svc:       svc,
		diskCache: dc,
		logger:    log.New(io.Discard, "", 0),
	}

	// Pass empty StreamURL and a missing localOrigPath; convertAndSaveWebP must resolve via svc.StreamAsset
	outPath, err := srv.convertAndSaveWebP("webp-fallback", media.StreamInfo{
		TotalBytes: int64(len(imgBytes)),
		MIMEType:   "image/jpeg",
	}, filepath.Join(t.TempDir(), "evicted.bin"))
	if err != nil {
		t.Fatalf("expected fallback StreamAsset to succeed, got error: %v", err)
	}
	if outPath == "" {
		// WebP may be skipped if original JPEG is smaller; either way fallback succeeded without error.
		if !srv.skipsWebP("webp-fallback") {
			t.Fatalf("expected either a cached WebP file or a .skip marker")
		}
	}
}

func TestWriteDomainErrorSessionNotFoundAndCanceledStatus(t *testing.T) {
	srv := &Server{logger: log.New(io.Discard, "", 0)}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/abc/complete", nil)
	rr := httptest.NewRecorder()
	srv.writeDomainError(rr, req, media.ErrUploadSessionNotFound)
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "upload session not found or expired") {
		t.Fatalf("unexpected session-not-found response: code=%d body=%s", rr.Code, rr.Body.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceledReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/abc/complete", nil).WithContext(ctx)
	rw := &responseWriter{ResponseWriter: httptest.NewRecorder(), statusCode: http.StatusOK}
	srv.writeDomainError(rw, canceledReq, context.Canceled)
	if rw.statusCode != 499 {
		t.Fatalf("expected canceled request log status 499, got %d", rw.statusCode)
	}
}

func TestAsyncCompleteEndpointAndHealthStartedAt(t *testing.T) {
	repo := &mockRepository{}
	prov := &mockProvider{url: "http://mock.url"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	svc.SetTempDir(t.TempDir())
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", log.New(io.Discard, "", 0))
	handler := srv.Handler()

	// Health exposes started_at
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hRR := httptest.NewRecorder()
	handler.ServeHTTP(hRR, hReq)
	if hRR.Code != http.StatusOK || !strings.Contains(hRR.Body.String(), `"started_at"`) {
		t.Fatalf("expected health started_at, got %d %s", hRR.Code, hRR.Body.String())
	}

	// Init -> chunk -> complete?async=true -> poll /status
	initOut, err := svc.InitChunkedUpload(context.Background(), media.InitUploadInput{
		Project:          "default",
		Usage:            "file",
		FileName:         "async.txt",
		DeclaredMIMEType: "text/plain",
		SizeBytes:        128,
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, _, err := svc.WriteUploadChunk(context.Background(), initOut.UploadID, 0, bytes.NewReader(bytes.Repeat([]byte("z"), 128))); err != nil {
		t.Fatalf("write chunk failed: %v", err)
	}

	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/"+initOut.UploadID+"/complete?async=true", nil)
	cReq.Header.Set("Authorization", "Bearer test-token")
	cRR := httptest.NewRecorder()
	handler.ServeHTTP(cRR, cReq)
	if cRR.Code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for async complete, got %d: %s", cRR.Code, cRR.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sReq := httptest.NewRequest(http.MethodGet, "/api/v1/media/upload/"+initOut.UploadID+"/status", nil)
		sReq.Header.Set("Authorization", "Bearer test-token")
		sRR := httptest.NewRecorder()
		handler.ServeHTTP(sRR, sReq)
		if sRR.Code != http.StatusOK {
			t.Fatalf("expected 200 on status poll, got %d: %s", sRR.Code, sRR.Body.String())
		}
		if strings.Contains(sRR.Body.String(), `"status":"completed"`) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for async upload completion")
}

func TestAsyncCompleteTerminalFailureReturns200WithError(t *testing.T) {
	repo := &mockRepository{}
	prov := &mockProvider{url: "http://mock.url"}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	svc.SetTempDir(t.TempDir())
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", log.New(io.Discard, "", 0))
	handler := srv.Handler()

	payload := []byte("mismatch-payload")
	initOut, err := svc.InitChunkedUpload(context.Background(), media.InitUploadInput{
		Project:          "default",
		Usage:            "file",
		FileName:         "bad.bin",
		DeclaredMIMEType: "application/octet-stream",
		SizeBytes:        int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, _, err := svc.WriteUploadChunk(context.Background(), initOut.UploadID, 0, bytes.NewReader(payload)); err != nil {
		t.Fatalf("write chunk failed: %v", err)
	}

	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/"+initOut.UploadID+"/complete?async=true", nil)
	cReq.Header.Set("Authorization", "Bearer test-token")
	cRR := httptest.NewRecorder()
	handler.ServeHTTP(cRR, cReq)
	if cRR.Code != http.StatusAccepted {
		t.Fatalf("expected initial 202, got %d: %s", cRR.Code, cRR.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := svc.GetUploadSessionStatus(initOut.UploadID)
		if err != nil {
			t.Fatalf("GetUploadSessionStatus failed: %v", err)
		}
		if st.Status == media.UploadStatusFailed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	retryReq := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload/"+initOut.UploadID+"/complete?async=true", nil)
	retryReq.Header.Set("Authorization", "Bearer test-token")
	retryRR := httptest.NewRecorder()
	handler.ServeHTTP(retryRR, retryReq)
	if retryRR.Code != http.StatusOK {
		t.Fatalf("expected 200 on terminal failed retry, got %d: %s", retryRR.Code, retryRR.Body.String())
	}
	if !strings.Contains(retryRR.Body.String(), `"status":"failed"`) || !strings.Contains(retryRR.Body.String(), "invalid file type") {
		t.Fatalf("unexpected terminal failed response: %s", retryRR.Body.String())
	}
}

func TestConcurrentWarmAndGetPosterUseUniqueTempFiles(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	dir := t.TempDir()
	videoPath := filepath.Join(dir, "sample.mp4")
	cmd := exec.Command(ffmpegPath,
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=green:s=160x120:d=0.6",
		"-t", "0.6",
		"-c:v", "mpeg4",
		"-movflags", "+faststart",
		videoPath,
	)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("generate video failed: %v (%s)", runErr, strings.TrimSpace(string(out)))
	}
	videoData, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatalf("read video: %v", err)
	}

	asset := media.Asset{
		ID:        "poster-race-vid",
		Provider:  "mock",
		MIMEType:  "video/mp4",
		SizeBytes: int64(len(videoData)),
		Project:   "default",
		Status:    media.StatusActive,
	}
	repo := &mockRepository{asset: asset}
	prov := &mockProvider{}
	svc := media.NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", log.New(io.Discard, "", 0))
	cacheDir := t.TempDir()
	dc, err := NewDiskCache(cacheDir, 0, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("new disk cache: %v", err)
	}
	srv.diskCache = dc
	cachedPath, err := srv.diskCache.PutFile(asset.ID+".bin", bytes.NewReader(videoData))
	if err != nil {
		t.Fatalf("save cached video: %v", err)
	}
	videoFile, err := os.Open(cachedPath)
	if err != nil {
		t.Fatalf("open cached video: %v", err)
	}
	defer videoFile.Close()

	var wg sync.WaitGroup
	httpCodes := make(chan int, 4)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.WarmVideoPoster(asset, videoFile)
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/media/"+asset.ID+"/poster", nil)
			req.SetPathValue("mediaId", asset.ID)
			rr := httptest.NewRecorder()
			srv.handleGetPoster(rr, req)
			httpCodes <- rr.Code
		}()
	}
	wg.Wait()
	close(httpCodes)

	for code := range httpCodes {
		if code != http.StatusOK {
			t.Fatalf("expected 200 for concurrent poster GET, got %d", code)
		}
	}

	posterDir, posterFile := srv.posterPath(asset.ID)
	st, err := os.Stat(posterFile)
	if err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty poster at %s, stat=%v err=%v", posterFile, st, err)
	}
	entries, err := os.ReadDir(posterDir)
	if err != nil {
		t.Fatalf("read poster dir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.jpg") {
			t.Fatalf("leftover temp poster file found: %s", e.Name())
		}
	}
}
