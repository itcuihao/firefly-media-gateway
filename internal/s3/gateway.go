package s3

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"firefly-media-gateway/internal/media"
)

// Gateway S3 兼容网关
type Gateway struct {
	mediaService  *media.Service
	publicBaseURL string
	authToken     string
	privateRules  []string
	mediaProxy    func(w http.ResponseWriter, r *http.Request, assetID string)
	httpClient    *http.Client

	keyMu    sync.RWMutex
	keyIndex map[string]string // in-memory cache of "{bucket}/{key}" -> active asset ID
	keyLocks sync.Map          // per-key *sync.Mutex serializing PUT/DELETE on the same (bucket, key)
}

// NewGateway 创建 S3 网关，支持可选的 authToken
func NewGateway(svc *media.Service, publicBaseURL string, authToken ...string) *Gateway {
	token := ""
	if len(authToken) > 0 {
		token = authToken[0]
	}
	return &Gateway{
		mediaService:  svc,
		publicBaseURL: strings.TrimRight(publicBaseURL, "/"),
		authToken:     token,
		httpClient:    &http.Client{Timeout: 60 * time.Second},
		keyIndex:      make(map[string]string),
	}
}

// SetMediaProxy wires an optional shared binary server (disk cache, Range/206, chunked stream) for S3 GET.
func (g *Gateway) SetMediaProxy(fn func(w http.ResponseWriter, r *http.Request, assetID string)) {
	g.mediaProxy = fn
}

func (g *Gateway) lockKey(fullKey string) func() {
	muIface, _ := g.keyLocks.LoadOrStore(fullKey, &sync.Mutex{})
	mu := muIface.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// SetPrivateRules configures private access rules aligned with the REST API.
func (g *Gateway) SetPrivateRules(rules []string) {
	cleaned := make([]string, 0, len(rules))
	for _, r := range rules {
		if r = strings.TrimSpace(r); r != "" {
			cleaned = append(cleaned, r)
		}
	}
	g.privateRules = cleaned
}

func (g *Gateway) isAssetPublic(asset media.Asset) bool {
	if len(g.privateRules) == 0 {
		return true
	}
	for _, rule := range g.privateRules {
		if rule == "*" || rule == "all" {
			return false
		}
		if rule == asset.Project || rule == asset.Usage {
			return false
		}
	}
	return true
}

func newRandomAssetID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		h := md5.Sum([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		return fmt.Sprintf("%x", h)
	}
	return hex.EncodeToString(b[:])
}

// Handler 返回 HTTP 处理器
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()

	// S3 兼容端点（兼容 /s3 与 /s3/）
	mux.HandleFunc("/s3", g.handleS3Request)
	mux.HandleFunc("/s3/", g.handleS3Request)

	return mux
}

