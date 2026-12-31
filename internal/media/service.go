package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"firefly-media-gateway/internal/provider"

	qtfaststart "github.com/qkzsky/go-qt-faststart"
	_ "golang.org/x/image/webp"
)

const (
	maxImageSide                   = 16_384
	maxImagePixels                 = 40_000_000
	minImageSizeBytes        int64 = 100                // 100 bytes minimum to reject 1x1 transparent dummy PNGs (e.g. 67B) and empty files
	maxImageSizeBytes        int64 = 10 * 1024 * 1024   // 10MB for images
	maxVideoSizeBytes        int64 = 2000 * 1024 * 1024 // 2GB limit for videos
	maxAudioSizeBytes        int64 = 50 * 1024 * 1024  // 50MB for audio
	maxFileSizeBytes         int64 = 500 * 1024 * 1024 // 500MB for generic files
	clientChunkSize                int64 = 5 * 1024 * 1024   // 5MB per client upload chunk (resilient under weak mobile networks & CF 100s timeout)
	chunkSize                      int64 = 15 * 1024 * 1024  // 15MB per storage chunk (under Telegram download limit of 20MB)
	maxFastStartMP4SizeBytes       int64 = 32 * 1024 * 1024  // Fallback limit for in-memory qt-faststart when ffmpeg is absent
	maxFFmpegFastStartMP4SizeBytes int64 = 500 * 1024 * 1024 // Streaming ffmpeg faststart cap (zero RAM bloat, bounded disk)

	accessCacheTTL   = 45 * time.Minute
	metaCacheTTL     = 15 * time.Minute
	sessionExpireTTL = 2 * time.Hour
)

type cachedAccessEntry struct {
	result    provider.AccessResult
	expiresAt time.Time
}

type cachedAssetEntry struct {
	asset     Asset
	expiresAt time.Time
}

type cachedChunksEntry struct {
	chunks    []Chunk
	expiresAt time.Time
}

const (
	UploadStatusUploading  = "uploading"
	UploadStatusProcessing = "processing"
	UploadStatusCompleted  = "completed"
	UploadStatusFailed     = "failed"
)

type UploadSessionStatus struct {
	UploadID           string `json:"uploadId"`
	Status             string `json:"status"`
	ReceivedChunks     int    `json:"receivedChunks"`
	TotalChunks        int    `json:"totalChunks"`
	StorageChunksDone  int    `json:"storageChunksDone,omitempty"`
	StorageChunksTotal int    `json:"storageChunksTotal,omitempty"`
	Asset              *Asset `json:"asset,omitempty"`
	Error              string `json:"error,omitempty"`
}

type uploadSession struct {
	mu                 sync.Mutex
	id                 string
	project            string
	usage              string
	fileName           string
	declaredMIME       string
	expectedSHA256     string
	SkipResize         bool
	sizeBytes          int64
	clientChunkSize    int64
	totalChunks        int
	tmpFile            *os.File
	sniff              []byte
	singleChunkSHA     string
	received           map[int]bool
	completing         bool
	status             string
	storageChunksDone  int
	storageChunksTotal int
	asset              *Asset
	errMsg             string
	createdAt          time.Time
}

type PreparedUpload struct {
	TmpFile   *os.File
	SizeBytes int64
	SHA256    string
	Sniff     []byte
}

func (p *PreparedUpload) Cleanup() {
	if p != nil && p.TmpFile != nil {
		_ = p.TmpFile.Close()
		_ = os.Remove(p.TmpFile.Name())
		p.TmpFile = nil
	}
}

func PrepareUpload(src io.Reader) (*PreparedUpload, error) {
	tmpFile, sizeBytes, shaHex, sniff, err := persistUpload(src)
	if err != nil {
		return nil, err
	}
	return &PreparedUpload{
		TmpFile:   tmpFile,
		SizeBytes: sizeBytes,
		SHA256:    shaHex,
		Sniff:     sniff,
	}, nil
}

type InitUploadInput struct {
	Project          string
	Usage            string
	FileName         string
	DeclaredMIMEType string
	SizeBytes        int64
	SHA256           string
	SkipResize       bool
	OverrideProvider provider.StorageProvider
}

type InitUploadOutput struct {
	Duplicated  bool   `json:"duplicated"`
	Asset       *Asset `json:"asset,omitempty"`
	UploadID    string `json:"uploadId,omitempty"`
	ChunkSize   int64  `json:"chunkSize,omitempty"`
	TotalChunks int    `json:"totalChunks,omitempty"`
}

type UploadRequest struct {
	ID                  string // Optional: explicit 32-char hex asset ID
	Project             string
	Usage               string
	FileName            string
	DeclaredContentType string
	Reader              io.Reader
	Prepared            *PreparedUpload
	IsMember            bool // Deprecated: preserved for backward compatibility; all uploads auto-chunk
	SkipResize          bool // Skip automatic cover resize/compression when true
	OverrideProvider    provider.StorageProvider
	onChunkProgress     func(done, total int)
}

type Service struct {
	repo              Repository
	providers         map[string]provider.StorageProvider
	defaultProvider   string
	publicBaseURL     string
	uploadConcurrency int
	tempDir           string
	onSingleUpload    func(asset Asset, file *os.File)
	onVideoUpload     func(asset Asset, file *os.File)

	cacheMu     sync.RWMutex
	accessCache map[string]cachedAccessEntry
	assetCache  map[string]cachedAssetEntry
	chunksCache map[string]cachedChunksEntry

	sessionsMu     sync.Mutex
	uploadSessions map[string]*uploadSession
}

func NewService(repo Repository, providers map[string]provider.StorageProvider, defaultProvider, publicBaseURL string) *Service {
	return &Service{
		repo:              repo,
		providers:         providers,
		defaultProvider:   defaultProvider,
		publicBaseURL:     strings.TrimRight(publicBaseURL, "/"),
		uploadConcurrency: 3,
		accessCache:       make(map[string]cachedAccessEntry),
		assetCache:        make(map[string]cachedAssetEntry),
		chunksCache:       make(map[string]cachedChunksEntry),
		uploadSessions:    make(map[string]*uploadSession),
	}
}

func (s *Service) SetUploadConcurrency(c int) {
	if c > 0 {
		s.uploadConcurrency = c
	}
}

// SetTempDir configures the directory for upload session temporary files (e.g. on persistent data volume).
func (s *Service) SetTempDir(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		s.tempDir = ""
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("create upload temp dir %q failed, falling back to system temp: %v", dir, err)
		s.tempDir = ""
		return
	}
	s.tempDir = dir
}

// SetOnSingleUpload registers a hook invoked synchronously after a single-file upload succeeds,
// while the local temporary file is still available on disk (useful for warming local SSD/WebP caches).
func (s *Service) SetOnSingleUpload(fn func(asset Asset, file *os.File)) {
	s.onSingleUpload = fn
}

// SetOnVideoUpload registers a hook invoked synchronously after a video upload (single or chunked) succeeds,
// while the local temporary file is still available on disk (e.g. for zero-origin poster frame extraction).
func (s *Service) SetOnVideoUpload(fn func(asset Asset, file *os.File)) {
	s.onVideoUpload = fn
}

func defaultUsageByMediaKind(kind string) string {
	switch kind {
	case "image":
		return "cover"
	case "video":
		return "scene"
	case "audio":
		return "audio"
	default:
		return "file"
	}
}

func (s *Service) Upload(ctx context.Context, req UploadRequest) (Asset, error) {
	req.Project = strings.TrimSpace(req.Project)
	if req.Project == "" {
		req.Project = "default"
	}
	req.Usage = strings.TrimSpace(req.Usage)
	if strings.TrimSpace(req.FileName) == "" {
		return Asset{}, fmt.Errorf("file name is required")
	}

	p := req.OverrideProvider
	if p == nil {
		var ok bool
		p, ok = s.providers[s.defaultProvider]
		if !ok {
			return Asset{}, fmt.Errorf("provider %q: %w", s.defaultProvider, ErrProviderDisabled)
		}
	}

	if req.Prepared == nil || req.Prepared.TmpFile == nil {
		prepared, err := PrepareUpload(req.Reader)
		if err != nil {
			return Asset{}, err
		}
		req.Prepared = prepared
	}
	defer req.Prepared.Cleanup()

	mimeType, mediaKind, err := normalizeAndValidateMIME(req.FileName, req.DeclaredContentType, req.Prepared.Sniff)
	if err != nil {
		return Asset{}, err
	}

	if req.Usage == "" {
		req.Usage = defaultUsageByMediaKind(mediaKind)
	}
	validUsages := map[string]bool{"cover": true, "scene": true, "avatar": true, "audio": true, "file": true}
	if !validUsages[req.Usage] {
		return Asset{}, fmt.Errorf("usage must be one of: cover, scene, avatar, audio, file")
	}

	if err := validateUploadSize(req.Prepared.TmpFile, mimeType, mediaKind, req.Prepared.SizeBytes); err != nil {
		return Asset{}, err
	}
	return s.finishUpload(ctx, p, req, mimeType, mediaKind)
}

