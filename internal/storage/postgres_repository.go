package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"firefly-media-gateway/internal/media"
)

type PostgresRepository struct {
	db *sql.DB
}

func NewPostgresRepository(db *sql.DB) *PostgresRepository {
	return &PostgresRepository{db: db}
}

func (r *PostgresRepository) Create(ctx context.Context, input media.CreateAssetInput) (media.Asset, error) {
	const q = `
INSERT INTO media_assets (
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, is_chunked
)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
RETURNING
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
`

	row := r.db.QueryRowContext(ctx, q,
		input.ID,
		input.Provider,
		input.ProviderFileID,
		nullableString(input.ProviderBucketOrChat),
		input.PublicURL,
		input.MIMEType,
		input.SizeBytes,
		nullableString(input.SHA256),
		input.Project,
		input.Usage,
		media.StatusActive,
		input.IsChunked,
	)

	asset, err := scanAsset(row)
	if err != nil {
		return media.Asset{}, fmt.Errorf("insert media asset: %w", err)
	}
	return asset, nil
}

func (r *PostgresRepository) GetByID(ctx context.Context, id string) (media.Asset, error) {
	const q = `
SELECT
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
FROM media_assets
WHERE id = $1
`

	row := r.db.QueryRowContext(ctx, q, id)
	asset, err := scanAsset(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return media.Asset{}, media.ErrNotFound
		}
		return media.Asset{}, fmt.Errorf("query media asset: %w", err)
	}

	return asset, nil
}

func (r *PostgresRepository) MarkDeleted(ctx context.Context, id string) (media.Asset, error) {
	const q = `
UPDATE media_assets
SET status = $2, deleted_at = NOW(), updated_at = NOW()
WHERE id = $1
RETURNING
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
`

	row := r.db.QueryRowContext(ctx, q, id, media.StatusDeleted)
	asset, err := scanAsset(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return media.Asset{}, media.ErrNotFound
		}
		return media.Asset{}, fmt.Errorf("mark media deleted: %w", err)
	}
	return asset, nil
}

func (r *PostgresRepository) List(ctx context.Context, filter media.ListFilter) ([]media.Asset, error) {
	var sb strings.Builder
	var args []any
	sb.WriteString(`
SELECT
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
FROM media_assets
WHERE 1=1
`)

	argCount := 1

	if filter.Project != "" {
		sb.WriteString(fmt.Sprintf(" AND project = $%d", argCount))
		args = append(args, filter.Project)
		argCount++
	}
	if filter.Usage != "" {
		sb.WriteString(fmt.Sprintf(" AND usage = $%d", argCount))
		args = append(args, filter.Usage)
		argCount++
	}
	if filter.Status != "" {
		sb.WriteString(fmt.Sprintf(" AND status = $%d", argCount))
		args = append(args, filter.Status)
		argCount++
	}
	if filter.Search != "" {
		sb.WriteString(fmt.Sprintf(" AND (id::text ILIKE $%d OR project ILIKE $%d OR usage ILIKE $%d)", argCount, argCount, argCount))
		args = append(args, "%"+filter.Search+"%")
		argCount++
	}
	if filter.MediaType != "" {
		if filter.MediaType == "file" {
			sb.WriteString(" AND (mime_type NOT ILIKE 'image/%' AND mime_type NOT ILIKE 'video/%' AND mime_type NOT ILIKE 'audio/%')")
		} else {
			sb.WriteString(fmt.Sprintf(" AND mime_type ILIKE $%d", argCount))
			args = append(args, filter.MediaType+"/%")
			argCount++
		}
	}
	if filter.HideDummy {
		sb.WriteString(" AND size_bytes > 100")
	}

	if len(filter.AllowedProjects) > 0 {
		var placeholders []string
		for _, p := range filter.AllowedProjects {
			placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
			args = append(args, p)
			argCount++
		}
		sb.WriteString(fmt.Sprintf(" AND project IN (%s)", strings.Join(placeholders, ", ")))
	}

	if filter.OnlyPublic && len(filter.PrivateRules) > 0 {
		hasAll := false
		var specificRules []string
		for _, rule := range filter.PrivateRules {
			if rule == "*" || rule == "all" {
				hasAll = true
				break
			}
			specificRules = append(specificRules, rule)
		}
		if hasAll {
			sb.WriteString(" AND 1=0") // No public access allowed
		} else if len(specificRules) > 0 {
			var placeholders []string
			for _, rule := range specificRules {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
				args = append(args, rule)
				argCount++
			}
			inList := strings.Join(placeholders, ", ")
			sb.WriteString(fmt.Sprintf(" AND project NOT IN (%s) AND usage NOT IN (%s)", inList, inList))
		}
	}

	sb.WriteString(" ORDER BY created_at DESC")

	if filter.Limit > 0 {
		sb.WriteString(fmt.Sprintf(" LIMIT $%d", argCount))
		args = append(args, filter.Limit)
		argCount++
	}
	if filter.Offset > 0 {
		sb.WriteString(fmt.Sprintf(" OFFSET $%d", argCount))
		args = append(args, filter.Offset)
		argCount++
	}

	rows, err := r.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list media assets: %w", err)
	}
	defer rows.Close()

	var assets []media.Asset
	for rows.Next() {
		asset, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("scan media asset: %w", err)
		}
		assets = append(assets, asset)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows error: %w", err)
	}

	return assets, nil
}

