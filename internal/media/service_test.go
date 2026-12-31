package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"firefly-media-gateway/internal/provider"
)

func TestNormalizeAndValidateMIME(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		declared string
		sniff    []byte
		wantMIME string
		wantKind string
		wantErr  bool
	}{
		{
			name:     "jpeg by sniff",
			fileName: "a.bin",
			sniff:    []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F'},
			wantMIME: "image/jpeg",
			wantKind: "image",
		},
		{
			name:     "mov by extension fallback",
			fileName: "video.mov",
			sniff:    []byte("unknown"),
			wantMIME: "video/quicktime",
			wantKind: "video",
		},
		{
			name:     "gif by extension",
			fileName: "a.gif",
			sniff:    []byte("GIF89a"),
			wantMIME: "image/gif",
			wantKind: "image",
		},
		{
			name:     "mkv by extension",
			fileName: "movie.mkv",
			sniff:    []byte("unknown"),
			wantMIME: "video/x-matroska",
			wantKind: "video",
		},
		{
			name:     "invalid",
			fileName: "doc.exe",
			sniff:    []byte("MZ"),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotMIME, gotKind, err := normalizeAndValidateMIME(tt.fileName, tt.declared, tt.sniff)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotMIME != tt.wantMIME {
				t.Fatalf("want mime=%q got=%q", tt.wantMIME, gotMIME)
			}
			if gotKind != tt.wantKind {
				t.Fatalf("want kind=%q got=%q", tt.wantKind, gotKind)
			}
		})
	}
}

func TestDeleteChunkedDeletesEveryChunk(t *testing.T) {
	location := "bucket-a"
	repo := &fakeRepository{
		asset: Asset{
			ID:                   "asset-1",
			Provider:             "fake",
			ProviderBucketOrChat: &location,
			Status:               StatusActive,
			IsChunked:            true,
		},
		chunks: []Chunk{
			{AssetID: "asset-1", ChunkIndex: 0, ChunkFileID: "chunk-1"},
			{AssetID: "asset-1", ChunkIndex: 1, ChunkFileID: "chunk-2"},
		},
	}
	p := &fakeProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	asset, err := svc.Delete(context.Background(), "asset-1", nil)
	if err != nil {
		t.Fatalf("delete chunked asset: %v", err)
	}
	if asset.Status != StatusDeleted {
		t.Fatalf("want deleted status, got %q", asset.Status)
	}
	if len(p.deletedIDs) != 2 {
		t.Fatalf("want 2 deleted chunks, got %d", len(p.deletedIDs))
	}
	if p.deletedIDs[0] != "chunk-1" || p.deletedIDs[1] != "chunk-2" {
		t.Fatalf("unexpected deleted chunks: %#v", p.deletedIDs)
	}
}

type fakeRepository struct {
	asset             Asset
	chunks            []Chunk
	activeBySHA256    map[string]Asset
	activeBySHA256Err error
	countBySHA256     map[string]int
	countBySHA256Err  error
}

func (r *fakeRepository) Create(_ context.Context, input CreateAssetInput) (Asset, error) {
	return Asset{
		ID:                   input.ID,
		Provider:             input.Provider,
		ProviderFileID:       input.ProviderFileID,
		ProviderBucketOrChat: input.ProviderBucketOrChat,
		PublicURL:            input.PublicURL,
		MIMEType:             input.MIMEType,
		SizeBytes:            input.SizeBytes,
		SHA256:               input.SHA256,
		Project:              input.Project,
		Usage:                input.Usage,
		Status:               StatusActive,
		IsChunked:            input.IsChunked,
	}, nil
}

func (r *fakeRepository) GetByID(_ context.Context, id string) (Asset, error) {
	if r.asset.ID != id {
		return Asset{}, ErrNotFound
	}
	return r.asset, nil
}

func (r *fakeRepository) MarkDeleted(_ context.Context, id string) (Asset, error) {
	if r.asset.ID != id {
		return Asset{}, ErrNotFound
	}
	r.asset.Status = StatusDeleted
	return r.asset, nil
}

func (r *fakeRepository) List(context.Context, ListFilter) ([]Asset, error) {
	return nil, nil
}