// DecodeImageConfig checks dimensions before allocating a full image, including for cached originals.
func DecodeImageConfig(r io.Reader) (image.Config, error) {
	cfg, _, err := image.DecodeConfig(r)
	if err != nil {
		return image.Config{}, err
	}
	if cfg.Width > maxImageSide || cfg.Height > maxImageSide || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return image.Config{}, fmt.Errorf("image dimensions exceed limit (%dx%d): %w", cfg.Width, cfg.Height, ErrFileTooLarge)
	}
	return cfg, nil
}

func validateUploadSize(tmpFile *os.File, mimeType, mediaKind string, sizeBytes int64) error {
	if mediaKind == "image" {
		if mimeType != "image/svg+xml" && sizeBytes < minImageSizeBytes {
			return fmt.Errorf("image file too small (%d bytes, min %d bytes required), empty or 1x1 dummy placeholders are rejected: %w", sizeBytes, minImageSizeBytes, ErrInvalidFileType)
		}
		if sizeBytes > maxImageSizeBytes {
			return fmt.Errorf("image exceeds %d bytes: %w", maxImageSizeBytes, ErrFileTooLarge)
		}

		// Read from byte zero regardless of the writer's offset. Unsupported formats pass through without decoding.
		cfg, err := DecodeImageConfig(io.NewSectionReader(tmpFile, 0, sizeBytes))
		if errors.Is(err, ErrFileTooLarge) {
			return err
		}
		if err == nil && cfg.Width <= 1 && cfg.Height <= 1 {
			return fmt.Errorf("image dimensions too small (%dx%d), 1x1 dummy placeholders are rejected: %w", cfg.Width, cfg.Height, ErrInvalidFileType)
		}
	}
	if mediaKind == "video" && sizeBytes > maxVideoSizeBytes {
		return fmt.Errorf("video exceeds %d bytes: %w", maxVideoSizeBytes, ErrFileTooLarge)
	}
	if mediaKind == "audio" && sizeBytes > maxAudioSizeBytes {
		return fmt.Errorf("audio exceeds %d bytes: %w", maxAudioSizeBytes, ErrFileTooLarge)
	}
	if mediaKind == "file" && sizeBytes > maxFileSizeBytes {
		return fmt.Errorf("file exceeds %d bytes: %w", maxFileSizeBytes, ErrFileTooLarge)
	}

	return nil
}

// finishUpload uses the final cover bytes for deduplication. The caller owns the original file.
func (s *Service) finishUpload(ctx context.Context, p provider.StorageProvider, req UploadRequest, mimeType, mediaKind string) (Asset, error) {
	tmpFile, sizeBytes, shaHex := req.Prepared.TmpFile, req.Prepared.SizeBytes, req.Prepared.SHA256
	// Auto-resize static cover images to <= 720px width before SHA-256 dedup and upload
	if mediaKind == "image" && req.Usage == "cover" && !req.SkipResize {
		if resizedFile, newMIME, newSize, newSHA, replaced, rErr := maybeResizeCover(tmpFile, mimeType, sizeBytes); rErr != nil {
			if errors.Is(rErr, ErrFileTooLarge) {
				return Asset{}, rErr
			}
			log.Printf("cover resize failed, using original image: %v", rErr)
		} else if replaced {
			defer os.Remove(resizedFile.Name())
			defer resizedFile.Close()
			tmpFile = resizedFile
			mimeType = newMIME
			sizeBytes = newSize
			shaHex = newSHA
		}
	}

	// Check if file already exists in active assets (Soft Deduplication - Scheme B)
	if existingAsset, err := s.repo.GetActiveBySHA256(ctx, shaHex); err == nil {
		assetID := req.ID
		if assetID == "" {
			assetID = newUUID()
		}
		ext := extByMIME(mimeType)
		publicURL := fmt.Sprintf("/media/%s%s", assetID, ext)

		// Create metadata (and replicated chunk records if chunked) atomically
		var newChunks []Chunk
		if existingAsset.IsChunked {
			chunks, err := s.repo.GetChunks(ctx, existingAsset.ID)
			if err != nil {
				return Asset{}, fmt.Errorf("duplicate asset get chunks failed: %w", err)
			}
			newChunks = make([]Chunk, len(chunks))
			for i, c := range chunks {
				newChunks[i] = Chunk{
					AssetID:     assetID,
					ChunkIndex:  c.ChunkIndex,
					ChunkFileID: c.ChunkFileID,
				}
			}
		}
		asset, err := s.repo.CreateAssetWithChunks(ctx, CreateAssetInput{
			ID:                   assetID,
			Provider:             existingAsset.Provider,
			ProviderFileID:       existingAsset.ProviderFileID,
			ProviderBucketOrChat: existingAsset.ProviderBucketOrChat,
			PublicURL:            publicURL,
			MIMEType:             mimeType,
			SizeBytes:            sizeBytes,
			SHA256:               &shaHex,
			Project:              strings.TrimSpace(req.Project),
			Usage:                req.Usage,
			IsChunked:            existingAsset.IsChunked,
		}, newChunks)
		if err != nil {
			return Asset{}, fmt.Errorf("duplicate asset metadata creation failed: %w", err)
		}

		return asset, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Asset{}, fmt.Errorf("lookup duplicate asset: %w", err)
	}

	// Apply MP4 faststart (move moov atom to file head) only within safe memory budget
	if mediaKind == "video" && mimeType == "video/mp4" {
		if fsFile, newSize, newSHA, replaced, err := maybeFastStartMP4(tmpFile, sizeBytes); err != nil {
			log.Printf("mp4 faststart failed, using original file: %v", err)
		} else if replaced {
			defer os.Remove(fsFile.Name())
			defer fsFile.Close()
			tmpFile = fsFile
			sizeBytes = newSize
			shaHex = newSHA
		}
	}

	// Check if chunking is needed (auto-chunk any file exceeding chunk size to stay under Telegram 20MB getFile limit)
	if sizeBytes <= chunkSize {
		return s.uploadSingle(ctx, p, tmpFile, req, mimeType, sizeBytes, shaHex)
	}

	// Chunked upload for large files/videos
	return s.uploadChunked(ctx, p, tmpFile, req, mimeType, sizeBytes, shaHex)
}

// uploadSingle handles normal single-file upload
func (s *Service) uploadSingle(ctx context.Context, p provider.StorageProvider, tmpFile *os.File, req UploadRequest, mimeType string, sizeBytes int64, shaHex string) (Asset, error) {
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return Asset{}, fmt.Errorf("rewind temp file: %w", err)
	}

	upResult, err := p.Upload(ctx, provider.UploadInput{
		FileName: req.FileName,
		MIMEType: mimeType,
		Reader:   tmpFile,
	})
	if err != nil {
		return Asset{}, fmt.Errorf("upload to provider %q failed: %w", p.Name(), err)
	}

	assetID := req.ID
	if assetID == "" {
		assetID = newUUID()
	}
	ext := extByMIME(mimeType)
	publicURL := fmt.Sprintf("/media/%s%s", assetID, ext)

	sha := shaHex
	asset, err := s.repo.Create(ctx, CreateAssetInput{
		ID:                   assetID,
		Provider:             p.Name(),
		ProviderFileID:       upResult.ProviderFileID,
		ProviderBucketOrChat: upResult.ProviderBucketOrChat,
		PublicURL:            publicURL,
		MIMEType:             mimeType,
		SizeBytes:            sizeBytes,
		SHA256:               &sha,
		Project:              strings.TrimSpace(req.Project),
		Usage:                req.Usage,
		IsChunked:            false,
	})
	if err != nil {
		return Asset{}, fmt.Errorf("save media metadata failed: %w", err)
	}

	if s.onSingleUpload != nil && sizeBytes > 0 && sizeBytes <= 20*1024*1024 {
		if _, seekErr := tmpFile.Seek(0, io.SeekStart); seekErr == nil {
			s.onSingleUpload(asset, tmpFile)
		}
	}
	if s.onVideoUpload != nil && strings.HasPrefix(strings.ToLower(mimeType), "video/") {
		s.onVideoUpload(asset, tmpFile)
	}

	return asset, nil
}