// handleS3Request 处理 S3 风格的请求
// 路径格式: /s3/{bucket}/{key} 或 /s3 (ListBuckets)
func (g *Gateway) handleS3Request(w http.ResponseWriter, r *http.Request) {
	requestPath := r.URL.Path
	remaining := strings.TrimPrefix(requestPath, "/s3")
	remaining = strings.TrimPrefix(remaining, "/")

	parts := strings.SplitN(remaining, "/", 2)
	bucket := ""
	key := ""
	if len(parts) >= 1 && parts[0] != "" {
		bucket = parts[0]
	}
	if len(parts) == 2 {
		key = parts[1]
	}

	// 根路径 S3 请求：ListBuckets
	if bucket == "" {
		if r.Method == http.MethodGet {
			g.handleListBuckets(w, r)
			return
		}
		http.Error(w, "Bucket name required", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodPut:
		if !g.isAuthorized(r) {
			g.writeError(w, "AccessDenied", "Access Denied (authentication required)", http.StatusForbidden)
			return
		}
		if key == "" {
			// S3 CreateBucket
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Query().Has("uploadId") || r.URL.Query().Has("partNumber") {
			g.writeError(w, "NotImplemented", "S3 multipart upload is not implemented", http.StatusNotImplemented)
			return
		}
		g.handlePutObject(w, r, bucket, key)
	case http.MethodPost:
		if !g.isAuthorized(r) {
			g.writeError(w, "AccessDenied", "Access Denied (authentication required)", http.StatusForbidden)
			return
		}
		g.handlePostObject(w, r, bucket, key)
	case http.MethodGet:
		if r.URL.Query().Has("uploadId") || r.URL.Query().Has("uploads") {
			g.writeError(w, "NotImplemented", "S3 multipart upload is not implemented", http.StatusNotImplemented)
			return
		}
		if key == "" {
			g.handleListObjects(w, r, bucket)
		} else {
			g.handleGetObject(w, r, bucket, key)
		}
	case http.MethodDelete:
		if !g.isAuthorized(r) {
			g.writeError(w, "AccessDenied", "Access Denied (authentication required)", http.StatusForbidden)
			return
		}
		if r.URL.Query().Has("uploadId") {
			g.writeError(w, "NotImplemented", "S3 multipart upload is not implemented", http.StatusNotImplemented)
			return
		}
		if key == "" {
			// S3 DeleteBucket
			w.WriteHeader(http.StatusNoContent)
			return
		}
		g.handleDeleteObject(w, r, bucket, key)
	case http.MethodHead:
		if key == "" {
			// S3 HeadBucket
			w.WriteHeader(http.StatusOK)
			return
		}
		g.handleHeadObject(w, r, bucket, key)
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

// isAuthorized 校验 S3 鉴权凭证（支持 Bearer Token、AWS SigV4 与 Query Token）
func (g *Gateway) isAuthorized(r *http.Request) bool {
	if g.authToken == "" {
		return true
	}

	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		tokenQuery := r.URL.Query().Get("token")
		if tokenQuery == "" {
			tokenQuery = r.URL.Query().Get("auth_token")
		}
		return tokenQuery == g.authToken
	}

	// 1. Bearer Token
	if auth == "Bearer "+g.authToken {
		return true
	}

	// 2. AWS SigV4 认证: AWS4-HMAC-SHA256 Credential=<token>/...
	if strings.Contains(auth, "Credential="+g.authToken+"/") || strings.Contains(auth, "Credential="+g.authToken+",") {
		return true
	}

	// 3. AWS 旧版 S3 认证: AWS <token>:signature
	if strings.HasPrefix(auth, "AWS ") {
		parts := strings.Split(strings.TrimPrefix(auth, "AWS "), ":")
		if len(parts) >= 1 && parts[0] == g.authToken {
			return true
		}
	}

	return false
}

// parsePutKey 解析对象键为 project, usage, filename
func parsePutKey(key string) (project, usage, filename string) {
	key = strings.Trim(key, "/")
	rawParts := strings.Split(key, "/")
	var parts []string
	for _, p := range rawParts {
		if p != "" {
			parts = append(parts, p)
		}
	}

	validUsages := map[string]bool{
		"cover":  true,
		"scene":  true,
		"avatar": true,
		"audio":  true,
		"file":   true,
	}

	defaultUsageForFile := func(name string) string {
		ext := strings.ToLower(path.Ext(name))
		switch ext {
		case ".mp3", ".ogg", ".wav", ".aac", ".flac", ".m4a":
			return "audio"
		case ".mp4", ".webm", ".mov", ".mkv", ".avi", ".m4v":
			return "scene"
		case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".svg", ".avif", ".heic", ".ico":
			return "cover"
		default:
			return "file"
		}
	}

	switch len(parts) {
	case 0:
		return "default", "file", "unnamed"
	case 1:
		return "default", defaultUsageForFile(parts[0]), parts[0]
	case 2:
		if validUsages[parts[0]] {
			return "default", parts[0], parts[1]
		}
		return parts[0], defaultUsageForFile(parts[1]), parts[1]
	default:
		// >= 3: {project}/{usage}/{filename...}
		project = parts[0]
		if project == "" {
			project = "default"
		}
		if validUsages[parts[1]] {
			usage = parts[1]
			filename = path.Join(parts[2:]...)
		} else {
			usage = defaultUsageForFile(parts[len(parts)-1])
			filename = path.Join(parts[1:]...)
		}
		return project, usage, filename
	}
}

// isHex 检查字符串是否为十六进制
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// keyToAssetID 根据 S3 key 确定对应的 32 位 hex 资产 ID
func keyToAssetID(key string) string {
	cleanKey := strings.Trim(key, "/")
	parts := strings.Split(cleanKey, "/")
	lastPart := parts[len(parts)-1]
	ext := path.Ext(lastPart)
	cleanLast := strings.TrimSuffix(lastPart, ext)

	// 如果文件名末尾本身就是 32 位的 hex ID，直接返回
	if len(cleanLast) == 32 && isHex(cleanLast) {
		return strings.ToLower(cleanLast)
	}

	// 否则根据路径产生确定性的 32 位 MD5 UUID
	h := md5.Sum([]byte(cleanKey))
	return fmt.Sprintf("%x", h)
}

// resolveAssetID 精确解析指定 (bucket, key) 对应的活跃资产 ID（禁止模糊匹配误删）
func (g *Gateway) resolveAssetID(ctx context.Context, r *http.Request, bucket, key string) (string, error) {
	// 1. 优先使用 URL 查询参数 ?asset_id=...
	if id := strings.TrimSpace(r.URL.Query().Get("asset_id")); id != "" {
		asset, err := g.mediaService.GetMeta(ctx, id)
		if err == nil && asset.ID != "" && asset.Status == media.StatusActive {
			return asset.ID, nil
		}
		return "", fmt.Errorf("asset not found for asset_id: %s", id)
	}

	cleanKey := strings.Trim(key, "/")
	if cleanKey == "" {
		return "", fmt.Errorf("empty key")
	}

	// 2. 精确查找持久化映射或内存索引中的 (bucket, key) -> latest asset ID
	fullKey := bucket + "/" + cleanKey
	g.keyMu.RLock()
	indexedID := g.keyIndex[fullKey]
	g.keyMu.RUnlock()
	if indexedID != "" {
		if asset, err := g.mediaService.GetMeta(ctx, indexedID); err == nil && asset.ID != "" && asset.Status == media.StatusActive {
			return asset.ID, nil
		}
	}
	if persistedID, err := g.mediaService.GetS3Object(ctx, bucket, cleanKey); err == nil && persistedID != "" {
		if asset, err := g.mediaService.GetMeta(ctx, persistedID); err == nil && asset.ID != "" && asset.Status == media.StatusActive {
			g.keyMu.Lock()
			g.keyIndex[fullKey] = asset.ID
			g.keyMu.Unlock()
			return asset.ID, nil
		}
	}

	// 3. 检查带 bucket 路径派生的确定性 ID（多 bucket 隔离）
	if bucket != "" {
		bucketCandidateID := keyToAssetID(fullKey)
		if asset, err := g.mediaService.GetMeta(ctx, bucketCandidateID); err == nil && asset.ID != "" && asset.Status == media.StatusActive {
			return asset.ID, nil
		}
	}

	// 4. 兼容旧版未带 bucket 前缀的确定性 ID
	candidateID := keyToAssetID(cleanKey)
	if asset, err := g.mediaService.GetMeta(ctx, candidateID); err == nil && asset.ID != "" && asset.Status == media.StatusActive {
		return asset.ID, nil
	}

	return "", fmt.Errorf("asset not found for key: %s", key)
}

// handlePutObject 上传对象（先上传新版本，成功后原子切换索引并软删除旧版本，避免覆盖失败破坏原资源）
func (g *Gateway) handlePutObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	ctx := r.Context()

	project, usage, filename := parsePutKey(key)

	// 获取 Content-Type
	contentType := r.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	cleanKey := strings.Trim(key, "/")
	fullKey := bucket + "/" + cleanKey
	unlock := g.lockKey(fullKey)
	defer unlock()

	existingID, _ := g.resolveAssetID(ctx, r, bucket, key)

	// 新版本始终使用独立资产 ID，避免软删除后的主键冲突
	assetID := keyToAssetID(fullKey)
	if existingID != "" && existingID == assetID {
		assetID = newRandomAssetID()
	} else if existingAsset, err := g.mediaService.GetMeta(ctx, assetID); err == nil && existingAsset.ID != "" {
		assetID = newRandomAssetID()
	}

	// 调用上传服务（先写入新资产）
	req := media.UploadRequest{
		ID:                  assetID,
		Project:             project,
		Usage:               usage,
		FileName:            filename,
		DeclaredContentType: contentType,
		Reader:              r.Body,
	}

	asset, err := g.mediaService.Upload(ctx, req)
	if err != nil {
		g.writeError(w, "UploadFailed", err.Error(), http.StatusInternalServerError)
		return
	}

	// 新版本上传成功后持久化映射并更新内存索引，再软删除旧版本
	if err := g.mediaService.UpsertS3Object(ctx, bucket, cleanKey, asset.ID); err != nil {
		_, _ = g.mediaService.Delete(ctx, asset.ID, nil)
		g.writeError(w, "InternalError", "Failed to persist object key mapping", http.StatusInternalServerError)
		return
	}
	g.keyMu.Lock()
	g.keyIndex[fullKey] = asset.ID
	g.keyMu.Unlock()
	if existingID != "" && existingID != asset.ID {
		_, _ = g.mediaService.Delete(ctx, existingID, nil)
	}

	// 返回 S3 风格响应
	etag := ""
	if asset.SHA256 != nil {
		etag = "\"" + *asset.SHA256 + "\""
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("x-amz-version-id", asset.ID)
	w.WriteHeader(http.StatusOK)
}

// handlePostObject 对尚未完整实现的 S3 Multipart Upload 明确返回 501 NotImplemented
func (g *Gateway) handlePostObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	if r.URL.Query().Has("uploads") || r.URL.Query().Has("uploadId") {
		g.writeError(w, "NotImplemented", "S3 multipart upload is not implemented", http.StatusNotImplemented)
		return
	}

	http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
}

// handleGetObject 获取对象（服务端代理流式输出，禁止 307 泄露上游 Bot Token URL，并执行私有规则鉴权）
func (g *Gateway) handleGetObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	ctx := r.Context()

	assetID, err := g.resolveAssetID(ctx, r, bucket, key)
	if err != nil {
		g.writeError(w, "NoSuchKey", fmt.Sprintf("The specified key does not exist: %v", err), http.StatusNotFound)
		return
	}

	asset, err := g.mediaService.GetMeta(ctx, assetID)
	if err != nil || asset.Status != media.StatusActive {
		g.writeError(w, "NoSuchKey", "Asset not found", http.StatusNotFound)
		return
	}

	if !g.isAssetPublic(asset) && !g.isAuthorized(r) {
		g.writeError(w, "AccessDenied", "Access Denied (authentication required)", http.StatusForbidden)
		return
	}

	// Prefer shared REST binary server so S3 GET reuses disk cache, Range/206, and chunked streaming.
	if g.mediaProxy != nil {
		g.mediaProxy(w, r, assetID)
		return
	}

	streamInfo, err := g.mediaService.StreamAsset(ctx, assetID, nil)
	if err != nil {
		g.writeError(w, "InternalError", "Failed to resolve media stream", http.StatusBadGateway)
		return
	}

	client := g.httpClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	if streamInfo.IsChunked {
		if streamInfo.ChunkCount <= 0 || streamInfo.ResolveChunk == nil {
			g.writeError(w, "InternalError", "Invalid media chunk metadata", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", asset.MIMEType)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", asset.SizeBytes))
		if asset.SHA256 != nil {
			w.Header().Set("ETag", "\""+*asset.SHA256+"\"")
		}
		if g.isAssetPublic(asset) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "private, no-cache")
		}
		w.WriteHeader(http.StatusOK)
		for i := 0; i < streamInfo.ChunkCount; i++ {
			chunkURL, hdrs, rErr := streamInfo.ResolveChunk(ctx, i)
			if rErr != nil {
				return
			}
			upReq, rErr := http.NewRequestWithContext(ctx, http.MethodGet, chunkURL, nil)
			if rErr != nil {
				return
			}
			for k, v := range hdrs {
				upReq.Header.Set(k, v)
			}
			resp, rErr := client.Do(upReq)
			if rErr != nil {
				return
			}
			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
				_ = resp.Body.Close()
				return
			}
			_, copyErr := io.Copy(w, resp.Body)
			_ = resp.Body.Close()
			if copyErr != nil {
				return
			}
		}
		return
	}

	upReq, err := http.NewRequestWithContext(ctx, http.MethodGet, streamInfo.StreamURL, nil)
	if err != nil {
		g.writeError(w, "InternalError", "Failed to build upstream request", http.StatusBadGateway)
		return
	}
	for k, v := range streamInfo.Headers {
		upReq.Header.Set(k, v)
	}
	if rng := r.Header.Get("Range"); rng != "" {
		upReq.Header.Set("Range", rng)
	}

	resp, err := client.Do(upReq)
	if err != nil {
		g.writeError(w, "InternalError", "Failed to fetch upstream object", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		g.writeError(w, "NoSuchKey", "Upstream object unavailable", http.StatusBadGateway)
		return
	}

	w.Header().Set("Content-Type", asset.MIMEType)
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	} else {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", asset.SizeBytes))
	}
	if asset.SHA256 != nil {
		w.Header().Set("ETag", "\""+*asset.SHA256+"\"")
	}
	if g.isAssetPublic(asset) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// handleDeleteObject 删除对象