func (r *fakeRepository) Count(context.Context, ListFilter) (int, error) {
	return 0, nil
}

func (r *fakeRepository) GetStats(context.Context, ListFilter) (MediaStats, error) {
	return MediaStats{}, nil
}

func (r *fakeRepository) GetDistinctProjects(context.Context, bool, []string, []string) ([]string, error) {
	return nil, nil
}

func (r *fakeRepository) GetDistinctUsages(context.Context, bool, []string) ([]string, error) {
	return nil, nil
}

func (r *fakeRepository) SaveChunks(_ context.Context, assetID string, chunks []Chunk) error {
	r.chunks = chunks
	return nil
}

func (r *fakeRepository) GetChunks(_ context.Context, assetID string) ([]Chunk, error) {
	return r.chunks, nil
}

func (r *fakeRepository) DeleteChunks(_ context.Context, assetID string) error {
	r.chunks = nil
	return nil
}

func (r *fakeRepository) CreateAssetWithChunks(ctx context.Context, input CreateAssetInput, chunks []Chunk) (Asset, error) {
	asset, err := r.Create(ctx, input)
	if err != nil {
		return Asset{}, err
	}
	if len(chunks) > 0 {
		if err := r.SaveChunks(ctx, asset.ID, chunks); err != nil {
			return Asset{}, err
		}
	}
	return asset, nil
}

func (r *fakeRepository) DeleteAssetWithChunks(ctx context.Context, id string) (Asset, error) {
	_ = r.DeleteChunks(ctx, id)
	return r.MarkDeleted(ctx, id)
}

func (r *fakeRepository) GetActiveBySHA256(_ context.Context, sha string) (Asset, error) {
	if r.activeBySHA256Err != nil {
		return Asset{}, r.activeBySHA256Err
	}
	if a, ok := r.activeBySHA256[sha]; ok {
		return a, nil
	}
	return Asset{}, ErrNotFound
}

func (r *fakeRepository) CountActiveBySHA256(_ context.Context, sha string) (int, error) {
	if r.countBySHA256Err != nil {
		return 0, r.countBySHA256Err
	}
	if c, ok := r.countBySHA256[sha]; ok {
		return c, nil
	}
	return 0, nil
}

type fakeProvider struct {
	name       string
	deletedIDs []string
}

func (p *fakeProvider) Name() string {
	return p.name
}

func (p *fakeProvider) Upload(context.Context, provider.UploadInput) (provider.UploadResult, error) {
	return provider.UploadResult{}, nil
}

func (p *fakeProvider) Delete(_ context.Context, providerFileID string, _ *string) error {
	p.deletedIDs = append(p.deletedIDs, providerFileID)
	return nil
}

func (p *fakeProvider) GetAccess(context.Context, string, *string) (provider.AccessResult, error) {
	return provider.AccessResult{}, nil
}

func TestUploadDeduplication(t *testing.T) {
	location := "bucket-a"
	existingAsset := Asset{
		ID:                   "asset-old",
		Provider:             "fake",
		ProviderFileID:       "file-remote-123",
		ProviderBucketOrChat: &location,
		Status:               StatusActive,
		IsChunked:            false,
	}

	repo := &fakeRepository{
		activeBySHA256: map[string]Asset{
			"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855": existingAsset, // SHA256 of empty reader
		},
	}

	p := &errorProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	var r emptyReader
	result, err := svc.Upload(context.Background(), UploadRequest{
		Project:             "proj",
		Usage:               "file",
		FileName:            "test.pdf",
		DeclaredContentType: "application/pdf",
		Reader:              r,
	})
	if err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}

	if result.ID == existingAsset.ID {
		t.Fatalf("expected new asset ID, got duplicate ID %s", result.ID)
	}
	if result.ProviderFileID != existingAsset.ProviderFileID {
		t.Fatalf("expected reused ProviderFileID %s, got %s", existingAsset.ProviderFileID, result.ProviderFileID)
	}
}