// uploadChunked handles chunked upload for large videos
func (s *Service) uploadChunked(ctx context.Context, p provider.StorageProvider, tmpFile *os.File, req UploadRequest, mimeType string, sizeBytes int64, shaHex string) (Asset, error) {
	chunkCount := int((sizeBytes + chunkSize - 1) / chunkSize)
	chunks := make([]Chunk, chunkCount)

	concurrency := s.uploadConcurrency
	if concurrency <= 0 {
		concurrency = 3
	}
	if concurrency > chunkCount {
		concurrency = chunkCount
	}

	type chunkTask struct {
		index int
	}
	type chunkResult struct {
		index                int
		chunkFileID          string
		providerBucketOrChat *string
		err                  error
	}

	taskCh := make(chan chunkTask, chunkCount)
	resCh := make(chan chunkResult, chunkCount)

	for i := 0; i < chunkCount; i++ {
		taskCh <- chunkTask{index: i}
	}
	close(taskCh)

	var wg sync.WaitGroup
	var completedCount atomic.Int32
	ctxWorker, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()

	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				select {
				case <-ctxWorker.Done():
					resCh <- chunkResult{index: task.index, err: ctxWorker.Err()}
					return
				default:
				}

				start := int64(task.index) * chunkSize
				currentChunkSize := chunkSize
				if start+currentChunkSize > sizeBytes {
					currentChunkSize = sizeBytes - start
				}

				// Providers own retries and can rewind the section reader.
				upResult, uploadErr := p.Upload(ctxWorker, provider.UploadInput{
					FileName: fmt.Sprintf("%s.chunk%d", req.FileName, task.index),
					MIMEType: mimeType,
					Reader:   io.NewSectionReader(tmpFile, start, currentChunkSize),
				})
				if uploadErr != nil {
					resCh <- chunkResult{index: task.index, err: uploadErr}
					cancelWorker()
					return
				}

				if req.onChunkProgress != nil {
					req.onChunkProgress(int(completedCount.Add(1)), chunkCount)
				}

				resCh <- chunkResult{
					index:                task.index,
					chunkFileID:          upResult.ProviderFileID,
					providerBucketOrChat: upResult.ProviderBucketOrChat,
				}
			}
		}()
	}

	wg.Wait()
	close(resCh)

	var firstErr error
	var providerBucketOrChat *string

	for res := range resCh {
		if res.err != nil && (firstErr == nil || errors.Is(firstErr, context.Canceled)) {
			firstErr = res.err
		}
		if res.err == nil {
			chunks[res.index] = Chunk{
				ChunkIndex:  res.index,
				ChunkFileID: res.chunkFileID,
			}
			if providerBucketOrChat == nil && res.providerBucketOrChat != nil {
				providerBucketOrChat = res.providerBucketOrChat
			}
		}
	}

	if firstErr != nil {
		return Asset{}, fmt.Errorf("chunked upload failed: %w", firstErr)
	}

	assetID := req.ID
	if assetID == "" {
		assetID = newUUID()
	}
	ext := extByMIME(mimeType)
	publicURL := fmt.Sprintf("/media/%s%s", assetID, ext)

	// Set assetID on chunks and persist asset + chunks atomically
	for i := range chunks {
		chunks[i].AssetID = assetID
	}
	sha := shaHex
	asset, err := s.repo.CreateAssetWithChunks(ctx, CreateAssetInput{
		ID:                   assetID,
		Provider:             p.Name(),
		ProviderFileID:       "",
		ProviderBucketOrChat: providerBucketOrChat,
		PublicURL:            publicURL,
		MIMEType:             mimeType,
		SizeBytes:            sizeBytes,
		SHA256:               &sha,
		Project:              strings.TrimSpace(req.Project),
		Usage:                req.Usage,
		IsChunked:            true,
	}, chunks)
	if err != nil {
		return Asset{}, fmt.Errorf("save media metadata and chunks failed: %w", err)
	}

	if s.onVideoUpload != nil && strings.HasPrefix(strings.ToLower(mimeType), "video/") {
		s.onVideoUpload(asset, tmpFile)
	}

	return asset, nil
}

func (s *Service) GetMeta(ctx context.Context, id string) (Asset, error) {
	now := time.Now()
	s.cacheMu.RLock()
	if entry, ok := s.assetCache[id]; ok && now.Before(entry.expiresAt) {
		s.cacheMu.RUnlock()
		return entry.asset, nil
	}
	s.cacheMu.RUnlock()

	asset, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return Asset{}, err
	}
	if asset.Status == StatusActive {
		s.cacheMu.Lock()
		if len(s.assetCache) > 4096 {
			s.assetCache = make(map[string]cachedAssetEntry)
		}
		s.assetCache[id] = cachedAssetEntry{
			asset:     asset,
			expiresAt: now.Add(metaCacheTTL),
		}
		s.cacheMu.Unlock()
	}
	return asset, nil
}

func (s *Service) getChunksCached(ctx context.Context, id string) ([]Chunk, error) {
	now := time.Now()
	s.cacheMu.RLock()
	if entry, ok := s.chunksCache[id]; ok && now.Before(entry.expiresAt) {
		s.cacheMu.RUnlock()
		return entry.chunks, nil
	}
	s.cacheMu.RUnlock()

	chunks, err := s.repo.GetChunks(ctx, id)
	if err != nil {
		return nil, err
	}
	s.cacheMu.Lock()
	if len(s.chunksCache) > 2048 {
		s.chunksCache = make(map[string]cachedChunksEntry)
	}
	s.chunksCache[id] = cachedChunksEntry{
		chunks:    chunks,
		expiresAt: now.Add(metaCacheTTL),
	}
	s.cacheMu.Unlock()
	return chunks, nil
}

func (s *Service) resolveAccessCached(ctx context.Context, p provider.StorageProvider, fileID string, bucketOrChat *string, isOverride bool) (provider.AccessResult, error) {
	if !isOverride {
		cacheKey := p.Name() + ":" + fileID
		now := time.Now()
		s.cacheMu.RLock()
		if entry, ok := s.accessCache[cacheKey]; ok && now.Before(entry.expiresAt) {
			s.cacheMu.RUnlock()
			return entry.result, nil
		}
		s.cacheMu.RUnlock()

		res, err := p.GetAccess(ctx, fileID, bucketOrChat)
		if err != nil {
			return provider.AccessResult{}, err
		}
		s.cacheMu.Lock()
		if len(s.accessCache) > 8192 {
			s.accessCache = make(map[string]cachedAccessEntry)
		}
		s.accessCache[cacheKey] = cachedAccessEntry{
			result:    res,
			expiresAt: time.Now().Add(accessCacheTTL),
		}
		s.cacheMu.Unlock()
		return res, nil
	}
	return p.GetAccess(ctx, fileID, bucketOrChat)
}

func (s *Service) invalidateAssetCache(id string) {
	s.cacheMu.Lock()
	delete(s.assetCache, id)
	delete(s.chunksCache, id)
	s.cacheMu.Unlock()
}

// GetS3Object retrieves a persisted (bucket, key) -> assetID mapping when supported by the repository.
func (s *Service) GetS3Object(ctx context.Context, bucket, key string) (string, error) {
	store, ok := s.repo.(S3ObjectStore)
	if !ok {
		return "", ErrNotFound
	}
	return store.GetS3Object(ctx, bucket, key)
}

// UpsertS3Object persists a (bucket, key) -> assetID mapping when supported by the repository.
func (s *Service) UpsertS3Object(ctx context.Context, bucket, key, assetID string) error {
	store, ok := s.repo.(S3ObjectStore)
	if !ok {
		return nil
	}
	return store.UpsertS3Object(ctx, bucket, key, assetID)
}

// DeleteS3Object deletes a persisted (bucket, key) mapping when supported by the repository.
func (s *Service) DeleteS3Object(ctx context.Context, bucket, key string) error {
	store, ok := s.repo.(S3ObjectStore)
	if !ok {
		return nil
	}
	return store.DeleteS3Object(ctx, bucket, key)
}

