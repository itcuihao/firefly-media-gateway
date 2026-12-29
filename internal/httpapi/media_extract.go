package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"firefly-media-gateway/internal/media"
)

const (
	ffmpegClipTimeout  = 45 * time.Second
	maxExtractClips    = 6
	maxExtractFrames   = 12
	minClipDurationSec = 0.5
	maxClipDurationSec = 8.0
	extractTimeout     = 85 * time.Second
	maxExtractBytes    = 5 * 1024 * 1024
	maxPreviewBytes    = 12 * 1024 * 1024
)

type extractClipSpec struct {
	StartSec float64 `json:"start_sec"`
	EndSec   float64 `json:"end_sec"`
}

type extractClipsRequest struct {
	SourceURL   string            `json:"source_url"`
	MediaID     string            `json:"media_id"`
	Project     string            `json:"project"`
	Usage       string            `json:"usage"`
	Member      bool              `json:"member"`
	PreviewOnly bool              `json:"preview_only"`
	Preset      string            `json:"preset"`
	Clips       []extractClipSpec `json:"clips"`
	FPS         *int              `json:"fps,omitempty"`
	Width       *int              `json:"width,omitempty"`
	Quality     *int              `json:"quality,omitempty"`
}

type extractedClipItem struct {
	StartSec    float64 `json:"start_sec"`
	EndSec      float64 `json:"end_sec"`
	DurationSec float64 `json:"duration_sec"`
	URL         string  `json:"url"`
	SizeBytes   int64   `json:"size_bytes"`
	Format      string  `json:"format"`
}

type extractClipsResponse struct {
	Clips []extractedClipItem `json:"clips"`
}

type extractFramesRequest struct {
	SourceURL   string    `json:"source_url"`
	MediaID     string    `json:"media_id"`
	Timestamps  []float64 `json:"timestamps"`
	PreviewOnly bool      `json:"preview_only"`
	Project     string    `json:"project"`
	Usage       string    `json:"usage"`
	Member      bool      `json:"member"`
}

type extractedFrameItem struct {
	AtSec     float64 `json:"at_sec"`
	URL       string  `json:"url"`
	IsGolden  bool    `json:"is_golden"`
	SizeBytes int64   `json:"size_bytes"`
	Format    string  `json:"format"`
}

type extractFramesResponse struct {
	DurationSec float64              `json:"duration_sec"`
	Width       int                  `json:"width"`
	Height      int                  `json:"height"`
	Frames      []extractedFrameItem `json:"frames"`
}

type probedVideoMetadata struct {
	DurationSec float64
	Width       int
	Height      int
}

type clipEncodeParams struct {
	FPS     int
	Width   int
	Quality int
}