func (r *PostgresRepository) Count(ctx context.Context, filter media.ListFilter) (int, error) {
	var sb strings.Builder
	var args []any
	sb.WriteString(`SELECT COUNT(*) FROM media_assets WHERE 1=1`)

	argCount := 1

	if filter.Project != "" {
		sb.WriteString(fmt.Sprintf(" AND project = $%d", argCount))
		args = append(args, filter.Project)
		argCount++
	}
	if filter.Usage != "" {
		sb.WriteString(fmt.Sprintf(" AND usage = $%d", argCount))
		args = append(args, filter.Usage)
		argCount++
	}
	if filter.Status != "" {
		sb.WriteString(fmt.Sprintf(" AND status = $%d", argCount))
		args = append(args, filter.Status)
		argCount++
	}
	if filter.Search != "" {
		sb.WriteString(fmt.Sprintf(" AND (id::text ILIKE $%d OR project ILIKE $%d OR usage ILIKE $%d)", argCount, argCount, argCount))
		args = append(args, "%"+filter.Search+"%")
		argCount++
	}
	if filter.MediaType != "" {
		if filter.MediaType == "file" {
			sb.WriteString(" AND (mime_type NOT ILIKE 'image/%' AND mime_type NOT ILIKE 'video/%' AND mime_type NOT ILIKE 'audio/%')")
		} else {
			sb.WriteString(fmt.Sprintf(" AND mime_type ILIKE $%d", argCount))
			args = append(args, filter.MediaType+"/%")
			argCount++
		}
	}
	if filter.HideDummy {
		sb.WriteString(" AND size_bytes > 100")
	}

	if len(filter.AllowedProjects) > 0 {
		var placeholders []string
		for _, p := range filter.AllowedProjects {
			placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
			args = append(args, p)
			argCount++
		}
		sb.WriteString(fmt.Sprintf(" AND project IN (%s)", strings.Join(placeholders, ", ")))
	}

	if filter.OnlyPublic && len(filter.PrivateRules) > 0 {
		hasAll := false
		var specificRules []string
		for _, rule := range filter.PrivateRules {
			if rule == "*" || rule == "all" {
				hasAll = true
				break
			}
			specificRules = append(specificRules, rule)
		}
		if hasAll {
			return 0, nil
		} else if len(specificRules) > 0 {
			var placeholders []string
			for _, rule := range specificRules {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
				args = append(args, rule)
				argCount++
			}
			inList := strings.Join(placeholders, ", ")
			sb.WriteString(fmt.Sprintf(" AND project NOT IN (%s) AND usage NOT IN (%s)", inList, inList))
		}
	}

	var count int
	err := r.db.QueryRowContext(ctx, sb.String(), args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count media assets: %w", err)
	}
	return count, nil
}