func (s *Service) List(ctx context.Context, filter ListFilter) ([]Asset, int, error) {
	if filter.Limit <= 0 {
		filter.Limit = 20
	}
	if filter.Limit > 500 {
		filter.Limit = 500
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}

	assets, err := s.repo.List(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.repo.Count(ctx, filter)
	if err != nil {
		return nil, 0, err
	}

	return assets, total, nil
}

func (s *Service) GetStats(ctx context.Context, filter ListFilter) (MediaStats, error) {
	return s.repo.GetStats(ctx, filter)
}

func (s *Service) GetProjects(ctx context.Context, onlyPublic bool, privateRules []string, allowedProjects []string) ([]string, error) {
	return s.repo.GetDistinctProjects(ctx, onlyPublic, privateRules, allowedProjects)
}

func (s *Service) GetUsages(ctx context.Context, onlyPublic bool, privateRules []string) ([]string, error) {
	return s.repo.GetDistinctUsages(ctx, onlyPublic, privateRules)
}

func (s *Service) ResolveAccessURL(ctx context.Context, id string) (string, error) {
	asset, err := s.GetMeta(ctx, id)
	if err != nil {
		return "", err
	}
	if asset.Status != StatusActive {
		return "", ErrNotFound
	}
	if asset.IsChunked {
		return fmt.Sprintf("%s/media/%s", s.publicBaseURL, asset.ID), nil
	}
	p, ok := s.providers[asset.Provider]
	if !ok {
		return "", fmt.Errorf("provider %q: %w", asset.Provider, ErrProviderDisabled)
	}
	result, err := s.resolveAccessCached(ctx, p, asset.ProviderFileID, asset.ProviderBucketOrChat, false)
	if err != nil {
		return "", err
	}
	return result.URL, nil
}

type StreamInfo struct {
	IsChunked    bool                                                                         `json:"isChunked"`
	StreamURL    string                                                                       `json:"streamUrl,omitempty"`
	Headers      map[string]string                                                            `json:"headers,omitempty"`
	TotalBytes   int64                                                                        `json:"totalBytes"`
	MIMEType     string                                                                       `json:"mimeType"`
	ChunkCount   int                                                                          `json:"chunkCount,omitempty"`
	ChunkURLs    []string                                                                     `json:"chunkUrls,omitempty"`
	ChunkSize    int64                                                                        `json:"chunkSize,omitempty"`
	ResolveChunk func(ctx context.Context, chunkIndex int) (string, map[string]string, error) `json:"-"`
}

// StreamAsset returns stream info and an on-demand chunk URL resolver for an asset.
// By resolving chunk URLs lazily per requested byte range and caching them in memory,
// video Range requests only touch the exact chunks needed (1 chunk instead of N).
func (s *Service) StreamAsset(ctx context.Context, id string, overrideProvider provider.StorageProvider) (StreamInfo, error) {
	asset, err := s.GetMeta(ctx, id)
	if err != nil {
		return StreamInfo{}, err
	}
	if asset.Status != StatusActive {
		return StreamInfo{}, ErrNotFound
	}

	isOverride := overrideProvider != nil
	p := overrideProvider
	if p == nil {
		var ok bool
		p, ok = s.providers[asset.Provider]
		if !ok {
			return StreamInfo{}, fmt.Errorf("provider %q: %w", asset.Provider, ErrProviderDisabled)
		}
	}

	if !asset.IsChunked {
		result, err := s.resolveAccessCached(ctx, p, asset.ProviderFileID, asset.ProviderBucketOrChat, isOverride)
		if err != nil {
			return StreamInfo{}, err
		}
		var headers map[string]string
		if len(result.Header) > 0 {
			headers = make(map[string]string)
			for k, vs := range result.Header {
				if len(vs) > 0 {
					headers[k] = vs[0]
				}
			}
		}
		return StreamInfo{
			IsChunked:  false,
			StreamURL:  result.URL,
			Headers:    headers,
			TotalBytes: asset.SizeBytes,
			MIMEType:   asset.MIMEType,
		}, nil
	}

	// Chunked file - fetch chunk records (cached) and provide lazy per-chunk resolver
	chunks, err := s.getChunksCached(ctx, id)
	if err != nil {
		return StreamInfo{}, fmt.Errorf("get chunks: %w", err)
	}

	bucketOrChat := asset.ProviderBucketOrChat
	resolveChunk := func(reqCtx context.Context, chunkIndex int) (string, map[string]string, error) {
		if chunkIndex < 0 || chunkIndex >= len(chunks) {
			return "", nil, fmt.Errorf("chunk index %d out of bounds [0, %d)", chunkIndex, len(chunks))
		}
		cr, err := s.resolveAccessCached(reqCtx, p, chunks[chunkIndex].ChunkFileID, bucketOrChat, isOverride)
		if err != nil {
			return "", nil, err
		}
		var hdrs map[string]string
		if len(cr.Header) > 0 {
			hdrs = make(map[string]string, len(cr.Header))
			for k, vs := range cr.Header {
				if len(vs) > 0 {
					hdrs[k] = vs[0]
				}
			}
		}
		return cr.URL, hdrs, nil
	}

	return StreamInfo{
		IsChunked:    true,
		TotalBytes:   asset.SizeBytes,
		MIMEType:     asset.MIMEType,
		ChunkCount:   len(chunks),
		ChunkSize:    deduceChunkSize(asset.SizeBytes, len(chunks)),
		ResolveChunk: resolveChunk,
	}, nil
}

func (s *Service) Delete(ctx context.Context, id string, overrideProvider provider.StorageProvider) (Asset, error) {
	asset, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return Asset{}, err
	}
	if asset.Status == StatusDeleted {
		return asset, nil
	}

	p := overrideProvider
	if p == nil {
		var ok bool
		p, ok = s.providers[asset.Provider]
		if !ok {
			return Asset{}, fmt.Errorf("provider %q: %w", asset.Provider, ErrProviderDisabled)
		}
	}

	// Check if this physical storage file is shared by other active assets (reference count check)
	skipPhysicalDelete := false
	if asset.SHA256 != nil {
		count, err := s.repo.CountActiveBySHA256(ctx, *asset.SHA256)
		if err != nil {
			return Asset{}, fmt.Errorf("count active asset references: %w", err)
		}
		skipPhysicalDelete = count > 1
	}

	if asset.IsChunked {
		if !skipPhysicalDelete {
			chunks, err := s.repo.GetChunks(ctx, id)
			if err != nil {
				return Asset{}, fmt.Errorf("get chunks for delete: %w", err)
			}
			for _, c := range chunks {
				if err := p.Delete(ctx, c.ChunkFileID, asset.ProviderBucketOrChat); err != nil {
					return Asset{}, fmt.Errorf("delete chunk from provider %q failed: %w", p.Name(), err)
				}
			}
		}
		s.invalidateAssetCache(id)
		return s.repo.DeleteAssetWithChunks(ctx, id)
	}

	if !skipPhysicalDelete {
		if err := p.Delete(ctx, asset.ProviderFileID, asset.ProviderBucketOrChat); err != nil {
			return Asset{}, fmt.Errorf("delete from provider %q failed: %w", p.Name(), err)
		}
	}

	s.invalidateAssetCache(id)
	return s.repo.MarkDeleted(ctx, id)
}

func (s *Service) cleanupExpiredSessionsLocked() {
	now := time.Now()
	for id, sess := range s.uploadSessions {
		if now.Sub(sess.createdAt) > sessionExpireTTL {
			sess.mu.Lock()
			if sess.status == UploadStatusProcessing {
				sess.mu.Unlock()
				continue
			}
			tmp := sess.tmpFile
			sess.tmpFile = nil
			sess.mu.Unlock()
			if tmp != nil {
				_ = tmp.Close()
				_ = os.Remove(tmp.Name())
			}
			delete(s.uploadSessions, id)
		}
	}
}

// TryDedupBySHA256 checks if an active asset with the given SHA-256 already exists
// and creates a soft-deduplicated metadata alias pointing to the same storage object.
func (s *Service) TryDedupBySHA256(ctx context.Context, shaHex, project, usage string) (Asset, bool, error) {
	shaHex = strings.ToLower(strings.TrimSpace(shaHex))
	if len(shaHex) != 64 {
		return Asset{}, false, nil
	}
	existingAsset, err := s.repo.GetActiveBySHA256(ctx, shaHex)
	if errors.Is(err, ErrNotFound) {
		return Asset{}, false, nil
	}
	if err != nil {
		return Asset{}, false, fmt.Errorf("lookup duplicate asset: %w", err)
	}

	project = strings.TrimSpace(project)
	if project == "" {
		project = "default"
	}
	usage = strings.TrimSpace(usage)
	if usage == "" {
		if strings.HasPrefix(existingAsset.MIMEType, "image/") {
			usage = "cover"
		} else if strings.HasPrefix(existingAsset.MIMEType, "video/") {
			usage = "scene"
		} else if strings.HasPrefix(existingAsset.MIMEType, "audio/") {
			usage = "audio"
		} else {
			usage = "file"
		}
	}
	validUsages := map[string]bool{"cover": true, "scene": true, "avatar": true, "audio": true, "file": true}
	if !validUsages[usage] {
		return Asset{}, false, fmt.Errorf("usage must be one of: cover, scene, avatar, audio, file")
	}

	assetID := newUUID()
	ext := extByMIME(existingAsset.MIMEType)
	publicURL := fmt.Sprintf("/media/%s%s", assetID, ext)
	var newChunks []Chunk
	if existingAsset.IsChunked {
		chunks, err := s.repo.GetChunks(ctx, existingAsset.ID)
		if err != nil {
			return Asset{}, false, fmt.Errorf("duplicate asset get chunks failed: %w", err)
		}
		newChunks = make([]Chunk, len(chunks))
		for i, c := range chunks {
			newChunks[i] = Chunk{
				AssetID:     assetID,
				ChunkIndex:  c.ChunkIndex,
				ChunkFileID: c.ChunkFileID,
			}
		}
	}
	asset, err := s.repo.CreateAssetWithChunks(ctx, CreateAssetInput{
		ID:                   assetID,
		Provider:             existingAsset.Provider,
		ProviderFileID:       existingAsset.ProviderFileID,
		ProviderBucketOrChat: existingAsset.ProviderBucketOrChat,
		PublicURL:            publicURL,
		MIMEType:             existingAsset.MIMEType,
		SizeBytes:            existingAsset.SizeBytes,
		SHA256:               &shaHex,
		Project:              project,
		Usage:                usage,
		IsChunked:            existingAsset.IsChunked,
	}, newChunks)
	if err != nil {
		return Asset{}, false, fmt.Errorf("duplicate asset metadata creation failed: %w", err)
	}
	return asset, true, nil
}