func resolveClipParams(preset string, fpsOpt, widthOpt, qualityOpt *int) (clipEncodeParams, error) {
	p := strings.ToLower(strings.TrimSpace(preset))
	if p == "" {
		p = "standard"
	}
	var out clipEncodeParams
	switch p {
	case "lite":
		out = clipEncodeParams{FPS: 8, Width: 320, Quality: 55}
	case "standard":
		out = clipEncodeParams{FPS: 10, Width: 420, Quality: 65}
	case "hd":
		out = clipEncodeParams{FPS: 12, Width: 540, Quality: 72}
	default:
		return clipEncodeParams{}, fmt.Errorf("invalid preset %q: must be lite, standard, or hd", preset)
	}
	if fpsOpt != nil {
		out.FPS = *fpsOpt
	}
	if widthOpt != nil {
		out.Width = *widthOpt
	}
	if qualityOpt != nil {
		out.Quality = *qualityOpt
	}
	out.FPS = clampInt(out.FPS, 6, 15)
	out.Width = clampInt(out.Width, 240, 540)
	out.Quality = clampInt(out.Quality, 45, 80)
	return out, nil
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func roundSec(v float64) float64 {
	return math.Round(v*1000) / 1000
}

// resolveHostedMediaID extracts a Firefly-hosted mediaID from media_id or source_url.
// Strictly blocks foreign hosts and never makes outbound HTTP requests to arbitrary URLs.
func (s *Server) resolveHostedMediaID(r *http.Request, rawMediaID, sourceURL string) (string, error) {
	if id := cleanMediaID(rawMediaID); id != "" {
		return id, nil
	}
	sourceURL = strings.TrimSpace(sourceURL)
	if sourceURL == "" {
		return "", fmt.Errorf("source_url or media_id is required")
	}

	u, err := url.Parse(sourceURL)
	if err != nil {
		return "", fmt.Errorf("invalid source_url: %w", err)
	}

	if u.Host != "" {
		allowed := false
		if pubU, err := url.Parse(s.publicBaseURL); err == nil && pubU.Host != "" {
			if strings.EqualFold(u.Host, pubU.Host) {
				allowed = true
			}
		}
		if !allowed && r != nil && r.Host != "" && strings.EqualFold(u.Host, r.Host) {
			allowed = true
		}
		if !allowed {
			return "", fmt.Errorf("source_url host %q is not allowed (only Firefly-hosted media is permitted)", u.Host)
		}
	}

	p := strings.TrimSuffix(u.Path, "/stream")
	var rawID string
	switch {
	case strings.HasPrefix(p, "/media/"):
		rawID = strings.TrimPrefix(p, "/media/")
	case strings.HasPrefix(p, "/api/v1/media/"):
		rawID = strings.TrimPrefix(p, "/api/v1/media/")
	default:
		return "", fmt.Errorf("source_url path %q must reference /media/{id} or /api/v1/media/{id}", u.Path)
	}
	if rawID == "" || strings.Contains(rawID, "/") {
		return "", fmt.Errorf("invalid media id in source_url")
	}
	return cleanMediaID(rawID), nil
}

func (s *Server) localLoopbackBaseURL() string {
	addr := strings.TrimSpace(s.localAddr)
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		return "http://127.0.0.1" + addr
	}
	if strings.HasPrefix(addr, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(addr, "0.0.0.0:")
	}
	return "http://" + addr
}

// videoInput uses an already cached file or the gateway's own Range endpoint.
func (s *Server) videoInput(r *http.Request, asset media.Asset) (string, string) {
	if !asset.IsChunked && s.diskCache != nil {
		fileKey := fmt.Sprintf("%s.bin", asset.ID)
		if localPath, ok := s.diskCache.HasFile(fileKey, asset.SizeBytes); ok {
			return localPath, ""
		}
	}
	loopbackURL := fmt.Sprintf("%s/api/v1/media/%s/stream", s.localLoopbackBaseURL(), url.PathEscape(asset.ID))
	headers := fmt.Sprintf("Authorization: Bearer %s\r\n", s.authToken)
	for _, name := range []string{"X-Worker-Base-URL", "X-Worker-Auth-Token", "X-Storage-Mode"} {
		if value := r.Header.Get(name); value != "" {
			headers += name + ": " + value + "\r\n"
		}
	}
	return loopbackURL, headers
}

func ffmpegInputOptions(headers string) []string {
	protocols := "file"
	if headers != "" {
		protocols = "http,tcp"
	}
	options := []string{
		"-max_alloc", "134217728", "-max_pixels", "12000000", "-threads", "1",
		"-protocol_whitelist", protocols, "-format_whitelist", "mov,matroska,webm",
	}
	if headers != "" {
		options = append(options, "-headers", headers)
	}
	return options
}

func extractScale(maxWidth int) string {
	return fmt.Sprintf("scale=w='min(%d,iw)':h='min(1280,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2:flags=lanczos", maxWidth)
}

