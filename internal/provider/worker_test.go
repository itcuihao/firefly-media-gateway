package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkerProviderUploadAndGetAccess(t *testing.T) {
	const testToken = "test-worker-token"

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "unauthorized"})
			return
		}
		switch r.URL.Path {
		case "/upload":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":  true,
				"file_id":  "mock-file-123",
				"bot_name": "bot-a",
			})
		case "/get":
			fileID := r.URL.Query().Get("file_id")
			if fileID == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "error": "not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":    true,
				"file_id":    fileID,
				"bot_name":   "bot-a",
				"stream_url": server.URL + "/stream?file_id=" + fileID,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := NewWorkerProvider(server.URL, testToken)

	t.Run("UploadAndGetAccess", func(t *testing.T) {
		ctx := context.Background()
		res, err := p.Upload(ctx, UploadInput{
			FileName: "sample.png",
			MIMEType: "image/png",
			Reader:   bytes.NewReader([]byte("mock-image-bytes")),
		})
		if err != nil {
			t.Fatalf("Upload failed: %v", err)
		}
		if res.ProviderFileID != "mock-file-123" {
			t.Fatalf("unexpected file ID: %s", res.ProviderFileID)
		}

		access, err := p.GetAccess(ctx, res.ProviderFileID, res.ProviderBucketOrChat)
		if err != nil {
			t.Fatalf("GetAccess failed: %v", err)
		}
		if !strings.Contains(access.URL, "/stream?file_id=mock-file-123") {
			t.Fatalf("unexpected stream URL: %s", access.URL)
		}
	})

	t.Run("EmptyFileIDReturnsError", func(t *testing.T) {
		_, err := p.GetAccess(context.Background(), "   ", nil)
		if err == nil {
			t.Fatalf("expected error for empty file ID")
		}
	})

	t.Run("GetAccessAttachesAuthHeader", func(t *testing.T) {
		access, err := p.GetAccess(context.Background(), "mock-file-123", nil)
		if err != nil {
			t.Fatalf("GetAccess failed: %v", err)
		}
		if got := access.Header.Get("Authorization"); got != "Bearer "+testToken {
			t.Fatalf("expected Authorization header %q, got %q", "Bearer "+testToken, got)
		}
	})
}