func (s *Service) InitChunkedUpload(ctx context.Context, in InitUploadInput) (InitUploadOutput, error) {
	project := strings.TrimSpace(in.Project)
	if project == "" {
		project = "default"
	}
	usage := strings.TrimSpace(in.Usage)
	if usage == "" {
		mime, kind, _ := normalizeAndValidateMIME(in.FileName, in.DeclaredMIMEType, nil)
		if kind != "" {
			usage = defaultUsageByMediaKind(kind)
		} else if strings.HasPrefix(mime, "video/") {
			usage = "scene"
		} else if strings.HasPrefix(mime, "audio/") {
			usage = "audio"
		} else if strings.HasPrefix(mime, "image/") {
			usage = "cover"
		} else {
			usage = "file"
		}
	}
	validUsages := map[string]bool{"cover": true, "scene": true, "avatar": true, "audio": true, "file": true}
	if !validUsages[usage] {
		return InitUploadOutput{}, fmt.Errorf("usage must be one of: cover, scene, avatar, audio, file")
	}
	fileName := strings.TrimSpace(in.FileName)
	if fileName == "" {
		return InitUploadOutput{}, fmt.Errorf("file name is required")
	}
	if in.SizeBytes <= 0 {
		return InitUploadOutput{}, fmt.Errorf("sizeBytes must be positive")
	}
	if in.SizeBytes > maxVideoSizeBytes {
		return InitUploadOutput{}, fmt.Errorf("file exceeds %d bytes: %w", maxVideoSizeBytes, ErrFileTooLarge)
	}

	// A cover's client hash describes the original, not the resized object.
	if usage != "cover" || in.SkipResize {
		if asset, hit, err := s.TryDedupBySHA256(ctx, in.SHA256, project, usage); err != nil {
			return InitUploadOutput{}, err
		} else if hit {
			return InitUploadOutput{Duplicated: true, Asset: &asset}, nil
		}
	}

	tmpFile, err := os.CreateTemp(s.tempDir, "media-session-*")
	if err != nil {
		return InitUploadOutput{}, fmt.Errorf("create upload session file: %w", err)
	}

	totalChunks := int((in.SizeBytes + clientChunkSize - 1) / clientChunkSize)
	if totalChunks <= 0 {
		totalChunks = 1
	}

	uploadID := newUUID()
	expectedSHA := strings.ToLower(strings.TrimSpace(in.SHA256))
	if len(expectedSHA) != 64 {
		expectedSHA = ""
	}
	sess := &uploadSession{
		id:              uploadID,
		project:         project,
		usage:           usage,
		fileName:        fileName,
		declaredMIME:    in.DeclaredMIMEType,
		expectedSHA256:  expectedSHA,
		SkipResize:      in.SkipResize,
		sizeBytes:       in.SizeBytes,
		clientChunkSize: clientChunkSize,
		totalChunks:     totalChunks,
		tmpFile:         tmpFile,
		received:        make(map[int]bool, totalChunks),
		status:          UploadStatusUploading,
		createdAt:       time.Now(),
	}

	s.sessionsMu.Lock()
	s.cleanupExpiredSessionsLocked()
	s.uploadSessions[uploadID] = sess
	s.sessionsMu.Unlock()

	return InitUploadOutput{
		Duplicated:  false,
		UploadID:    uploadID,
		ChunkSize:   clientChunkSize,
		TotalChunks: totalChunks,
	}, nil
}