func TestUploadRejectTinyDummyImage(t *testing.T) {
	repo := &fakeRepository{}
	p := &fakeProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	// 67-byte 1x1 transparent PNG
	dummy1x1PNG := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
		0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}

	_, err := svc.Upload(context.Background(), UploadRequest{
		Project:             "proj",
		Usage:               "cover",
		FileName:            "dummy.png",
		DeclaredContentType: "image/png",
		Reader:              bytes.NewReader(dummy1x1PNG),
	})
	if err == nil {
		t.Fatalf("expected error rejecting 67-byte 1x1 dummy PNG, got nil")
	}
	if !strings.Contains(err.Error(), "too small") {
		t.Errorf("expected 'too small' error, got %v", err)
	}
}

type dummyFixedReader struct {
	remaining int64
}

func (r *dummyFixedReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if int64(n) > r.remaining {
		n = int(r.remaining)
	}
	for i := 0; i < n; i++ {
		p[i] = byte(i % 256)
	}
	r.remaining -= int64(n)
	return n, nil
}

func TestUploadAutoChunkingWithoutMember(t *testing.T) {
	repo := &fakeRepository{}
	p := &fakeProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	// 16MB video (exceeds 15MB chunkSize)
	reader := &dummyFixedReader{remaining: 16 * 1024 * 1024}
	result, err := svc.Upload(context.Background(), UploadRequest{
		Project:             "proj",
		Usage:               "scene",
		FileName:            "test.mov",
		DeclaredContentType: "video/quicktime",
		Reader:              reader,
		// Notice: IsMember is false (default)
	})
	if err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}

	if !result.IsChunked {
		t.Fatalf("expected video > 15MB to be auto-chunked without member flag")
	}

	chunks, err := repo.GetChunks(context.Background(), result.ID)
	if err != nil {
		t.Fatalf("get chunks: %v", err)
	}
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks for 16MB file with 15MB chunkSize, got %d", len(chunks))
	}
}

func TestUploadSingleUnderChunkSize(t *testing.T) {
	repo := &fakeRepository{}
	p := &fakeProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	// 2MB video (under 15MB chunkSize)
	reader := &dummyFixedReader{remaining: 2 * 1024 * 1024}
	result, err := svc.Upload(context.Background(), UploadRequest{
		Project:             "proj",
		Usage:               "scene",
		FileName:            "short.mov",
		DeclaredContentType: "video/quicktime",
		Reader:              reader,
	})
	if err != nil {
		t.Fatalf("unexpected upload error: %v", err)
	}

	if result.IsChunked {
		t.Fatalf("expected video <= 15MB to be single upload, got chunked")
	}
}

func TestDeleteDeduplication(t *testing.T) {
	location := "bucket-a"
	sha := "hash123"
	repo := &fakeRepository{
		asset: Asset{
			ID:                   "asset-1",
			Provider:             "fake",
			ProviderFileID:       "file-1",
			ProviderBucketOrChat: &location,
			Status:               StatusActive,
			SHA256:               &sha,
			IsChunked:            false,
		},
		countBySHA256: map[string]int{
			"hash123": 2, // 2 active records share this hash
		},
	}
	p := &fakeProvider{name: "fake"}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "http://example.test")

	asset, err := svc.Delete(context.Background(), "asset-1", nil)
	if err != nil {
		t.Fatalf("delete asset: %v", err)
	}
	if asset.Status != StatusDeleted {
		t.Fatalf("expected deleted status, got %q", asset.Status)
	}

	if len(p.deletedIDs) != 0 {
		t.Fatalf("expected no physical deletes, but got %d deletes: %#v", len(p.deletedIDs), p.deletedIDs)
	}
}

type emptyReader struct{}

func (emptyReader) Read(p []byte) (n int, err error) {
	return 0, io.EOF
}

type errorProvider struct {
	name string
}

func (p *errorProvider) Name() string { return p.name }
func (p *errorProvider) Upload(context.Context, provider.UploadInput) (provider.UploadResult, error) {
	return provider.UploadResult{}, fmt.Errorf("should not be called")
}
func (p *errorProvider) Delete(context.Context, string, *string) error { return nil }
func (p *errorProvider) GetAccess(context.Context, string, *string) (provider.AccessResult, error) {
	return provider.AccessResult{}, nil
}