func (s *Server) acquireFFmpegSlot(ctx context.Context) error {
	if s.ffmpegSem == nil {
		return nil
	}
	select {
	case s.ffmpegSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) releaseFFmpegSlot() {
	if s.ffmpegSem == nil {
		return
	}
	select {
	case <-s.ffmpegSem:
	default:
	}
}

func probeVideoMetadata(ctx context.Context, inputArg, ffmpegHeaders string) (probedVideoMetadata, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	args := append([]string{"-v", "error"}, ffmpegInputOptions(ffmpegHeaders)...)
	args = append(args,
		"-select_streams", "V:0",
		"-show_entries", "format=duration:stream=codec_type,width,height,duration",
		"-of", "json",
		inputArg,
	)

	cmd := exec.CommandContext(probeCtx, "ffprobe", args...)
	out, err := cmd.Output()
	if err != nil {
		if probeCtx.Err() != nil {
			return probedVideoMetadata{}, probeCtx.Err()
		}
		return probedVideoMetadata{}, fmt.Errorf("ffprobe failed: %w", err)
	}
	var result struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
			Duration  string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return probedVideoMetadata{}, fmt.Errorf("decode ffprobe metadata: %w", err)
	}
	if len(result.Streams) == 0 {
		return probedVideoMetadata{}, fmt.Errorf("no valid primary video stream found")
	}
	primary := result.Streams[0]
	durStr := strings.TrimSpace(primary.Duration)
	dur, err := strconv.ParseFloat(durStr, 64)
	if err != nil || dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
		durStr = strings.TrimSpace(result.Format.Duration)
		dur, err = strconv.ParseFloat(durStr, 64)
		if err != nil || dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
			return probedVideoMetadata{}, fmt.Errorf("invalid probed duration: %q", durStr)
		}
	}
	return probedVideoMetadata{
		DurationSec: dur,
		Width:       primary.Width,
		Height:      primary.Height,
	}, nil
}

func probeVideoDuration(ctx context.Context, inputArg, ffmpegHeaders string) (float64, error) {
	metadata, err := probeVideoMetadata(ctx, inputArg, ffmpegHeaders)
	if err != nil {
		return 0, err
	}
	return metadata.DurationSec, nil
}

func resolveFrameTimestamps(timestamps []float64, duration float64) ([]float64, bool) {
	useDefaults := len(timestamps) == 0
	if useDefaults {
		ranges := [...]float64{0.15, 0.30, 0.50, 0.70, 0.85}
		timestamps = make([]float64, len(ranges))
		for i, ratio := range ranges {
			timestamps[i] = duration * ratio
		}
	}
	maxSec := math.Max(0, duration-0.1)
	if !useDefaults {
		resolved := make([]float64, len(timestamps))
		for i, at := range timestamps {
			resolved[i] = math.Min(at, maxSec)
		}
		return resolved, false
	}

	// Deduplicate default timestamps at millisecond precision so very short videos (<= 0.1s) don't run duplicate FFmpeg jobs.
	resolved := make([]float64, 0, len(timestamps))
	seen := make(map[int64]struct{}, len(timestamps))
	for _, at := range timestamps {
		clamped := math.Min(at, maxSec)
		key := int64(math.Round(clamped * 1000))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		resolved = append(resolved, clamped)
	}
	if len(resolved) == 0 {
		resolved = append(resolved, 0)
	}
	return resolved, true
}

func defaultClipForDuration(duration float64) (extractClipSpec, error) {
	if duration < minClipDurationSec {
		return extractClipSpec{}, fmt.Errorf("video duration %.2fs is shorter than minimum %.1fs", duration, minClipDurationSec)
	}
	start := duration * 0.20
	maxEnd := duration * 0.85
	end := start + 4.5
	if end > maxEnd {
		end = maxEnd
	}
	if end-start < minClipDurationSec {
		start = 0
		end = math.Min(duration, 4.5)
	}
	return extractClipSpec{StartSec: roundSec(start), EndSec: roundSec(end)}, nil
}

func runMediaTool(ctx context.Context, name string, args ...string) error {
	_, err := exec.CommandContext(ctx, name, args...).Output()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && len(exitErr.Stderr) != 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return err
}