func (s *Service) WriteUploadChunk(_ context.Context, uploadID string, chunkIndex int, src io.Reader) (int, int, error) {
	s.sessionsMu.Lock()
	sess, ok := s.uploadSessions[uploadID]
	s.sessionsMu.Unlock()
	if !ok {
		return 0, 0, ErrUploadSessionNotFound
	}

	if chunkIndex < 0 || chunkIndex >= sess.totalChunks {
		return 0, 0, fmt.Errorf("chunkIndex %d out of range [0, %d)", chunkIndex, sess.totalChunks)
	}

	effChunkSize := sess.clientChunkSize
	if effChunkSize <= 0 {
		effChunkSize = chunkSize
	}
	startOffset := int64(chunkIndex) * effChunkSize
	expectedSize := effChunkSize
	if startOffset+expectedSize > sess.sizeBytes {
		expectedSize = sess.sizeBytes - startOffset
	}

	// Stage incoming chunk into an isolated temp file so failed/short/concurrent writes never corrupt committed data.
	chunkTmp, err := os.CreateTemp(s.tempDir, "media-chunk-*")
	if err != nil {
		return 0, 0, fmt.Errorf("create chunk temp file: %w", err)
	}
	defer func() {
		_ = chunkTmp.Close()
		_ = os.Remove(chunkTmp.Name())
	}()

	buf := make([]byte, 256*1024)
	var written int64
	var sniffHead []byte
	singleHasher := sha256.New()
	isSingleChunk := sess.totalChunks == 1 && chunkIndex == 0

	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if written+int64(n) > expectedSize {
				return 0, 0, ErrFileTooLarge
			}
			if chunkIndex == 0 && len(sniffHead) < 512 {
				need := 512 - len(sniffHead)
				if need > n {
					need = n
				}
				sniffHead = append(sniffHead, buf[:need]...)
			}
			if isSingleChunk {
				_, _ = singleHasher.Write(buf[:n])
			}
			if _, wErr := chunkTmp.Write(buf[:n]); wErr != nil {
				return 0, 0, fmt.Errorf("write staged chunk: %w", wErr)
			}
			written += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, 0, fmt.Errorf("read chunk stream: %w", readErr)
		}
	}

	if written != expectedSize {
		return 0, 0, fmt.Errorf("incomplete chunk %d: got %d bytes, expected %d bytes", chunkIndex, written, expectedSize)
	}

	if _, err := chunkTmp.Seek(0, io.SeekStart); err != nil {
		return 0, 0, fmt.Errorf("rewind staged chunk: %w", err)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.completing || sess.tmpFile == nil || (sess.status != "" && sess.status != UploadStatusUploading) {
		return 0, 0, fmt.Errorf("upload session %s is already completing or closed", uploadID)
	}

	var offset int64
	for {
		n, readErr := chunkTmp.Read(buf)
		if n > 0 {
			if _, wErr := sess.tmpFile.WriteAt(buf[:n], startOffset+offset); wErr != nil {
				return 0, 0, fmt.Errorf("commit chunk at offset: %w", wErr)
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, 0, fmt.Errorf("read staged chunk: %w", readErr)
		}
	}
	if offset != expectedSize {
		return 0, 0, fmt.Errorf("commit chunk %d short write: %d/%d", chunkIndex, offset, expectedSize)
	}

	if chunkIndex == 0 && len(sniffHead) > 0 {
		sess.sniff = sniffHead
	}
	if isSingleChunk && written == sess.sizeBytes {
		sess.singleChunkSHA = hex.EncodeToString(singleHasher.Sum(nil))
	}
	sess.received[chunkIndex] = true
	return len(sess.received), sess.totalChunks, nil
}

func snapshotSessionStatus(sess *uploadSession) UploadSessionStatus {
	var assetCopy *Asset
	if sess.asset != nil {
		c := *sess.asset
		assetCopy = &c
	}
	status := sess.status
	if status == "" {
		status = UploadStatusUploading
	}
	return UploadSessionStatus{
		UploadID:           sess.id,
		Status:             status,
		ReceivedChunks:     len(sess.received),
		TotalChunks:        sess.totalChunks,
		StorageChunksDone:  sess.storageChunksDone,
		StorageChunksTotal: sess.storageChunksTotal,
		Asset:              assetCopy,
		Error:              sess.errMsg,
	}
}

// GetUploadSessionStatus returns the current state and storage sync progress of an upload session.
func (s *Service) GetUploadSessionStatus(uploadID string) (UploadSessionStatus, error) {
	s.sessionsMu.Lock()
	sess, ok := s.uploadSessions[uploadID]
	s.sessionsMu.Unlock()
	if !ok {
		return UploadSessionStatus{}, ErrUploadSessionNotFound
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return snapshotSessionStatus(sess), nil
}

// StartCompleteChunkedUpload transitions a complete upload session into detached background processing
// so client disconnects, mobile screen locks, or proxy timeouts (e.g. Cloudflare 100s) cannot abort it.
func (s *Service) StartCompleteChunkedUpload(uploadID string, overrideProvider provider.StorageProvider) (UploadSessionStatus, error) {
	s.sessionsMu.Lock()
	sess, ok := s.uploadSessions[uploadID]
	s.sessionsMu.Unlock()
	if !ok {
		return UploadSessionStatus{}, ErrUploadSessionNotFound
	}

	sess.mu.Lock()
	if sess.status == UploadStatusCompleted || sess.status == UploadStatusProcessing ||
		(sess.status == UploadStatusFailed && sess.tmpFile == nil) {
		snap := snapshotSessionStatus(sess)
		sess.mu.Unlock()
		return snap, nil
	}
	if sess.completing {
		snap := snapshotSessionStatus(sess)
		sess.mu.Unlock()
		return snap, nil
	}
	if len(sess.received) < sess.totalChunks {
		received := len(sess.received)
		total := sess.totalChunks
		sess.mu.Unlock()
		return UploadSessionStatus{}, fmt.Errorf("upload incomplete: received %d/%d chunks", received, total)
	}
	for i := 0; i < sess.totalChunks; i++ {
		if !sess.received[i] {
			received := len(sess.received)
			total := sess.totalChunks
			sess.mu.Unlock()
			return UploadSessionStatus{}, fmt.Errorf("upload incomplete: missing chunk %d (%d/%d received)", i, received, total)
		}
	}

	storageTotal := int((sess.sizeBytes + chunkSize - 1) / chunkSize)
	if storageTotal <= 0 {
		storageTotal = 1
	}
	sess.completing = true
	sess.status = UploadStatusProcessing
	sess.storageChunksDone = 0
	sess.storageChunksTotal = storageTotal
	sess.errMsg = ""
	snap := snapshotSessionStatus(sess)
	sess.mu.Unlock()

	go func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		asset, err := s.completeSessionLocked(bgCtx, sess, overrideProvider, true)
		sess.mu.Lock()
		defer sess.mu.Unlock()
		sess.completing = false
		if err != nil {
			sess.status = UploadStatusFailed
			sess.errMsg = err.Error()
			return
		}
		assetCopy := asset
		sess.asset = &assetCopy
		sess.status = UploadStatusCompleted
		if sess.storageChunksTotal > 0 {
			sess.storageChunksDone = sess.storageChunksTotal
		}
		// Keep session status entry in memory (temp file already closed/removed) until TTL for polling idempotency.
	}()

	return snap, nil
}

func (s *Service) CompleteChunkedUpload(ctx context.Context, uploadID string, overrideProvider provider.StorageProvider) (Asset, error) {
	s.sessionsMu.Lock()
	sess, ok := s.uploadSessions[uploadID]
	s.sessionsMu.Unlock()
	if !ok {
		return Asset{}, ErrUploadSessionNotFound
	}

	sess.mu.Lock()
	if sess.status == UploadStatusCompleted && sess.asset != nil {
		asset := *sess.asset
		sess.mu.Unlock()
		return asset, nil
	}
	if sess.completing {
		sess.mu.Unlock()
		return Asset{}, fmt.Errorf("upload session %s is already completing", uploadID)
	}
	if len(sess.received) < sess.totalChunks {
		received := len(sess.received)
		total := sess.totalChunks
		sess.mu.Unlock()
		return Asset{}, fmt.Errorf("upload incomplete: received %d/%d chunks", received, total)
	}
	for i := 0; i < sess.totalChunks; i++ {
		if !sess.received[i] {
			received := len(sess.received)
			total := sess.totalChunks
			sess.mu.Unlock()
			return Asset{}, fmt.Errorf("upload incomplete: missing chunk %d (%d/%d received)", i, received, total)
		}
	}
	sess.completing = true
	sess.mu.Unlock()

	return s.completeSessionLocked(ctx, sess, overrideProvider, false)
}

func (s *Service) completeSessionLocked(ctx context.Context, sess *uploadSession, overrideProvider provider.StorageProvider, keepStatusOnSuccess bool) (Asset, error) {
	uploadID := sess.id
	sess.mu.Lock()
	tmpFile := sess.tmpFile
	sniff := sess.sniff
	precomputedSHA := sess.singleChunkSHA
	expectedSHA := sess.expectedSHA256
	sess.mu.Unlock()

	if tmpFile == nil {
		return Asset{}, ErrUploadSessionNotFound
	}

	keepSession := true
	defer func() {
		if keepSession {
			sess.mu.Lock()
			sess.completing = false
			sess.mu.Unlock()
			return
		}
		if !keepStatusOnSuccess {
			s.sessionsMu.Lock()
			delete(s.uploadSessions, uploadID)
			s.sessionsMu.Unlock()
		}
		sess.mu.Lock()
		sess.tmpFile = nil
		sess.mu.Unlock()
		_ = tmpFile.Close()
		_ = os.Remove(tmpFile.Name())
	}()

	p := overrideProvider
	if p == nil {
		var okProv bool
		p, okProv = s.providers[s.defaultProvider]
		if !okProv {
			return Asset{}, fmt.Errorf("provider %q: %w", s.defaultProvider, ErrProviderDisabled)
		}
	}

	st, err := tmpFile.Stat()
	if err != nil {
		return Asset{}, fmt.Errorf("stat session file: %w", err)
	}
	sizeBytes := sess.sizeBytes
	if st.Size() != sizeBytes {
		keepSession = false
		return Asset{}, fmt.Errorf("upload size mismatch: got %d bytes, expected %d bytes", st.Size(), sizeBytes)
	}

	mimeType, mediaKind, err := normalizeAndValidateMIME(sess.fileName, sess.declaredMIME, sniff)
	if err != nil {
		keepSession = false
		return Asset{}, err
	}

	if err := validateUploadSize(tmpFile, mimeType, mediaKind, sizeBytes); err != nil {
		keepSession = false
		return Asset{}, err
	}

	shaHex := precomputedSHA
	if shaHex == "" {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return Asset{}, fmt.Errorf("rewind session file: %w", err)
		}
		h := sha256.New()
		if _, err := io.CopyBuffer(h, io.LimitReader(tmpFile, sizeBytes), make([]byte, 256*1024)); err != nil {
			return Asset{}, fmt.Errorf("hash session file: %w", err)
		}
		shaHex = hex.EncodeToString(h.Sum(nil))
	} else {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return Asset{}, fmt.Errorf("rewind session file: %w", err)
		}
	}
	if expectedSHA != "" && !strings.EqualFold(shaHex, expectedSHA) {
		keepSession = false
		return Asset{}, fmt.Errorf("sha256 mismatch: computed %s, expected %s", shaHex, expectedSHA)
	}

	usage := sess.usage
	if usage == "" {
		usage = defaultUsageByMediaKind(mediaKind)
	}

	asset, err := s.finishUpload(ctx, p, UploadRequest{
		Project:             sess.project,
		Usage:               usage,
		FileName:            sess.fileName,
		DeclaredContentType: sess.declaredMIME,
		SkipResize:          sess.SkipResize,
		OverrideProvider:    overrideProvider,
		Prepared:            &PreparedUpload{TmpFile: tmpFile, SizeBytes: sizeBytes, SHA256: shaHex, Sniff: sniff},
		onChunkProgress: func(done, total int) {
			sess.mu.Lock()
			sess.storageChunksDone = done
			sess.storageChunksTotal = total
			sess.mu.Unlock()
		},
	}, mimeType, mediaKind)
	if err != nil {
		// Retain the validated session and temp file on transient/canceled/upstream failures so /complete can retry without re-uploading chunks.
		if errors.Is(err, ErrFileTooLarge) || errors.Is(err, ErrInvalidFileType) {
			keepSession = false
		}
		return Asset{}, err
	}

	keepSession = false
	return asset, nil
}

func persistUpload(src io.Reader) (*os.File, int64, string, []byte, error) {
	tmpFile, err := os.CreateTemp("", "media-upload-*")
	if err != nil {
		return nil, 0, "", nil, fmt.Errorf("create temp file: %w", err)
	}

	h := sha256.New()
	buf := make([]byte, 256*1024)
	sniff := make([]byte, 0, 512)
	var total int64

	const absoluteMax = 2000 * 1024 * 1024

	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			total += int64(n)
			if total > absoluteMax {
				tmpFile.Close()
				_ = os.Remove(tmpFile.Name())
				return nil, 0, "", nil, ErrFileTooLarge
			}
			if len(sniff) < 512 {
				need := 512 - len(sniff)
				if need > n {
					need = n
				}
				sniff = append(sniff, chunk[:need]...)
			}
			if _, err := h.Write(chunk); err != nil {
				tmpFile.Close()
				_ = os.Remove(tmpFile.Name())
				return nil, 0, "", nil, fmt.Errorf("update sha256: %w", err)
			}
			if _, err := tmpFile.Write(chunk); err != nil {
				tmpFile.Close()
				_ = os.Remove(tmpFile.Name())
				return nil, 0, "", nil, fmt.Errorf("write temp file: %w", err)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			tmpFile.Close()
			_ = os.Remove(tmpFile.Name())
			return nil, 0, "", nil, fmt.Errorf("read upload stream: %w", readErr)
		}
	}

	return tmpFile, total, hex.EncodeToString(h.Sum(nil)), sniff, nil
}