func TestMaybeResizeCover(t *testing.T) {
	// 1. Large 1440x720 JPEG should be scaled down to 720x360
	largeImg := image.NewRGBA(image.Rect(0, 0, 1440, 720))
	for y := 0; y < 720; y++ {
		for x := 0; x < 1440; x++ {
			largeImg.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 120, A: 255})
		}
	}
	tmpLarge, err := os.CreateTemp(t.TempDir(), "large-*.jpg")
	if err != nil {
		t.Fatalf("create temp jpg: %v", err)
	}
	if err := jpeg.Encode(tmpLarge, largeImg, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("encode large jpg: %v", err)
	}
	st, _ := tmpLarge.Stat()
	outFile, newMIME, newSize, newSHA, replaced, err := maybeResizeCover(tmpLarge, "image/jpeg", st.Size())
	tmpLarge.Close()
	if err != nil {
		t.Fatalf("maybeResizeCover failed: %v", err)
	}
	if !replaced || outFile == nil {
		t.Fatalf("expected 1440px cover to be resized")
	}
	defer os.Remove(outFile.Name())
	defer outFile.Close()

	if newMIME != "image/jpeg" || newSize <= 0 || len(newSHA) != 64 {
		t.Errorf("unexpected resized metadata: mime=%q size=%d shaLen=%d", newMIME, newSize, len(newSHA))
	}
	cfg, _, err := image.DecodeConfig(outFile)
	if err != nil {
		t.Fatalf("decode resized config: %v", err)
	}
	if cfg.Width != 720 || cfg.Height != 360 {
		t.Errorf("expected 720x360, got %dx%d", cfg.Width, cfg.Height)
	}

	// 2. Small 400x300 JPEG under threshold should not be upscaled or replaced
	smallImg := image.NewRGBA(image.Rect(0, 0, 400, 300))
	tmpSmall, err := os.CreateTemp(t.TempDir(), "small-*.jpg")
	if err != nil {
		t.Fatalf("create temp small jpg: %v", err)
	}
	if err := jpeg.Encode(tmpSmall, smallImg, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode small jpg: %v", err)
	}
	stSmall, _ := tmpSmall.Stat()
	_, _, _, _, replacedSmall, err := maybeResizeCover(tmpSmall, "image/jpeg", stSmall.Size())
	tmpSmall.Close()
	if err != nil {
		t.Fatalf("maybeResizeCover small failed: %v", err)
	}
	if replacedSmall {
		t.Errorf("expected small 400px cover not to be upscaled/replaced")
	}

	// 3. Animated WebP signature must be detected and skipped
	animWebP := []byte("RIFF\x20\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00ANIM")
	if !isAnimatedWebP(animWebP) {
		t.Errorf("expected isAnimatedWebP to return true for animated WebP header")
	}
}