func runFFmpegExtractClip(ctx context.Context, inputArg, ffmpegHeaders string, startSec, durationSec float64, params clipEncodeParams, outPath string) error {
	clipCtx, cancel := context.WithTimeout(ctx, ffmpegClipTimeout)
	defer cancel()

	vf := fmt.Sprintf("fps=%d,%s", params.FPS, extractScale(params.Width))
	inputOptions := append([]string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}, ffmpegInputOptions(ffmpegHeaders)...)
	args := append([]string(nil), inputOptions...)
	args = append(args,
		"-ss", fmt.Sprintf("%.3f", startSec),
		"-t", fmt.Sprintf("%.3f", durationSec),
		"-i", inputArg,
		"-an",
		"-map", "0:V:0",
		"-vf", vf,
		"-c:v", "libwebp_anim",
		"-lossless", "0",
		"-compression_level", "4",
		"-q:v", strconv.Itoa(params.Quality),
		"-loop", "0",
		"-vsync", "0",
		"-threads", "1", "-fs", strconv.Itoa(maxExtractBytes),
		outPath,
	)

	err := runMediaTool(clipCtx, "ffmpeg", args...)
	if err == nil {
		return nil
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unknown encoder") {
		return fmt.Errorf("ffmpeg libwebp_anim failed: %w", err)
	}
	if _, lookErr := exec.LookPath("gif2webp"); lookErr != nil {
		return fmt.Errorf("ffmpeg libwebp_anim unavailable and gif2webp not found: %w", err)
	}
	gifPath := outPath + ".gif"
	defer os.Remove(gifPath)

	gifArgs := append(inputOptions,
		"-ss", fmt.Sprintf("%.3f", startSec),
		"-t", fmt.Sprintf("%.3f", durationSec),
		"-i", inputArg,
		"-an",
		"-map", "0:V:0",
		"-vf", vf,
		"-threads", "1", "-fs", strconv.Itoa(maxExtractBytes),
		gifPath,
	)
	if err := runMediaTool(clipCtx, "ffmpeg", gifArgs...); err != nil {
		return fmt.Errorf("ffmpeg gif fallback failed: %w", err)
	}
	if _, err := extractedSize(gifPath); err != nil {
		return err
	}
	if err := runMediaTool(clipCtx, "gif2webp", "-lossy", "-q", strconv.Itoa(params.Quality), gifPath, "-o", outPath); err != nil {
		return fmt.Errorf("gif2webp fallback failed: %w", err)
	}
	return nil
}

func runFFmpegExtractFrame(ctx context.Context, inputArg, ffmpegHeaders string, atSec float64, maxWidth int, outPath string) error {
	frameCtx, cancel := context.WithTimeout(ctx, ffmpegClipTimeout)
	defer cancel()

	args := append([]string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}, ffmpegInputOptions(ffmpegHeaders)...)
	args = append(args,
		"-ss", fmt.Sprintf("%.3f", atSec),
		"-i", inputArg,
		"-map", "0:V:0",
		"-frames:v", "1",
		"-vf", extractScale(maxWidth),
		"-q:v", "4",
		"-threads", "1", "-fs", strconv.Itoa(maxExtractBytes),
		outPath,
	)

	if err := runMediaTool(frameCtx, "ffmpeg", args...); err != nil {
		return fmt.Errorf("ffmpeg extract frame failed: %w", err)
	}
	return nil
}

func (s *Server) extractDestination(asset media.Asset, project, usage, defaultUsage string) (string, string, error) {
	project = strings.TrimSpace(project)
	if project == "" {
		project = asset.Project
	}
	usage = strings.TrimSpace(usage)
	if usage == "" {
		usage = defaultUsage
		if !s.isAssetPublic(asset) && s.isAssetPublic(media.Asset{Project: project, Usage: usage}) {
			usage = asset.Usage
		}
	}
	if !s.isAssetPublic(asset) && s.isAssetPublic(media.Asset{Project: project, Usage: usage}) {
		return "", "", fmt.Errorf("private source media requires a private destination project or usage")
	}
	return project, usage, nil
}

func extractedSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if info.Size() <= 0 || info.Size() >= maxExtractBytes {
		return 0, fmt.Errorf("extracted media has invalid size: %d bytes", info.Size())
	}
	return info.Size(), nil
}

func (s *Server) writeExtractFailure(w http.ResponseWriter, r *http.Request, status int, message string, err error) {
	if r.Context().Err() == context.DeadlineExceeded || errors.Is(err, context.DeadlineExceeded) {
		s.writeError(w, r, http.StatusGatewayTimeout, "media extraction timed out", err)
		return
	}
	s.writeError(w, r, status, message, err)
}

// Publish only after the complete batch has been generated. If an upload fails,
// compensate for earlier uploads using a bounded context independent of the caller.
func (s *Server) uploadExtracted(ctx context.Context, paths []string, mediaID string, req media.UploadRequest) (urls []string, err error) {
	ids := make([]string, 0, len(paths))
	defer func() {
		if err == nil || len(ids) == 0 {
			return
		}
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		for _, id := range ids {
			if _, deleteErr := s.svc.Delete(rollbackCtx, id, req.OverrideProvider); deleteErr != nil {
				s.logger.Printf("[EXTRACT] failed to roll back asset %q: %v", id, deleteErr)
			} else if s.diskCache != nil {
				s.diskCache.DeleteMedia(id)
			}
		}
	}()

	urls = make([]string, 0, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		req.FileName = mediaID + "_" + filepath.Base(path)
		req.Reader = file
		asset, err := s.svc.Upload(ctx, req)
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		ids = append(ids, asset.ID)
		urls = append(urls, s.signAssetURL(asset).PublicURL)
	}
	return urls, ctx.Err()
}

func extractedPreviews(ctx context.Context, paths []string, mime string) ([]string, error) {
	urls := make([]string, 0, len(paths))
	var total int
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > maxPreviewBytes {
			return nil, media.ErrFileTooLarge
		}
		urls = append(urls, "data:"+mime+";base64,"+base64.StdEncoding.EncodeToString(data))
	}
	return urls, nil
}

func (s *Server) extractedURLs(ctx context.Context, paths []string, mediaID string, preview bool, upload media.UploadRequest) ([]string, error) {
	if preview {
		return extractedPreviews(ctx, paths, upload.DeclaredContentType)
	}
	return s.uploadExtracted(ctx, paths, mediaID, upload)
}