func (r *PostgresRepository) GetStats(ctx context.Context, filter media.ListFilter) (media.MediaStats, error) {
	var sb strings.Builder
	var args []any
	sb.WriteString(`
SELECT 
    COUNT(*),
    COALESCE(SUM(size_bytes), 0),
    COUNT(CASE WHEN mime_type ILIKE 'image/%' THEN 1 END),
    COALESCE(SUM(CASE WHEN mime_type ILIKE 'image/%' THEN size_bytes ELSE 0 END), 0),
    COUNT(CASE WHEN mime_type ILIKE 'video/%' THEN 1 END),
    COALESCE(SUM(CASE WHEN mime_type ILIKE 'video/%' THEN size_bytes ELSE 0 END), 0),
    COUNT(CASE WHEN mime_type NOT ILIKE 'image/%' AND mime_type NOT ILIKE 'video/%' THEN 1 END),
    COALESCE(SUM(CASE WHEN mime_type NOT ILIKE 'image/%' AND mime_type NOT ILIKE 'video/%' THEN size_bytes ELSE 0 END), 0)
FROM media_assets WHERE 1=1`)

	argCount := 1
	if filter.Project != "" {
		sb.WriteString(fmt.Sprintf(" AND project = $%d", argCount))
		args = append(args, filter.Project)
		argCount++
	}
	if filter.Usage != "" {
		sb.WriteString(fmt.Sprintf(" AND usage = $%d", argCount))
		args = append(args, filter.Usage)
		argCount++
	}
	if filter.Status != "" {
		sb.WriteString(fmt.Sprintf(" AND status = $%d", argCount))
		args = append(args, filter.Status)
		argCount++
	} else {
		sb.WriteString(" AND status = 'active'")
	}
	if filter.HideDummy {
		sb.WriteString(" AND size_bytes > 100")
	}
	if len(filter.AllowedProjects) > 0 {
		var placeholders []string
		for _, p := range filter.AllowedProjects {
			placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
			args = append(args, p)
			argCount++
		}
		sb.WriteString(fmt.Sprintf(" AND project IN (%s)", strings.Join(placeholders, ", ")))
	}
	if filter.OnlyPublic && len(filter.PrivateRules) > 0 {
		hasAll := false
		var specificRules []string
		for _, rule := range filter.PrivateRules {
			if rule == "*" || rule == "all" {
				hasAll = true
				break
			}
			specificRules = append(specificRules, rule)
		}
		if hasAll {
			return media.MediaStats{}, nil
		} else if len(specificRules) > 0 {
			var placeholders []string
			for _, rule := range specificRules {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
				args = append(args, rule)
				argCount++
			}
			inList := strings.Join(placeholders, ", ")
			sb.WriteString(fmt.Sprintf(" AND project NOT IN (%s) AND usage NOT IN (%s)", inList, inList))
		}
	}

	var stats media.MediaStats
	err := r.db.QueryRowContext(ctx, sb.String(), args...).Scan(
		&stats.TotalCount,
		&stats.TotalBytes,
		&stats.Images.Count,
		&stats.Images.Bytes,
		&stats.Videos.Count,
		&stats.Videos.Bytes,
		&stats.Others.Count,
		&stats.Others.Bytes,
	)
	if err != nil {
		return media.MediaStats{}, fmt.Errorf("get media stats: %w", err)
	}

	if stats.TotalCount > 0 {
		stats.Images.Percent = float64(stats.Images.Count) / float64(stats.TotalCount) * 100.0
		stats.Videos.Percent = float64(stats.Videos.Count) / float64(stats.TotalCount) * 100.0
		stats.Others.Percent = float64(stats.Others.Count) / float64(stats.TotalCount) * 100.0
	}

	return stats, nil
}

func (r *PostgresRepository) GetDistinctProjects(ctx context.Context, onlyPublic bool, privateRules []string, allowedProjects []string) ([]string, error) {
	var sb strings.Builder
	var args []any
	sb.WriteString("SELECT DISTINCT project FROM media_assets WHERE project <> ''")

	argCount := 1
	if len(allowedProjects) > 0 {
		var placeholders []string
		for _, p := range allowedProjects {
			placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
			args = append(args, p)
			argCount++
		}
		sb.WriteString(fmt.Sprintf(" AND project IN (%s)", strings.Join(placeholders, ", ")))
	}

	if onlyPublic && len(privateRules) > 0 {
		hasAll := false
		var specificRules []string
		for _, rule := range privateRules {
			if rule == "*" || rule == "all" {
				hasAll = true
				break
			}
			specificRules = append(specificRules, rule)
		}
		if hasAll {
			return []string{}, nil
		} else if len(specificRules) > 0 {
			var placeholders []string
			for _, rule := range specificRules {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
				args = append(args, rule)
				argCount++
			}
			inList := strings.Join(placeholders, ", ")
			sb.WriteString(fmt.Sprintf(" AND project NOT IN (%s)", inList))
		}
	}

	sb.WriteString(" ORDER BY project ASC")

	rows, err := r.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get distinct projects: %w", err)
	}
	defer rows.Close()

	var projects []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		projects = append(projects, p)
	}
	return projects, nil
}

