package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"firefly-media-gateway/internal/media"
	"firefly-media-gateway/internal/provider"
	"firefly-media-gateway/internal/storage"
)

func TestResolveFrameTimestamps(t *testing.T) {
	for _, tc := range []struct {
		name        string
		timestamps  []float64
		duration    float64
		want        []float64
		wantDefault bool
	}{
		{name: "default ratios", duration: 20, want: []float64{3, 6, 10, 14, 17}, wantDefault: true},
		{name: "clamps past end", timestamps: []float64{10, 1}, duration: 10, want: []float64{9.9, 1}},
		{name: "short default clip", duration: 0.2, want: []float64{0.03, 0.06, 0.1}, wantDefault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, useDefaults := resolveFrameTimestamps(tc.timestamps, tc.duration)
			if useDefaults != tc.wantDefault || len(got) != len(tc.want) {
				t.Fatalf("timestamps=%v defaults=%t, want %v defaults=%t", got, useDefaults, tc.want, tc.wantDefault)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("timestamps[%d]=%v, want %v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestExtractDestinationPreservesPrivacy(t *testing.T) {
	srv := &Server{privateRules: []string{"scene", "private"}}
	cases := []struct {
		name                   string
		source                 media.Asset
		project, usage         string
		wantProject, wantUsage string
		wantError              bool
	}{
		{name: "public source", source: media.Asset{Project: "default"}, wantProject: "default", wantUsage: "cover"},
		{name: "private usage inherited", source: media.Asset{Project: "default", Usage: "scene"}, wantProject: "default", wantUsage: "scene"},
		{name: "private project retained", source: media.Asset{Project: "private"}, wantProject: "private", wantUsage: "cover"},
		{name: "public override rejected", source: media.Asset{Project: "private"}, project: "default", usage: "cover", wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			project, usage, err := srv.extractDestination(tc.source, tc.project, tc.usage, "cover")
			if (err != nil) != tc.wantError || project != tc.wantProject || usage != tc.wantUsage {
				t.Fatalf("destination = (%q, %q, %v)", project, usage, err)
			}
		})
	}
}

func TestExtractVideoFromFileAndLoopback(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is unavailable", tool)
		}
	}
	encoders, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoders, []byte("libwebp_anim")) {
		if _, err := exec.LookPath("gif2webp"); err != nil {
			t.Skip("neither libwebp_anim nor gif2webp is available")
		}
	}

	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi",
		"-i", "testsrc2=size=320x180:rate=15", "-t", "2", "-c:v", "mpeg4", source).CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, out)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.ServeFile(w, r, source)
	}))
	defer origin.Close()

	ctx := context.Background()
	metadata, err := probeVideoMetadata(ctx, source, "")
	if err != nil || metadata.DurationSec < 1.9 || metadata.Width != 320 || metadata.Height != 180 {
		t.Fatalf("probe local fixture: metadata=%+v, err=%v", metadata, err)
	}
	clip := filepath.Join(dir, "clip.webp")
	if err := runFFmpegExtractClip(ctx, source, "", 0.25, 0.75, clipEncodeParams{FPS: 8, Width: 240, Quality: 65}, clip); err != nil {
		t.Fatal(err)
	}
	webp, err := os.ReadFile(clip)
	if err != nil || len(webp) < 12 || string(webp[8:12]) != "WEBP" {
		t.Fatalf("invalid WebP output, %d bytes: %v", len(webp), err)
	}
	frame := filepath.Join(dir, "frame.jpg")
	if err := runFFmpegExtractFrame(ctx, origin.URL, "Authorization: Bearer test-token\r\n", 0.5, 240, frame); err != nil {
		t.Fatal(err)
	}
	jpeg, err := os.ReadFile(frame)
	if err != nil || !bytes.HasPrefix(jpeg, []byte{0xff, 0xd8}) {
		t.Fatalf("invalid JPEG output, %d bytes: %v", len(jpeg), err)
	}
}

func TestUploadCoverReadsOptionsAfterFile(t *testing.T) {
	srv := newMediaTestServer(t, newMemoryProvider())
	original := coverFixture(t, color.White)

	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("usage", "cover"); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("project", "default"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("file", "cover.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(original); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("no_resize", "true"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/media/upload", &body)
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	var uploaded media.Asset
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &uploaded) != nil {
		t.Fatalf("upload failed: %d %s", w.Code, w.Body.String())
	}
	if uploaded.MIMEType != "image/png" || uploaded.SizeBytes != int64(len(original)) {
		t.Fatalf("cover was modified: %+v", uploaded)
	}
}

type failSecondExtractUpload struct{ *memoryProvider }

func (p failSecondExtractUpload) Upload(ctx context.Context, in provider.UploadInput) (provider.UploadResult, error) {
	if strings.HasSuffix(in.FileName, "_1.png") {
		return provider.UploadResult{}, errors.New("provider unavailable")
	}
	return p.memoryProvider.Upload(ctx, in)
}

func TestUploadExtractedRollsBackEarlierFiles(t *testing.T) {
	backend := newMemoryProvider()
	srv := newMediaTestServer(t, failSecondExtractUpload{backend})
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "frame_0.png"), filepath.Join(dir, "frame_1.png")}
	for i, fill := range []color.Color{color.White, color.Black} {
		if err := os.WriteFile(paths[i], coverFixture(t, fill), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := srv.uploadExtracted(ctx, paths, "source", media.UploadRequest{
		Project: "default", Usage: "cover", SkipResize: true, DeclaredContentType: "image/png",
	}); err == nil {
		t.Fatal("expected the second upload to fail")
	}
	_, total, err := srv.svc.List(ctx, media.ListFilter{Status: media.StatusActive})
	if err != nil || total != 0 || len(backend.files) != 0 {
		t.Fatalf("active assets=%d, provider files=%d, err=%v", total, len(backend.files), err)
	}
}

func newMediaTestServer(t *testing.T, backend provider.StorageProvider) *Server {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := storage.EnsureSQLiteSchema(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	svc := media.NewService(storage.NewSQLiteRepository(db), map[string]provider.StorageProvider{backend.Name(): backend}, backend.Name(), "http://localhost:8080")
	srv := NewServer(svc, "test-token", "", "", "", "http://localhost:8080", nil, "sqlite", "direct", "test-commit", log.New(io.Discard, "", 0))
	srv.SetDiskCache(nil)
	return srv
}

func coverFixture(t *testing.T, fill color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 800, 50))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: fill}, image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}
