package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	SizeBytes int64   `json:"size_bytes"`
	Format    string  `json:"format"`
}

type extractFramesResponse struct {
	Frames []extractedFrameItem `json:"frames"`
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

// prepareVideoInput resolves a local SSD path (single-file videos) or a loopback Range stream URL
// (chunked videos >15MB) so ffmpeg only pulls needed chunks and never touches arbitrary external URLs.
func (s *Server) prepareVideoInput(ctx context.Context, mediaID string, streamInfo media.StreamInfo) (inputArg string, ffmpegHeaders string, err error) {
	if !streamInfo.IsChunked && s.diskCache != nil {
		fileKey := fmt.Sprintf("%s.bin", mediaID)
		localPath, cacheErr := s.diskCache.GetOrFetchFile(ctx, fileKey, streamInfo.TotalBytes, streamInfo.StreamURL, streamInfo.Headers)
		if cacheErr == nil && localPath != "" {
			return localPath, "", nil
		}
	}
	loopbackURL := fmt.Sprintf("%s/api/v1/media/%s/stream", s.localLoopbackBaseURL(), url.PathEscape(mediaID))
	hdrs := fmt.Sprintf("Authorization: Bearer %s\r\n", s.authToken)
	return loopbackURL, hdrs, nil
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

func probeVideoDuration(ctx context.Context, inputArg, ffmpegHeaders string) (float64, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	args := []string{"-v", "error"}
	if ffmpegHeaders != "" {
		args = append(args, "-headers", ffmpegHeaders)
	}
	args = append(args,
		"-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1",
		inputArg,
	)

	cmd := exec.CommandContext(probeCtx, "ffprobe", args...)
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("ffprobe failed: %w", err)
	}
	dur, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
		return 0, fmt.Errorf("invalid probed duration: %q", strings.TrimSpace(string(out)))
	}
	return dur, nil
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

func runFFmpegExtractClip(ctx context.Context, inputArg, ffmpegHeaders string, startSec, durationSec float64, params clipEncodeParams, outPath string) error {
	clipCtx, cancel := context.WithTimeout(ctx, ffmpegClipTimeout)
	defer cancel()

	vf := fmt.Sprintf("fps=%d,scale='min(%d,iw)':-2:flags=lanczos", params.FPS, params.Width)
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	if ffmpegHeaders != "" {
		args = append(args, "-headers", ffmpegHeaders)
	}
	args = append(args,
		"-ss", fmt.Sprintf("%.3f", startSec),
		"-t", fmt.Sprintf("%.3f", durationSec),
		"-i", inputArg,
		"-an",
		"-vf", vf,
		"-c:v", "libwebp_anim",
		"-lossless", "0",
		"-compression_level", "4",
		"-q:v", strconv.Itoa(params.Quality),
		"-loop", "0",
		"-vsync", "0",
		outPath,
	)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(clipCtx, "ffmpeg", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil {
		return nil
	} else {
		errMsg := strings.TrimSpace(stderr.String())
		if !strings.Contains(strings.ToLower(errMsg), "unknown encoder") {
			return fmt.Errorf("ffmpeg libwebp_anim failed: %v (%s)", err, errMsg)
		}
		if _, lookErr := exec.LookPath("gif2webp"); lookErr != nil {
			return fmt.Errorf("ffmpeg libwebp_anim unavailable and gif2webp not found: %v (%s)", err, errMsg)
		}
		gifPath := outPath + ".gif"
		defer os.Remove(gifPath)

		gifArgs := []string{"-y", "-hide_banner", "-loglevel", "error"}
		if ffmpegHeaders != "" {
			gifArgs = append(gifArgs, "-headers", ffmpegHeaders)
		}
		gifArgs = append(gifArgs,
			"-ss", fmt.Sprintf("%.3f", startSec),
			"-t", fmt.Sprintf("%.3f", durationSec),
			"-i", inputArg,
			"-an",
			"-vf", vf,
			gifPath,
		)
		var gifStderr bytes.Buffer
		gifCmd := exec.CommandContext(clipCtx, "ffmpeg", gifArgs...)
		gifCmd.Stderr = &gifStderr
		if gifErr := gifCmd.Run(); gifErr != nil {
			return fmt.Errorf("ffmpeg gif fallback failed: %v (%s)", gifErr, strings.TrimSpace(gifStderr.String()))
		}
		var webpStderr bytes.Buffer
		g2w := exec.CommandContext(clipCtx, "gif2webp", "-lossy", "-q", strconv.Itoa(params.Quality), gifPath, "-o", outPath)
		g2w.Stderr = &webpStderr
		if g2wErr := g2w.Run(); g2wErr != nil {
			return fmt.Errorf("gif2webp fallback failed: %v (%s)", g2wErr, strings.TrimSpace(webpStderr.String()))
		}
		return nil
	}
}

func runFFmpegExtractFrame(ctx context.Context, inputArg, ffmpegHeaders string, atSec float64, maxWidth int, outPath string) error {
	frameCtx, cancel := context.WithTimeout(ctx, ffmpegClipTimeout)
	defer cancel()

	vf := fmt.Sprintf("scale='min(%d,iw)':-2:flags=lanczos", maxWidth)
	args := []string{"-y", "-hide_banner", "-loglevel", "error"}
	if ffmpegHeaders != "" {
		args = append(args, "-headers", ffmpegHeaders)
	}
	args = append(args,
		"-ss", fmt.Sprintf("%.3f", atSec),
		"-i", inputArg,
		"-frames:v", "1",
		"-vf", vf,
		"-q:v", "4",
		outPath,
	)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(frameCtx, "ffmpeg", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg extract frame failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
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

	asset, err := s.svc.GetMeta(r.Context(), mediaID)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	if !strings.HasPrefix(strings.ToLower(asset.MIMEType), "video/") {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("source media %q is not a video (%s)", mediaID, asset.MIMEType), nil)
		return
	}

	overrideProvider := s.resolveWorkerProvider(r)
	streamInfo, err := s.svc.StreamAsset(r.Context(), mediaID, overrideProvider)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}

	inputArg, ffmpegHeaders, err := s.prepareVideoInput(r.Context(), mediaID, streamInfo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to prepare video source", err)
		return
	}

	clips := req.Clips
	if len(clips) == 0 {
		dur, probeErr := probeVideoDuration(r.Context(), inputArg, ffmpegHeaders)
		if probeErr != nil {
			s.writeError(w, r, http.StatusBadGateway, "failed to probe video duration for default clip", probeErr)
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

	project := strings.TrimSpace(req.Project)
	if project == "" {
		project = asset.Project
	}
	usage := strings.TrimSpace(req.Usage)
	if usage == "" {
		usage = "scene"
	}

	results := make([]extractedClipItem, 0, len(clips))
	for i, c := range clips {
		if err := s.acquireFFmpegSlot(r.Context()); err != nil {
			s.writeDomainError(w, r, err)
			return
		}
		outPath := filepath.Join(workDir, fmt.Sprintf("clip_%d.webp", i))
		dur := roundSec(c.EndSec - c.StartSec)
		runErr := runFFmpegExtractClip(r.Context(), inputArg, ffmpegHeaders, c.StartSec, dur, params, outPath)
		s.releaseFFmpegSlot()
		if runErr != nil {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("extract clip %d failed", i), runErr)
			return
		}

		data, readErr := os.ReadFile(outPath)
		if readErr != nil || len(data) == 0 {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("read extracted clip %d failed", i), readErr)
			return
		}

		item := extractedClipItem{
			StartSec:    roundSec(c.StartSec),
			EndSec:      roundSec(c.EndSec),
			DurationSec: dur,
			SizeBytes:   int64(len(data)),
			Format:      "webp",
		}

		if req.PreviewOnly {
			item.URL = "data:image/webp;base64," + base64.StdEncoding.EncodeToString(data)
		} else {
			uploaded, upErr := s.svc.Upload(r.Context(), media.UploadRequest{
				Project:             project,
				Usage:               usage,
				FileName:            fmt.Sprintf("%s_clip_%d.webp", mediaID, i),
				DeclaredContentType: "image/webp",
				Reader:              bytes.NewReader(data),
				IsMember:            req.Member,
				SkipResize:          true,
				OverrideProvider:    overrideProvider,
			})
			if upErr != nil {
				s.writeDomainError(w, r, upErr)
				return
			}
			item.URL = s.signAssetURL(uploaded).PublicURL
		}

		results = append(results, item)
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

	if len(req.Timestamps) == 0 {
		s.writeError(w, r, http.StatusBadRequest, "timestamps must contain at least 1 value", nil)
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

	asset, err := s.svc.GetMeta(r.Context(), mediaID)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}
	if !strings.HasPrefix(strings.ToLower(asset.MIMEType), "video/") {
		s.writeError(w, r, http.StatusBadRequest, fmt.Sprintf("source media %q is not a video (%s)", mediaID, asset.MIMEType), nil)
		return
	}

	overrideProvider := s.resolveWorkerProvider(r)
	streamInfo, err := s.svc.StreamAsset(r.Context(), mediaID, overrideProvider)
	if err != nil {
		s.writeDomainError(w, r, err)
		return
	}

	inputArg, ffmpegHeaders, err := s.prepareVideoInput(r.Context(), mediaID, streamInfo)
	if err != nil {
		s.writeError(w, r, http.StatusInternalServerError, "failed to prepare video source", err)
		return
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

	project := strings.TrimSpace(req.Project)
	if project == "" {
		project = asset.Project
	}
	usage := strings.TrimSpace(req.Usage)
	if usage == "" {
		usage = "cover"
	}

	results := make([]extractedFrameItem, 0, len(req.Timestamps))
	for i, ts := range req.Timestamps {
		if err := s.acquireFFmpegSlot(r.Context()); err != nil {
			s.writeDomainError(w, r, err)
			return
		}
		outPath := filepath.Join(workDir, fmt.Sprintf("frame_%d.jpg", i))
		runErr := runFFmpegExtractFrame(r.Context(), inputArg, ffmpegHeaders, ts, maxWidth, outPath)
		s.releaseFFmpegSlot()
		if runErr != nil {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("extract frame %d failed", i), runErr)
			return
		}

		data, readErr := os.ReadFile(outPath)
		if readErr != nil || len(data) == 0 {
			s.writeError(w, r, http.StatusInternalServerError, fmt.Sprintf("read extracted frame %d failed", i), readErr)
			return
		}

		item := extractedFrameItem{
			AtSec:     roundSec(ts),
			SizeBytes: int64(len(data)),
			Format:    "jpeg",
		}

		if req.PreviewOnly {
			item.URL = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
		} else {
			uploaded, upErr := s.svc.Upload(r.Context(), media.UploadRequest{
				Project:             project,
				Usage:               usage,
				FileName:            fmt.Sprintf("%s_frame_%d.jpg", mediaID, i),
				DeclaredContentType: "image/jpeg",
				Reader:              bytes.NewReader(data),
				IsMember:            req.Member,
				SkipResize:          true,
				OverrideProvider:    overrideProvider,
			})
			if upErr != nil {
				s.writeDomainError(w, r, upErr)
				return
			}
			item.URL = s.signAssetURL(uploaded).PublicURL
		}

		results = append(results, item)
	}

	writeJSON(w, http.StatusOK, extractFramesResponse{Frames: results})
}