func (r *PostgresRepository) GetDistinctUsages(ctx context.Context, onlyPublic bool, privateRules []string) ([]string, error) {
	var sb strings.Builder
	var args []any
	sb.WriteString("SELECT DISTINCT usage FROM media_assets WHERE usage <> ''")

	argCount := 1
	if onlyPublic && len(privateRules) > 0 {
		hasAll := false
		var specificRules []string
		for _, rule := range privateRules {
			if rule == "*" || rule == "all" {
				hasAll = true
				break
			}
			specificRules = append(specificRules, rule)
		}
		if hasAll {
			return []string{}, nil
		} else if len(specificRules) > 0 {
			var placeholders []string
			for _, rule := range specificRules {
				placeholders = append(placeholders, fmt.Sprintf("$%d", argCount))
				args = append(args, rule)
				argCount++
			}
			inList := strings.Join(placeholders, ", ")
			sb.WriteString(fmt.Sprintf(" AND usage NOT IN (%s)", inList))
		}
	}

	sb.WriteString(" ORDER BY usage ASC")

	rows, err := r.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("get distinct usages: %w", err)
	}
	defer rows.Close()

	var usages []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		usages = append(usages, u)
	}
	return usages, nil
}

func (r *PostgresRepository) SaveChunks(ctx context.Context, assetID string, chunks []media.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin save chunks tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `INSERT INTO media_chunks (asset_id, chunk_index, chunk_file_id) VALUES ($1, $2, $3)`
	for _, c := range chunks {
		if _, err := tx.ExecContext(ctx, q, assetID, c.ChunkIndex, c.ChunkFileID); err != nil {
			return fmt.Errorf("save chunk %d: %w", c.ChunkIndex, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit save chunks tx: %w", err)
	}
	return nil
}

func (r *PostgresRepository) GetChunks(ctx context.Context, assetID string) ([]media.Chunk, error) {
	const q = `SELECT asset_id, chunk_index, chunk_file_id FROM media_chunks WHERE asset_id = $1 ORDER BY chunk_index`
	rows, err := r.db.QueryContext(ctx, q, assetID)
	if err != nil {
		return nil, fmt.Errorf("get chunks: %w", err)
	}
	defer rows.Close()

	var chunks []media.Chunk
	for rows.Next() {
		var c media.Chunk
		if err := rows.Scan(&c.AssetID, &c.ChunkIndex, &c.ChunkFileID); err != nil {
			return nil, fmt.Errorf("scan chunk: %w", err)
		}
		if len(c.AssetID) == 36 {
			c.AssetID = strings.ReplaceAll(c.AssetID, "-", "")
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

func (r *PostgresRepository) DeleteChunks(ctx context.Context, assetID string) error {
	const q = `DELETE FROM media_chunks WHERE asset_id = $1`
	_, err := r.db.ExecContext(ctx, q, assetID)
	return err
}

func (r *PostgresRepository) CreateAssetWithChunks(ctx context.Context, input media.CreateAssetInput, chunks []media.Chunk) (media.Asset, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return media.Asset{}, fmt.Errorf("begin create asset with chunks tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `
INSERT INTO media_assets (
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, is_chunked
)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
RETURNING
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
`
	row := tx.QueryRowContext(ctx, q,
		input.ID,
		input.Provider,
		input.ProviderFileID,
		nullableString(input.ProviderBucketOrChat),
		input.PublicURL,
		input.MIMEType,
		input.SizeBytes,
		nullableString(input.SHA256),
		input.Project,
		input.Usage,
		media.StatusActive,
		input.IsChunked,
	)
	asset, err := scanAsset(row)
	if err != nil {
		return media.Asset{}, fmt.Errorf("insert media asset: %w", err)
	}

	if len(chunks) > 0 {
		const chunkQ = `INSERT INTO media_chunks (asset_id, chunk_index, chunk_file_id) VALUES ($1, $2, $3)`
		for _, c := range chunks {
			if _, err := tx.ExecContext(ctx, chunkQ, asset.ID, c.ChunkIndex, c.ChunkFileID); err != nil {
				return media.Asset{}, fmt.Errorf("save chunk %d: %w", c.ChunkIndex, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return media.Asset{}, fmt.Errorf("commit create asset with chunks tx: %w", err)
	}
	return asset, nil
}

func (r *PostgresRepository) DeleteAssetWithChunks(ctx context.Context, id string) (media.Asset, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return media.Asset{}, fmt.Errorf("begin delete asset with chunks tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM media_chunks WHERE asset_id = $1`, id); err != nil {
		return media.Asset{}, fmt.Errorf("delete chunk records: %w", err)
	}

	const q = `
UPDATE media_assets
SET status = $2, deleted_at = NOW(), updated_at = NOW()
WHERE id = $1
RETURNING
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
`
	row := tx.QueryRowContext(ctx, q, id, media.StatusDeleted)
	asset, err := scanAsset(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return media.Asset{}, media.ErrNotFound
		}
		return media.Asset{}, fmt.Errorf("mark media deleted: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return media.Asset{}, fmt.Errorf("commit delete asset with chunks tx: %w", err)
	}
	return asset, nil
}

func (r *PostgresRepository) GetActiveBySHA256(ctx context.Context, sha256 string) (media.Asset, error) {
	const q = `
SELECT
	id, provider, provider_file_id, provider_bucket_or_chat,
	public_url, mime_type, size_bytes, sha256,
	project, usage, status, created_at, updated_at, deleted_at, is_chunked
FROM media_assets
WHERE sha256 = $1 AND status = 'active'
ORDER BY created_at DESC
LIMIT 1
`
	row := r.db.QueryRowContext(ctx, q, sha256)
	asset, err := scanAsset(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return media.Asset{}, media.ErrNotFound
		}
		return media.Asset{}, fmt.Errorf("query media asset by sha256: %w", err)
	}
	return asset, nil
}

func (r *PostgresRepository) CountActiveBySHA256(ctx context.Context, sha256 string) (int, error) {
	const q = `SELECT COUNT(*) FROM media_assets WHERE sha256 = $1 AND status = 'active'`
	var count int
	err := r.db.QueryRowContext(ctx, q, sha256).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count active assets by sha256: %w", err)
	}
	return count, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanAsset(s scanner) (media.Asset, error) {
	var asset media.Asset
	var providerBucket sql.NullString
	var sha256 sql.NullString
	var deletedAt sql.NullTime

	err := s.Scan(
		&asset.ID,
		&asset.Provider,
		&asset.ProviderFileID,
		&providerBucket,
		&asset.PublicURL,
		&asset.MIMEType,
		&asset.SizeBytes,
		&sha256,
		&asset.Project,
		&asset.Usage,
		&asset.Status,
		&asset.CreatedAt,
		&asset.UpdatedAt,
		&deletedAt,
		&asset.IsChunked,
	)
	if err != nil {
		return media.Asset{}, err
	}

	if len(asset.ID) == 36 {
		asset.ID = strings.ReplaceAll(asset.ID, "-", "")
	}

	if providerBucket.Valid {
		asset.ProviderBucketOrChat = &providerBucket.String
	}
	if sha256.Valid {
		asset.SHA256 = &sha256.String
	}
	if deletedAt.Valid {
		t := deletedAt.Time.UTC()
		asset.DeletedAt = &t
	}
	asset.CreatedAt = asset.CreatedAt.UTC()
	asset.UpdatedAt = asset.UpdatedAt.UTC()

	return asset, nil
}

func nullableString(v *string) any {
	if v == nil {
		return nil
	}
	trimmed := *v
	if trimmed == "" {
		return nil
	}
	return trimmed
}

func Ping(ctx context.Context, db *sql.DB) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}
	return nil
}

func EnsurePostgresS3Schema(ctx context.Context, db *sql.DB) error {
	const schema = `
CREATE TABLE IF NOT EXISTS s3_objects (
    bucket VARCHAR(128) NOT NULL,
    object_key TEXT NOT NULL,
    asset_id UUID NOT NULL REFERENCES media_assets(id) ON DELETE CASCADE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (bucket, object_key)
);

CREATE INDEX IF NOT EXISTS idx_s3_objects_asset_id ON s3_objects(asset_id);
`
	if _, err := db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("ensure postgres s3 schema: %w", err)
	}
	return nil
}

func (r *PostgresRepository) GetS3Object(ctx context.Context, bucket, key string) (string, error) {
	const q = `SELECT asset_id::text FROM s3_objects WHERE bucket = $1 AND object_key = $2`
	var assetID string
	if err := r.db.QueryRowContext(ctx, q, bucket, key).Scan(&assetID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", media.ErrNotFound
		}
		return "", fmt.Errorf("get s3 object mapping: %w", err)
	}
	return strings.ReplaceAll(assetID, "-", ""), nil
}

func (r *PostgresRepository) UpsertS3Object(ctx context.Context, bucket, key, assetID string) error {
	const q = `
INSERT INTO s3_objects (bucket, object_key, asset_id, updated_at)
VALUES ($1, $2, $3, NOW())
ON CONFLICT (bucket, object_key) DO UPDATE
SET asset_id = EXCLUDED.asset_id, updated_at = NOW()
`
	if _, err := r.db.ExecContext(ctx, q, bucket, key, assetID); err != nil {
		return fmt.Errorf("upsert s3 object mapping: %w", err)
	}
	return nil
}

func (r *PostgresRepository) DeleteS3Object(ctx context.Context, bucket, key string) error {
	const q = `DELETE FROM s3_objects WHERE bucket = $1 AND object_key = $2`
	if _, err := r.db.ExecContext(ctx, q, bucket, key); err != nil {
		return fmt.Errorf("delete s3 object mapping: %w", err)
	}
	return nil
}