func (g *Gateway) handleDeleteObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	ctx := r.Context()

	cleanKey := strings.Trim(key, "/")
	fullKey := bucket + "/" + cleanKey
	unlock := g.lockKey(fullKey)
	defer unlock()

	assetID, err := g.resolveAssetID(ctx, r, bucket, key)
	if err != nil {
		// S3 协议规范：删除不存在的 key 返回 204 No Content
		w.WriteHeader(http.StatusNoContent)
		return
	}

	_, err = g.mediaService.Delete(ctx, assetID, nil)
	if err != nil {
		g.writeError(w, "DeleteFailed", err.Error(), http.StatusInternalServerError)
		return
	}

	_ = g.mediaService.DeleteS3Object(ctx, bucket, cleanKey)
	g.keyMu.Lock()
	delete(g.keyIndex, fullKey)
	g.keyMu.Unlock()

	w.WriteHeader(http.StatusNoContent)
}

// handleHeadObject 获取对象元数据
func (g *Gateway) handleHeadObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	ctx := r.Context()

	assetID, err := g.resolveAssetID(ctx, r, bucket, key)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	asset, err := g.mediaService.GetMeta(ctx, assetID)
	if err != nil || asset.Status != media.StatusActive {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if !g.isAssetPublic(asset) && !g.isAuthorized(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	w.Header().Set("Content-Type", asset.MIMEType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", asset.SizeBytes))
	w.Header().Set("Last-Modified", asset.CreatedAt.UTC().Format(http.TimeFormat))
	if asset.SHA256 != nil {
		w.Header().Set("ETag", "\""+*asset.SHA256+"\"")
	}
	w.WriteHeader(http.StatusOK)
}

// handleListBuckets 列举所有存储桶 (ListAllMyBuckets)
func (g *Gateway) handleListBuckets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)

	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
	<Owner>
		<ID>firefly</ID>
		<DisplayName>firefly</DisplayName>
	</Owner>
	<Buckets>
		<Bucket>
			<Name>media-assets</Name>
			<CreationDate>2026-01-01T00:00:00.000Z</CreationDate>
		</Bucket>
		<Bucket>
			<Name>default</Name>
			<CreationDate>2026-01-01T00:00:00.000Z</CreationDate>
		</Bucket>
	</Buckets>
</ListAllMyBucketsResult>`)
}

// handleListObjects 列举对象
func (g *Gateway) handleListObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	ctx := r.Context()

	limit := 1000
	if l := r.URL.Query().Get("max-keys"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}

	prefix := r.URL.Query().Get("prefix")
	filter := media.ListFilter{
		Limit:        limit,
		Offset:       0,
		Status:       media.StatusActive,
		OnlyPublic:   !g.isAuthorized(r),
		PrivateRules: g.privateRules,
	}

	if prefix != "" {
		trimmedPrefix := strings.Trim(prefix, "/")
		parts := strings.Split(trimmedPrefix, "/")
		if len(parts) >= 1 && parts[0] != "" {
			filter.Project = parts[0]
		}
		if len(parts) >= 2 && parts[1] != "" {
			filter.Usage = parts[1]
		}
	}

	assets, _, err := g.mediaService.List(ctx, filter)
	if err != nil {
		g.writeError(w, "ListFailed", err.Error(), http.StatusInternalServerError)
		return
	}

	// 返回 S3 风格 XML
	g.writeListResult(w, bucket, prefix, assets)
}

// writeError 写入错误响应
func (g *Gateway) writeError(w http.ResponseWriter, code, message string, status int) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Error>
	<Code>%s</Code>
	<Message>%s</Message>
	<RequestId>%s</RequestId>
</Error>`, code, message, generateRequestID())
}

