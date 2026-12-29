package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"os"
	"strings"
	"testing"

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