func completeTestUpload(t *testing.T, svc *Service, name string, data []byte) error {
	t.Helper()
	ctx := context.Background()
	init, err := svc.InitChunkedUpload(ctx, InitUploadInput{FileName: name, SizeBytes: int64(len(data))})
	if err != nil {
		t.Fatal(err)
	}
	// Validation failures keep the session available for a corrected chunk.
	t.Cleanup(func() {
		if sess := svc.uploadSessions[init.UploadID]; sess != nil {
			(&PreparedUpload{TmpFile: sess.tmpFile}).Cleanup()
		}
	})
	if _, _, err := svc.WriteUploadChunk(ctx, init.UploadID, 0, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	_, err = svc.CompleteChunkedUpload(ctx, init.UploadID, nil)
	return err
}

func TestUploadImageDimensionLimits(t *testing.T) {
	svc := NewService(&fakeRepository{}, map[string]provider.StorageProvider{"fake": &errorProvider{name: "fake"}}, "fake", "")
	for _, size := range []image.Point{{16385, 2}, {2, 16385}, {8000, 5001}} {
		t.Run(size.String(), func(t *testing.T) {
			// Only change IHDR and its checksum. Never allocate the advertised pixel buffer.
			var buf bytes.Buffer
			if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
				t.Fatal(err)
			}
			data := append(buf.Bytes(), make([]byte, 100)...)
			binary.BigEndian.PutUint32(data[16:], uint32(size.X))
			binary.BigEndian.PutUint32(data[20:], uint32(size.Y))
			binary.BigEndian.PutUint32(data[29:], crc32.ChecksumIEEE(data[12:29]))

			_, err := svc.Upload(context.Background(), UploadRequest{
				FileName: "large.png", Reader: bytes.NewReader(data), SkipResize: true,
			})
			if !errors.Is(err, ErrFileTooLarge) {
				t.Fatalf("direct upload: %v", err)
			}
			if err := completeTestUpload(t, svc, "large.png", data); !errors.Is(err, ErrFileTooLarge) {
				t.Fatalf("session upload: %v", err)
			}
			prepared, err := PrepareUpload(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.Cleanup()
			if _, _, _, _, _, err := maybeResizeCover(prepared.TmpFile, "image/png", prepared.SizeBytes); !errors.Is(err, ErrFileTooLarge) {
				t.Fatalf("cover resize: %v", err)
			}
		})
	}
}

func TestDedupLookupFailure(t *testing.T) {
	dbErr := errors.New("database unavailable")
	repo := &fakeRepository{activeBySHA256Err: dbErr}
	svc := NewService(repo, map[string]provider.StorageProvider{"fake": &errorProvider{name: "fake"}}, "fake", "")
	ctx := context.Background()
	if _, _, err := svc.TryDedupBySHA256(ctx, strings.Repeat("a", 64), "", "file"); !errors.Is(err, dbErr) {
		t.Fatalf("probe: %v", err)
	}
	if _, err := svc.Upload(ctx, UploadRequest{FileName: "a.txt", Reader: strings.NewReader("abc")}); !errors.Is(err, dbErr) {
		t.Fatalf("direct upload: %v", err)
	}
	if err := completeTestUpload(t, svc, "a.txt", []byte("abc")); !errors.Is(err, dbErr) {
		t.Fatalf("session upload: %v", err)
	}
}

func TestDeleteReferenceCountFailure(t *testing.T) {
	dbErr := errors.New("count failed")
	sha := strings.Repeat("b", 64)
	for _, chunked := range []bool{false, true} {
		repo := &fakeRepository{
			asset:            Asset{ID: "asset", Status: StatusActive, Provider: "fake", ProviderFileID: "shared", SHA256: &sha, IsChunked: chunked},
			chunks:           []Chunk{{ChunkFileID: "shared-chunk"}},
			countBySHA256Err: dbErr,
		}
		p := &fakeProvider{name: "fake"}
		svc := NewService(repo, map[string]provider.StorageProvider{"fake": p}, "fake", "")
		_, err := svc.Delete(context.Background(), "asset", nil)
		if !errors.Is(err, dbErr) || len(p.deletedIDs) != 0 || repo.asset.Status != StatusActive {
			t.Fatalf("chunked=%t err=%v deleted=%v status=%v", chunked, err, p.deletedIDs, repo.asset.Status)
		}
	}
}

type failingChunksProvider struct {
	fakeProvider
	calls   atomic.Int32
	started chan struct{}
	cause   error
}

func (p *failingChunksProvider) Upload(ctx context.Context, in provider.UploadInput) (provider.UploadResult, error) {
	if p.calls.Add(1) > 2 {
		return provider.UploadResult{}, errors.New("unexpected service retry")
	}
	if strings.HasSuffix(in.FileName, ".chunk0") {
		select {
		case <-p.started:
		case <-ctx.Done():
		}
		return provider.UploadResult{}, fmt.Errorf("interrupted: %w", context.Canceled)
	}
	close(p.started)
	<-ctx.Done()
	return provider.UploadResult{}, p.cause
}

func TestUploadChunkedPrefersProviderError(t *testing.T) {
	p := &failingChunksProvider{started: make(chan struct{}), cause: errors.New("provider rate limit")}
	svc := NewService(&fakeRepository{}, nil, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := svc.uploadChunked(ctx, p, nil, UploadRequest{FileName: "file"}, "video/mp4", chunkSize+1, "hash")
	if !errors.Is(err, p.cause) || p.calls.Load() != 2 {
		t.Fatalf("got err=%v, provider calls=%d", err, p.calls.Load())
	}
}

type failOnceProvider struct {
	failed atomic.Bool
}

func (p *failOnceProvider) Name() string { return "mock" }
func (p *failOnceProvider) Upload(ctx context.Context, in provider.UploadInput) (provider.UploadResult, error) {
	if p.failed.CompareAndSwap(false, true) {
		return provider.UploadResult{}, context.Canceled
	}
	return provider.UploadResult{ProviderFileID: "ok-file"}, nil
}
func (p *failOnceProvider) Delete(context.Context, string, *string) error { return nil }
func (p *failOnceProvider) GetAccess(context.Context, string, *string) (provider.AccessResult, error) {
	return provider.AccessResult{URL: "http://example.test/ok"}, nil
}

func TestCompleteChunkedUploadRetainsSessionOnTransientError(t *testing.T) {
	repo := &fakeRepository{}
	prov := &failOnceProvider{}
	svc := NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")

	// Missing session returns dedicated ErrUploadSessionNotFound
	if _, _, err := svc.WriteUploadChunk(context.Background(), "missing-id", 0, bytes.NewReader([]byte("x"))); !errors.Is(err, ErrUploadSessionNotFound) {
		t.Fatalf("expected ErrUploadSessionNotFound on WriteUploadChunk, got %v", err)
	}
	if _, err := svc.CompleteChunkedUpload(context.Background(), "missing-id", nil); !errors.Is(err, ErrUploadSessionNotFound) {
		t.Fatalf("expected ErrUploadSessionNotFound on CompleteChunkedUpload, got %v", err)
	}

	payload := bytes.Repeat([]byte("a"), 256)
	initOut, err := svc.InitChunkedUpload(context.Background(), InitUploadInput{
		Project:          "default",
		Usage:            "file",
		FileName:         "note.txt",
		DeclaredMIMEType: "text/plain",
		SizeBytes:        int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, _, err := svc.WriteUploadChunk(context.Background(), initOut.UploadID, 0, bytes.NewReader(payload)); err != nil {
		t.Fatalf("write chunk failed: %v", err)
	}

	// First complete fails with context.Canceled -> session MUST remain alive
	if _, err := svc.CompleteChunkedUpload(context.Background(), initOut.UploadID, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on first complete, got %v", err)
	}

	// Second complete retries immediately and succeeds without re-uploading chunks
	asset, err := svc.CompleteChunkedUpload(context.Background(), initOut.UploadID, nil)
	if err != nil || asset.ProviderFileID != "ok-file" {
		t.Fatalf("expected retry complete to succeed, got asset=%+v err=%v", asset, err)
	}

	// After success, session is cleaned up
	if _, err := svc.CompleteChunkedUpload(context.Background(), initOut.UploadID, nil); !errors.Is(err, ErrUploadSessionNotFound) {
		t.Fatalf("expected session cleaned up after success, got %v", err)
	}
}

func TestDecoupledClientChunkSizeAndAsyncComplete(t *testing.T) {
	repo := &fakeRepository{}
	prov := &fakeProvider{}
	svc := NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	svc.SetTempDir(t.TempDir())

	// 12 MiB file -> 3 client chunks (5 + 5 + 2 MiB), 1 storage chunk (<= 15 MiB)
	const totalSize = 12 * 1024 * 1024
	initOut, err := svc.InitChunkedUpload(context.Background(), InitUploadInput{
		Project:          "default",
		Usage:            "scene",
		FileName:         "small.mp4",
		DeclaredMIMEType: "video/mp4",
		SizeBytes:        totalSize,
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if initOut.ChunkSize != 5*1024*1024 {
		t.Fatalf("expected 5 MiB client chunk size, got %d", initOut.ChunkSize)
	}
	if initOut.TotalChunks != 3 {
		t.Fatalf("expected 3 client chunks for 12 MiB file, got %d", initOut.TotalChunks)
	}

	payload := bytes.Repeat([]byte{0x42}, totalSize)
	for i := 0; i < initOut.TotalChunks; i++ {
		start := int64(i) * initOut.ChunkSize
		end := start + initOut.ChunkSize
		if end > totalSize {
			end = totalSize
		}
		if _, _, err := svc.WriteUploadChunk(context.Background(), initOut.UploadID, i, bytes.NewReader(payload[start:end])); err != nil {
			t.Fatalf("write client chunk %d failed: %v", i, err)
		}
	}

	st, err := svc.StartCompleteChunkedUpload(initOut.UploadID, nil)
	if err != nil {
		t.Fatalf("StartCompleteChunkedUpload failed: %v", err)
	}
	if st.Status != UploadStatusProcessing {
		t.Fatalf("expected processing status, got %q", st.Status)
	}

	// Poll until completed
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err = svc.GetUploadSessionStatus(initOut.UploadID)
		if err != nil {
			t.Fatalf("GetUploadSessionStatus failed: %v", err)
		}
		if st.Status == UploadStatusCompleted {
			break
		}
		if st.Status == UploadStatusFailed {
			t.Fatalf("async complete failed: %s", st.Error)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st.Status != UploadStatusCompleted || st.Asset == nil {
		t.Fatalf("expected completed asset, got %+v", st)
	}

	// Calling StartCompleteChunkedUpload again is idempotent
	st2, err := svc.StartCompleteChunkedUpload(initOut.UploadID, nil)
	if err != nil || st2.Status != UploadStatusCompleted || st2.Asset == nil || st2.Asset.ID != st.Asset.ID {
		t.Fatalf("expected idempotent completed status, got %+v err=%v", st2, err)
	}
}

func TestIsMP4FastStartBoxBounds(t *testing.T) {
	makeFile := func(data []byte) (*os.File, int64) {
		t.Helper()
		f, err := os.CreateTemp(t.TempDir(), "mp4-box-*")
		if err != nil {
			t.Fatalf("create temp file: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if _, err := f.Write(data); err != nil {
			t.Fatalf("write temp file: %v", err)
		}
		return f, int64(len(data))
	}

	makeBox := func(boxType string, payloadLen uint32) []byte {
		b := make([]byte, 8+payloadLen)
		binary.BigEndian.PutUint32(b[0:4], 8+payloadLen)
		copy(b[4:8], boxType)
		return b
	}

	t.Run("moov before mdat", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(makeBox("ftyp", 4))
		buf.Write(makeBox("moov", 4))
		buf.Write(makeBox("mdat", 4))
		f, sz := makeFile(buf.Bytes())
		if !isMP4FastStart(f, sz) {
			t.Fatalf("expected faststart true")
		}
	})

	t.Run("mdat before moov", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(makeBox("ftyp", 4))
		buf.Write(makeBox("mdat", 4))
		buf.Write(makeBox("moov", 4))
		f, sz := makeFile(buf.Bytes())
		if isMP4FastStart(f, sz) {
			t.Fatalf("expected faststart false")
		}
	})

	t.Run("largesize overflow uint64 max", func(t *testing.T) {
		var buf bytes.Buffer
		hdr := make([]byte, 16)
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "free")
		binary.BigEndian.PutUint64(hdr[8:16], math.MaxUint64)
		buf.Write(hdr)
		buf.Write(makeBox("moov", 4))
		f, sz := makeFile(buf.Bytes())
		if isMP4FastStart(f, sz) {
			t.Fatalf("expected false on overflowing largesize")
		}
	})

	t.Run("largesize exceeds file remaining", func(t *testing.T) {
		var buf bytes.Buffer
		hdr := make([]byte, 16)
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "free")
		binary.BigEndian.PutUint64(hdr[8:16], math.MaxInt64-4)
		buf.Write(hdr)
		buf.Write(makeBox("moov", 4))
		f, sz := makeFile(buf.Bytes())
		if isMP4FastStart(f, sz) {
			t.Fatalf("expected false when largesize exceeds remaining bytes")
		}
	})

	t.Run("box size exceeds remaining bytes", func(t *testing.T) {
		buf := make([]byte, 16)
		binary.BigEndian.PutUint32(buf[0:4], 1024)
		copy(buf[4:8], "free")
		f, sz := makeFile(buf)
		if isMP4FastStart(f, sz) {
			t.Fatalf("expected false when boxSize > size-offset")
		}
	})
}

func TestStartCompleteChunkedUploadTerminalFailureReturnsRealError(t *testing.T) {
	repo := &fakeRepository{}
	prov := &fakeProvider{}
	svc := NewService(repo, map[string]provider.StorageProvider{"mock": prov}, "mock", "http://localhost:8080")
	svc.SetTempDir(t.TempDir())

	payload := []byte("terminal-sha-mismatch-test-payload")
	initOut, err := svc.InitChunkedUpload(context.Background(), InitUploadInput{
		Project:          "default",
		Usage:            "file",
		FileName:         "bad.txt",
		DeclaredMIMEType: "text/plain",
		SizeBytes:        int64(len(payload)),
		SHA256:           strings.Repeat("0", 64),
	})
	if err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if _, _, err := svc.WriteUploadChunk(context.Background(), initOut.UploadID, 0, bytes.NewReader(payload)); err != nil {
		t.Fatalf("write chunk failed: %v", err)
	}

	if _, err := svc.StartCompleteChunkedUpload(initOut.UploadID, nil); err != nil {
		t.Fatalf("StartCompleteChunkedUpload failed: %v", err)
	}

	var st UploadSessionStatus
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err = svc.GetUploadSessionStatus(initOut.UploadID)
		if err != nil {
			t.Fatalf("GetUploadSessionStatus failed: %v", err)
		}
		if st.Status == UploadStatusFailed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st.Status != UploadStatusFailed || !strings.Contains(st.Error, "sha256 mismatch") {
		t.Fatalf("expected terminal failed sha256 mismatch status, got %+v", st)
	}

	// Retrying after terminal failure must preserve the real error instead of returning ErrUploadSessionNotFound
	retrySt, err := svc.StartCompleteChunkedUpload(initOut.UploadID, nil)
	if err != nil {
		t.Fatalf("expected terminal failure status instead of error, got %v", err)
	}
	if retrySt.Status != UploadStatusFailed || !strings.Contains(retrySt.Error, "sha256 mismatch") {
		t.Fatalf("expected preserved sha256 mismatch error on retry, got %+v", retrySt)
	}
}

func TestMaybeFastStartMP4SkipsUnsupportedTrack(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	inPath := dir + "/tail-moov-timecode.mp4"
	// Generate a short MP4 with moov at tail and a tmcd data track (similar to phone cameras).
	cmd := exec.Command(ffmpegPath,
		"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:s=64x64:d=0.6",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono",
		"-t", "0.6",
		"-c:v", "mpeg4", "-c:a", "aac",
		"-timecode", "00:00:00:00",
		"-f", "mp4", inPath,
	)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("generate test mp4 failed: %v (%s)", runErr, strings.TrimSpace(string(out)))
	}

	inFile, err := os.Open(inPath)
	if err != nil {
		t.Fatalf("open input mp4: %v", err)
	}
	defer inFile.Close()
	st, err := inFile.Stat()
	if err != nil {
		t.Fatalf("stat input mp4: %v", err)
	}
	if isMP4FastStart(inFile, st.Size()) {
		t.Fatalf("expected generated mp4 to have moov at tail before faststart")
	}

	outFile, newSize, newSHA, changed, err := maybeFastStartMP4(inFile, st.Size())
	if err != nil {
		t.Fatalf("maybeFastStartMP4 failed: %v", err)
	}
	if !changed || outFile == inFile {
		t.Fatalf("expected faststart to rewrite file, got changed=%v", changed)
	}
	defer func() {
		_ = outFile.Close()
		_ = os.Remove(outFile.Name())
	}()
	if newSize <= 0 || newSHA == "" {
		t.Fatalf("expected non-empty output and sha256, got size=%d sha=%q", newSize, newSHA)
	}
	if !isMP4FastStart(outFile, newSize) {
		t.Fatalf("expected rewritten mp4 to have moov before mdat")
	}
}