func normalizeAndValidateMIME(fileName, declared string, sniff []byte) (mimeType string, mediaKind string, err error) {
	detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(sniff)))
	declared = strings.ToLower(strings.TrimSpace(strings.SplitN(declared, ";", 2)[0]))
	fromExt := mimeByExt(fileName)

	candidates := []string{detected, declared, fromExt}
	for _, c := range candidates {
		if kind := mediaKindByMIME(c); kind != "" {
			return c, kind, nil
		}
	}

	return "", "", ErrInvalidFileType
}

func mimeByExt(fileName string) string {
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".svg":
		return "image/svg+xml"
	case ".avif":
		return "image/avif"
	case ".heic":
		return "image/heic"
	case ".ico":
		return "image/x-icon"
	case ".mp4":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	case ".mkv":
		return "video/x-matroska"
	case ".mp3":
		return "audio/mpeg"
	case ".ogg":
		return "audio/ogg"
	case ".wav":
		return "audio/wav"
	case ".aac":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".m4a":
		return "audio/mp4"
	case ".pdf":
		return "application/pdf"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".doc":
		return "application/msword"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".xls":
		return "application/vnd.ms-excel"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".ppt":
		return "application/vnd.ms-powerpoint"
	case ".csv":
		return "text/csv"
	case ".txt":
		return "text/plain"
	case ".zip":
		return "application/zip"
	case ".rar":
		return "application/x-rar-compressed"
	case ".7z":
		return "application/x-7z-compressed"
	case ".tar":
		return "application/x-tar"
	case ".gz":
		return "application/gzip"
	case ".json":
		return "application/json"
	case ".yaml", ".yml":
		return "text/yaml"
	default:
		return ""
	}
}

func mediaKindByMIME(m string) string {
	switch m {
	case "image/jpeg", "image/png", "image/webp", "image/gif", "image/svg+xml", "image/avif", "image/heic", "image/x-icon", "image/vnd.microsoft.icon":
		return "image"
	case "video/mp4", "video/webm", "video/quicktime", "video/x-matroska":
		return "video"
	case "audio/mpeg", "audio/ogg", "audio/wav", "audio/aac", "audio/flac", "audio/mp4":
		return "audio"
	case "application/pdf",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/msword",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.ms-excel",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"application/vnd.ms-powerpoint",
		"text/csv",
		"text/plain",
		"application/zip",
		"application/x-rar-compressed",
		"application/x-7z-compressed",
		"application/x-tar",
		"application/gzip",
		"application/json",
		"text/yaml",
		"application/x-yaml":
		return "file"
	default:
		return ""
	}
}

func extByMIME(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/svg+xml":
		return ".svg"
	case "image/avif":
		return ".avif"
	case "image/heic":
		return ".heic"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return ".ico"
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	case "video/x-matroska":
		return ".mkv"
	case "audio/mpeg":
		return ".mp3"
	case "audio/ogg":
		return ".ogg"
	case "audio/wav":
		return ".wav"
	case "audio/aac":
		return ".aac"
	case "audio/flac":
		return ".flac"
	case "audio/mp4":
		return ".m4a"
	case "application/pdf":
		return ".pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return ".docx"
	case "application/msword":
		return ".doc"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return ".xlsx"
	case "application/vnd.ms-excel":
		return ".xls"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return ".pptx"
	case "application/vnd.ms-powerpoint":
		return ".ppt"
	case "text/csv":
		return ".csv"
	case "text/plain":
		return ".txt"
	case "application/zip":
		return ".zip"
	case "application/x-rar-compressed":
		return ".rar"
	case "application/x-7z-compressed":
		return ".7z"
	case "application/x-tar":
		return ".tar"
	case "application/gzip":
		return ".gz"
	case "application/json":
		return ".json"
	case "text/yaml", "application/x-yaml":
		return ".yaml"
	default:
		return ""
	}
}