// writeListResult 写入列举结果
func (g *Gateway) writeListResult(w http.ResponseWriter, bucket, prefix string, assets []media.Asset) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)

	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
	<Name>%s</Name>
	<Prefix>%s</Prefix>
	<KeyCount>%d</KeyCount>
	<MaxKeys>%d</MaxKeys>
	<IsTruncated>false</IsTruncated>
`, bucket, prefix, len(assets), len(assets))

	for _, asset := range assets {
		// 构造 key: {project}/{usage}/{id}
		key := fmt.Sprintf("%s/%s/%s", asset.Project, asset.Usage, asset.ID)
		lastModified := asset.CreatedAt.UTC().Format("2006-01-02T15:04:05.000Z")
		etag := "\"\""
		if asset.SHA256 != nil {
			etag = "\"" + *asset.SHA256 + "\""
		}

		fmt.Fprintf(w, `
	<Contents>
		<Key>%s</Key>
		<LastModified>%s</LastModified>
		<ETag>%s</ETag>
		<Size>%d</Size>
		<StorageClass>STANDARD</StorageClass>
	</Contents>`, key, lastModified, etag, asset.SizeBytes)
	}

	fmt.Fprintf(w, `
</ListBucketResult>`)
}

// generateRequestID 生成请求 ID
func generateRequestID() string {
	return fmt.Sprintf("%d", time.Now().UnixNano())
}
