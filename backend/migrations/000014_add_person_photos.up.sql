ALTER TABLE persons ADD COLUMN photo_data BYTEA;
ALTER TABLE persons ADD COLUMN photo_mime_type TEXT;
ALTER TABLE persons ADD COLUMN photo_sha256 TEXT;
ALTER TABLE persons ADD COLUMN photo_updated_at TIMESTAMPTZ;

ALTER TABLE persons ADD CONSTRAINT persons_photo_sha256_length
    CHECK (photo_sha256 IS NULL OR char_length(photo_sha256) = 64);
