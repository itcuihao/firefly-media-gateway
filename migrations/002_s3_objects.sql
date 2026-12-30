CREATE TABLE IF NOT EXISTS s3_objects (
    bucket VARCHAR(128) NOT NULL,
    object_key TEXT NOT NULL,
    asset_id UUID NOT NULL REFERENCES media_assets(id) ON DELETE CASCADE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (bucket, object_key)
);

CREATE INDEX IF NOT EXISTS idx_s3_objects_asset_id ON s3_objects(asset_id);