func (s *Server) handleExtractClips(w http.ResponseWriter, r *http.Request) {
	var req extractClipsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid json request body", err)
		return
	}

	mediaID, err := s.resolveHostedMediaID(r, req.MediaID, req.SourceURL)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	params, err := resolveClipParams(req.Preset, req.FPS, req.Width, req.Quality)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	if len(req.Clips) > maxExtractClips {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("too many clips: max %d allowed", maxExtractClips), nil)
		return
	}
	for i, c := range req.Clips {
		if c.StartSec < 0 || c.EndSec <= c.StartSec {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("clips[%d] must have 0 <= start_sec < end_sec", i), nil)
			return
		}
		dur := c.EndSec - c.StartSec
		if dur < minClipDurationSec || dur > maxClipDurationSec {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("clips[%d] duration %.2fs must be between %.1fs and %.1fs", i, dur, minClipDurationSec, maxClipDurationSec), nil)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), extractTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	asset, err := s.svc.GetMeta(r.Context(), mediaID)
	if err != nil {
		s.writeExtractResultError(w, r, err)
		return
	}
	if !strings.HasPrefix(strings.ToLower(asset.MIMEType), "video/") {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("source media %q is not a video (%s)", mediaID, asset.MIMEType), nil)
		return
	}
	if asset.Status != media.StatusActive {
		s.writeDomainError(w, r, media.ErrNotFound)
		return
	}

	project, usage, err := s.extractDestination(asset, req.Project, req.Usage, "scene")
	if err != nil && !req.PreviewOnly {
		s.writeError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if err := s.acquireFFmpegSlot(ctx); err != nil {
		s.writeExtractFailure(w, r, http.StatusServiceUnavailable, "media extraction unavailable", err)
		return
	}
	defer s.releaseFFmpegSlot()
	inputArg, ffmpegHeaders := s.videoInput(r, asset)

	clips := req.Clips
	if len(clips) == 0 {
		dur, probeErr := probeVideoDuration(r.Context(), inputArg, ffmpegHeaders)
		if probeErr != nil {
			s.writeExtractFailure(w, r, http.StatusBadGateway, "failed to probe video duration for default clip", probeErr)
			return
		}
		defClip, defErr := defaultClipForDuration(dur)
		if defErr != nil {
			s.writeError(w, r, http.StatusBadRequest, defErr.Error(), defErr)
			return
		}
		clips = []extractClipSpec{defClip}
	}

	workDir, err := os.MkdirTemp("", "ff-clips-*")
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to create temp directory", err)
		return
	}
	defer os.RemoveAll(workDir)

	results := make([]extractedClipItem, 0, len(clips))
	paths := make([]string, 0, len(clips))
	for i, c := range clips {
		outPath := filepath.Join(workDir, fmt.Sprintf("clip_%d.webp", i))
		dur := roundSec(c.EndSec - c.StartSec)
		runErr := runFFmpegExtractClip(r.Context(), inputArg, ffmpegHeaders, c.StartSec, dur, params, outPath)
		if runErr != nil {
			s.writeExtractFailure(w, r, http.StatusInternalServerError, fmt.Sprintf("extract clip %d failed", i), runErr)
			return
		}

		size, readErr := extractedSize(outPath)
		if readErr != nil {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("read extracted clip %d failed", i), readErr)
			return
		}

		paths = append(paths, outPath)
		results = append(results, extractedClipItem{
			StartSec:    roundSec(c.StartSec),
			EndSec:      roundSec(c.EndSec),
			DurationSec: dur,
			SizeBytes:   size,
			Format:      "webp",
		})
	}

	urls, err := s.extractedURLs(ctx, paths, mediaID, req.PreviewOnly, media.UploadRequest{
		Project: project, Usage: usage, IsMember: req.Member, SkipResize: true,
		DeclaredContentType: "image/webp", OverrideProvider: s.resolveWorkerProvider(r),
	})
	if err != nil {
		s.writeExtractResultError(w, r, err)
		return
	}
	for i, mediaURL := range urls {
		results[i].URL = mediaURL
	}
	writeJSON(w, http.StatusOK, extractClipsResponse{Clips: results})
}