// isMP4FastStart inspects top-level MP4 boxes without loading the file into memory.
// Returns true if a moov atom appears before mdat.
func isMP4FastStart(f *os.File, size int64) bool {
	var offset int64
	var hdr [16]byte
	for offset+8 <= size {
		if _, err := f.ReadAt(hdr[:8], offset); err != nil {
			return false
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		if boxType == "moov" {
			return true
		}
		if boxType == "mdat" {
			return false
		}
		if boxSize == 1 {
			if offset+16 > size {
				return false
			}
			if _, err := f.ReadAt(hdr[8:16], offset+8); err != nil {
				return false
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
		} else if boxSize == 0 {
			return false
		}
		if boxSize < 8 || boxSize > size-offset {
			return false
		}
		offset += boxSize
	}
	return false
}

// maybeFastStartMP4 moves the moov atom to the file head using streaming ffmpeg (-c copy -movflags +faststart)
// when available (low RAM, works for large MP4s up to 500 MiB), falling back to qt-faststart only <= 32 MiB.
func maybeFastStartMP4(tmpFile *os.File, sizeBytes int64) (*os.File, int64, string, bool, error) {
	if isMP4FastStart(tmpFile, sizeBytes) {
		return tmpFile, sizeBytes, "", false, nil
	}

	var (
		fsFile *os.File
		err    error
	)
	if ffmpegPath, lookErr := exec.LookPath("ffmpeg"); lookErr == nil {
		if sizeBytes > maxFFmpegFastStartMP4SizeBytes {
			log.Printf("mp4 faststart skipped: file size %d bytes exceeds streaming limit %d bytes", sizeBytes, maxFFmpegFastStartMP4SizeBytes)
			return tmpFile, sizeBytes, "", false, nil
		}
		out, cErr := os.CreateTemp(filepath.Dir(tmpFile.Name()), "media-faststart-*")
		if cErr != nil {
			return tmpFile, sizeBytes, "", false, fmt.Errorf("create faststart temp file: %w", cErr)
		}
		outPath := out.Name()
		_ = out.Close()

		remuxCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		cmd := exec.CommandContext(remuxCtx, ffmpegPath,
			"-nostdin", "-v", "error", "-y",
			"-i", tmpFile.Name(),
			"-map", "0:V:0", "-map", "0:a?", "-c", "copy", "-movflags", "+faststart", "-f", "mp4",
			outPath,
		)
		output, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil {
			_ = os.Remove(outPath)
			return tmpFile, sizeBytes, "", false, fmt.Errorf("ffmpeg faststart failed: %w (%s)", runErr, strings.TrimSpace(string(output)))
		}
		fsFile, err = os.Open(outPath)
		if err != nil {
			_ = os.Remove(outPath)
			return tmpFile, sizeBytes, "", false, fmt.Errorf("open faststart output: %w", err)
		}
		if st, sErr := fsFile.Stat(); sErr != nil || st.Size() == 0 {
			_ = fsFile.Close()
			_ = os.Remove(outPath)
			if sErr != nil {
				return tmpFile, sizeBytes, "", false, fmt.Errorf("stat faststart output: %w", sErr)
			}
			return tmpFile, sizeBytes, "", false, fmt.Errorf("ffmpeg faststart produced empty output")
		}
	} else {
		if sizeBytes > maxFastStartMP4SizeBytes {
			log.Printf("mp4 faststart skipped: file size %d bytes exceeds safe in-memory limit %d bytes", sizeBytes, maxFastStartMP4SizeBytes)
			return tmpFile, sizeBytes, "", false, nil
		}
		fsFile, err = fastStartMP4(tmpFile)
		if err != nil {
			return tmpFile, sizeBytes, "", false, err
		}
		if fsFile == tmpFile {
			return tmpFile, sizeBytes, "", false, nil
		}
	}

	if _, err := fsFile.Seek(0, io.SeekStart); err != nil {
		_ = fsFile.Close()
		_ = os.Remove(fsFile.Name())
		return tmpFile, sizeBytes, "", false, fmt.Errorf("seek faststart output: %w", err)
	}
	h := sha256.New()
	newSize, err := io.CopyBuffer(h, fsFile, make([]byte, 256*1024))
	if err != nil {
		_ = fsFile.Close()
		_ = os.Remove(fsFile.Name())
		return tmpFile, sizeBytes, "", false, fmt.Errorf("hash faststart output: %w", err)
	}
	if _, err := fsFile.Seek(0, io.SeekStart); err != nil {
		_ = fsFile.Close()
		_ = os.Remove(fsFile.Name())
		return tmpFile, sizeBytes, "", false, fmt.Errorf("rewind faststart output: %w", err)
	}
	return fsFile, newSize, hex.EncodeToString(h.Sum(nil)), true, nil
}

// fastStartMP4 moves the moov atom to the beginning of an MP4 file for streaming.
// Returns a new temp file with the faststarted data, or the original file if already faststart.
// Caller is responsible for cleaning up both the original and returned temp files.
func fastStartMP4(tmpFile *os.File) (*os.File, error) {
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek: %w", err)
	}

	f, err := qtfaststart.Read(tmpFile)
	if err != nil {
		return nil, fmt.Errorf("parse mp4: %w", err)
	}

	if f.FastStartEnabled() {
		return tmpFile, nil
	}

	if err := f.Convert(false); err != nil {
		return nil, fmt.Errorf("convert: %w", err)
	}

	out, err := os.CreateTemp("", "media-faststart-*")
	if err != nil {
		return nil, fmt.Errorf("create output temp: %w", err)
	}
	if _, err := io.Copy(out, f); err != nil {
		out.Close()
		os.Remove(out.Name())
		return nil, fmt.Errorf("copy faststarted data: %w", err)
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		out.Close()
		os.Remove(out.Name())
		return nil, fmt.Errorf("seek output: %w", err)
	}
	return out, nil
}

func deduceChunkSize(totalSize int64, chunkCount int) int64 {
	if chunkCount <= 1 {
		return totalSize
	}

	standards := []int64{
		15 * 1024 * 1024, // 15MB
		50 * 1024 * 1024, // 50MB
		10 * 1024 * 1024, // 10MB
	}
	for _, s := range standards {
		calculatedChunks := int((totalSize + s - 1) / s)
		if calculatedChunks == chunkCount {
			return s
		}
	}

	return (totalSize + int64(chunkCount) - 1) / int64(chunkCount)
}

const (
	coverMaxWidth       = 720
	coverCompressThresh = 65 * 1024 // Re-encode unresized covers if larger than 65KB
	coverJPEGQuality    = 80
	coverWebPQuality    = 78
)

// isAnimatedWebP inspects RIFF/WEBP bytes for the VP8X animation flag or ANIM chunk.
func isAnimatedWebP(data []byte) bool {
	if len(data) < 16 {
		return false
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return false
	}
	if len(data) >= 21 && string(data[12:16]) == "VP8X" && (data[20]&0x02) != 0 {
		return true
	}
	scanLen := len(data)
	if scanLen > 4096 {
		scanLen = 4096
	}
	return bytes.Contains(data[12:scanLen], []byte("ANIM"))
}

func isStaticCoverResizableMIME(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

// maybeResizeCover scales a static cover image down to <= 720px width (never upscaling)
// and re-encodes it to keep cover payloads compact (~30-60KB).
func maybeResizeCover(tmpFile *os.File, mimeType string, origSize int64) (outFile *os.File, newMIME string, newSize int64, newSHA string, replaced bool, err error) {
	if !isStaticCoverResizableMIME(mimeType) || origSize <= 0 {
		return nil, mimeType, origSize, "", false, nil
	}

	src := io.NewSectionReader(tmpFile, 0, origSize)
	cfg, err := DecodeImageConfig(src)
	if errors.Is(err, ErrFileTooLarge) {
		return nil, mimeType, origSize, "", false, err
	}
	if err != nil || (cfg.Width <= coverMaxWidth && origSize <= coverCompressThresh) {
		return nil, mimeType, origSize, "", false, nil
	}
	if mimeType == "image/webp" {
		var header [4096]byte
		n, _ := src.ReadAt(header[:], 0)
		if isAnimatedWebP(header[:n]) {
			return nil, mimeType, origSize, "", false, nil
		}
	}

	img, _, err := image.Decode(io.NewSectionReader(tmpFile, 0, origSize))
	if err != nil {
		return nil, mimeType, origSize, "", false, nil
	}

	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, mimeType, origSize, "", false, nil
	}

	needResize := srcW > coverMaxWidth

	var targetImg image.Image = img
	if needResize {
		dstW := coverMaxWidth
		dstH := int(math.Round(float64(srcH) * float64(dstW) / float64(srcW)))
		if dstH < 1 {
			dstH = 1
		}
		targetImg = resizeImageBilinear(img, dstW, dstH)
	}

	var buf bytes.Buffer
	encodedMIME := mimeType

	switch strings.ToLower(mimeType) {
	case "image/png", "image/webp":
		if isImageOpaque(targetImg) {
			encodedMIME = "image/jpeg"
			if err := jpeg.Encode(&buf, targetImg, &jpeg.Options{Quality: coverJPEGQuality}); err != nil {
				return nil, mimeType, origSize, "", false, nil
			}
		} else {
			encodedMIME = "image/png"
			enc := png.Encoder{CompressionLevel: png.BestCompression}
			if err := enc.Encode(&buf, targetImg); err != nil {
				return nil, mimeType, origSize, "", false, nil
			}
		}
	default:
		// Opaque JPEG: encode to compact JPEG (30-60KB at <=720px);
		// downstream browsers requesting WebP still get automatic WebP delivery via DiskCache.
		encodedMIME = "image/jpeg"
		if err := jpeg.Encode(&buf, targetImg, &jpeg.Options{Quality: coverJPEGQuality}); err != nil {
			return nil, mimeType, origSize, "", false, nil
		}
	}

	if !needResize && int64(buf.Len()) >= origSize {
		return nil, mimeType, origSize, "", false, nil
	}

	resizedFile, err := os.CreateTemp("", "media-cover-*")
	if err != nil {
		return nil, mimeType, origSize, "", false, fmt.Errorf("create resized cover temp file: %w", err)
	}
	encodedBytes := buf.Bytes()
	if _, err := resizedFile.Write(encodedBytes); err != nil {
		resizedFile.Close()
		_ = os.Remove(resizedFile.Name())
		return nil, mimeType, origSize, "", false, fmt.Errorf("write resized cover file: %w", err)
	}
	if _, err := resizedFile.Seek(0, io.SeekStart); err != nil {
		resizedFile.Close()
		_ = os.Remove(resizedFile.Name())
		return nil, mimeType, origSize, "", false, fmt.Errorf("rewind resized cover file: %w", err)
	}

	sum := sha256.Sum256(encodedBytes)
	return resizedFile, encodedMIME, int64(len(encodedBytes)), hex.EncodeToString(sum[:]), true, nil
}

func isImageOpaque(img image.Image) bool {
	if op, ok := img.(interface{ Opaque() bool }); ok {
		return op.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0xffff {
				return false
			}
		}
	}
	return true
}

func resizeImageBilinear(src image.Image, dstW, dstH int) *image.NRGBA {
	sb := src.Bounds()
	srcW, srcH := sb.Dx(), sb.Dy()
	dst := image.NewNRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW) / float64(dstW)
	yRatio := float64(srcH) / float64(dstH)

	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*yRatio - 0.5
		y0 := int(math.Floor(sy))
		y1 := y0 + 1
		wy := sy - float64(y0)
		if y0 < 0 {
			y0 = 0
		}
		if y1 >= srcH {
			y1 = srcH - 1
		}
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*xRatio - 0.5
			x0 := int(math.Floor(sx))
			x1 := x0 + 1
			wx := sx - float64(x0)
			if x0 < 0 {
				x0 = 0
			}
			if x1 >= srcW {
				x1 = srcW - 1
			}

			r00, g00, b00, a00 := src.At(sb.Min.X+x0, sb.Min.Y+y0).RGBA()
			r10, g10, b10, a10 := src.At(sb.Min.X+x1, sb.Min.Y+y0).RGBA()
			r01, g01, b01, a01 := src.At(sb.Min.X+x0, sb.Min.Y+y1).RGBA()
			r11, g11, b11, a11 := src.At(sb.Min.X+x1, sb.Min.Y+y1).RGBA()

			blendFloat := func(c00, c10, c01, c11 uint32) float64 {
				top := float64(c00)*(1-wx) + float64(c10)*wx
				bot := float64(c01)*(1-wx) + float64(c11)*wx
				return top*(1-wy) + bot*wy
			}
			clampByte := func(v float64) uint8 {
				if v < 0 {
					return 0
				}
				if v > 255 {
					return 255
				}
				return uint8(math.Round(v))
			}

			// color.RGBA() returns alpha-premultiplied values; convert back to straight NRGBA to avoid dark fringes.
			aPremul := blendFloat(a00, a10, a01, a11)
			var rVal, gVal, bVal float64
			if aPremul > 0 {
				rVal = blendFloat(r00, r10, r01, r11) * 255.0 / aPremul
				gVal = blendFloat(g00, g10, g01, g11) * 255.0 / aPremul
				bVal = blendFloat(b00, b10, b01, b11) * 255.0 / aPremul
			}

			idx := dst.PixOffset(x, y)
			dst.Pix[idx] = clampByte(rVal)
			dst.Pix[idx+1] = clampByte(gVal)
			dst.Pix[idx+2] = clampByte(bVal)
			dst.Pix[idx+3] = clampByte(aPremul / 257.0)
		}
	}
	return dst
}