func (s *Server) handleExtractFrames(w http.ResponseWriter, r *http.Request) {
	var req extractFramesRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 256*1024)).Decode(&req); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid json request body", err)
		return
	}

	mediaID, err := s.resolveHostedMediaID(r, req.MediaID, req.SourceURL)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, err.Error(), err)
		return
	}

	if len(req.Timestamps) > maxExtractFrames {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("too many timestamps: max %d allowed", maxExtractFrames), nil)
		return
	}
	for i, ts := range req.Timestamps {
		if ts < 0 || math.IsNaN(ts) || math.IsInf(ts, 0) {
			s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("timestamps[%d] must be >= 0", i), nil)
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), extractTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	asset, err := s.svc.GetMeta(r.Context(), mediaID)
	if err != nil {
		s.writeExtractResultError(w, r, err)
		return
	}
	if !strings.HasPrefix(strings.ToLower(asset.MIMEType), "video/") {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("source media %q is not a video (%s)", mediaID, asset.MIMEType), nil)
		return
	}
	if asset.Status != media.StatusActive {
		s.writeDomainError(w, r, media.ErrNotFound)
		return
	}

	project, usage, err := s.extractDestination(asset, req.Project, req.Usage, "cover")
	if err != nil && !req.PreviewOnly {
		s.writeError(w, r, http.StatusBadRequest, err.Error(), nil)
		return
	}
	if err := s.acquireFFmpegSlot(ctx); err != nil {
		s.writeExtractFailure(w, r, http.StatusServiceUnavailable, "media extraction unavailable", err)
		return
	}
	defer s.releaseFFmpegSlot()
	inputArg, ffmpegHeaders := s.videoInput(r, asset)
	var (
		metadata             probedVideoMetadata
		timestamps           []float64
		useDefaultTimestamps bool
	)
	if len(req.Timestamps) == 0 {
		var probeErr error
		metadata, probeErr = probeVideoMetadata(r.Context(), inputArg, ffmpegHeaders)
		if probeErr != nil {
			s.writeExtractFailure(w, r, http.StatusBadGateway, "failed to probe video duration", probeErr)
			return
		}
		timestamps, useDefaultTimestamps = resolveFrameTimestamps(req.Timestamps, metadata.DurationSec)
	} else {
		// Explicit timestamps: probe metadata best-effort so missing duration metadata doesn't break extraction.
		if probed, probeErr := probeVideoMetadata(r.Context(), inputArg, ffmpegHeaders); probeErr == nil {
			metadata = probed
			timestamps, useDefaultTimestamps = resolveFrameTimestamps(req.Timestamps, metadata.DurationSec)
		} else {
			timestamps = append([]float64(nil), req.Timestamps...)
			useDefaultTimestamps = false
		}
	}

	workDir, err := os.MkdirTemp("", "ff-frames-*")
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to create temp directory", err)
		return
	}
	defer os.RemoveAll(workDir)

	maxWidth := 720
	if req.PreviewOnly {
		maxWidth = 480
	}

	goldenIdx := -1
	if useDefaultTimestamps && len(timestamps) > 0 {
		targetSec := metadata.DurationSec * 0.30
		bestDiff := math.MaxFloat64
		for i, ts := range timestamps {
			if diff := math.Abs(ts - targetSec); diff < bestDiff {
				bestDiff = diff
				goldenIdx = i
			}
		}
	}

	results := make([]extractedFrameItem, 0, len(timestamps))
	paths := make([]string, 0, len(timestamps))
	for i, ts := range timestamps {
		outPath := filepath.Join(workDir, fmt.Sprintf("frame_%d.jpg", i))
		runErr := runFFmpegExtractFrame(r.Context(), inputArg, ffmpegHeaders, ts, maxWidth, outPath)
		if runErr != nil {
			s.writeExtractFailure(w, r, http.StatusInternalServerError, fmt.Sprintf("extract frame %d failed", i), runErr)
			return
		}

		size, readErr := extractedSize(outPath)
		if readErr != nil {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("read extracted frame %d failed", i), readErr)
			return
		}

		paths = append(paths, outPath)
		results = append(results, extractedFrameItem{
			AtSec:     roundSec(ts),
			IsGolden:  i == goldenIdx,
			SizeBytes: size,
			Format:    "jpeg",
		})
	}

	urls, err := s.extractedURLs(ctx, paths, mediaID, req.PreviewOnly, media.UploadRequest{
		Project: project, Usage: usage, IsMember: req.Member, SkipResize: true,
		DeclaredContentType: "image/jpeg", OverrideProvider: s.resolveWorkerProvider(r),
	})
	if err != nil {
		s.writeExtractResultError(w, r, err)
		return
	}
	for i, mediaURL := range urls {
		results[i].URL = mediaURL
	}
	writeJSON(w, http.StatusOK, extractFramesResponse{
		DurationSec: metadata.DurationSec, Width: metadata.Width, Height: metadata.Height, Frames: results,
	})
}

func (s *Server) writeExtractResultError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == context.DeadlineExceeded {
		s.writeExtractFailure(w, r, http.StatusGatewayTimeout, "media extraction timed out", err)
		return
	}
	s.writeDomainError(w, r, err)
}
