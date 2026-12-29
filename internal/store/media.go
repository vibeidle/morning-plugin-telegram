package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MediaStatus enumerates media_assets.status values.
const (
	MediaStatusPending  = "pending"
	MediaStatusCached   = "cached"
	MediaStatusEvicted  = "evicted"
	MediaStatusFailed   = "failed"
	MediaStatusTooLarge = "too_large"
	MediaStatusExpired  = "expired"
)

// MediaAssetRecord mirrors a row in media_assets.
type MediaAssetRecord struct {
	FileID         string
	SourceKey      string
	SessionID      string
	MsgID          int64
	Kind           string
	DCID           int
	TGFileID       int64
	TGAccessHash   int64
	FileReference  []byte
	ThumbSize      string
	BotFileID      string
	MIMEType       string
	Ext            string
	FileName       string
	SizeBytes      int64
	Width          int
	Height         int
	DurationMS     int64
	SHA256         string
	LocalPath      string
	Status         string
	LastAccessedAt int64
	CreatedAt      int64
}

// GetMediaAssetByFileID looks up a media asset by its file_id.
func (s *Store) GetMediaAssetByFileID(ctx context.Context, fileID string) (MediaAssetRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT file_id, source_key, session_id, msg_id, kind, dc_id, tg_file_id, tg_access_hash,
		       file_reference, thumb_size, bot_file_id, mime_type, ext, file_name, size_bytes,
		       width, height, duration_ms, sha256, local_path, status, last_accessed_at, created_at
		FROM media_assets
		WHERE file_id = ?
	`, fileID)
	rec, err := scanMediaAssetRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaAssetRecord{}, false, nil
	}
	if err != nil {
		return MediaAssetRecord{}, false, err
	}
	return rec, true, nil
}

// GetMediaAssetBySourceKey looks up a media asset by its unique source_key.
func (s *Store) GetMediaAssetBySourceKey(ctx context.Context, sourceKey string) (MediaAssetRecord, bool, error) {
	row := s.r(ctx).QueryRowContext(ctx, `
		SELECT file_id, source_key, session_id, msg_id, kind, dc_id, tg_file_id, tg_access_hash,
		       file_reference, thumb_size, bot_file_id, mime_type, ext, file_name, size_bytes,
		       width, height, duration_ms, sha256, local_path, status, last_accessed_at, created_at
		FROM media_assets
		WHERE source_key = ?
	`, sourceKey)
	rec, err := scanMediaAssetRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaAssetRecord{}, false, nil
	}
	if err != nil {
		return MediaAssetRecord{}, false, err
	}
	return rec, true, nil
}

// UpsertMediaAsset inserts a media asset or updates its mutable upstream references on source_key conflict,
// returning the canonical persisted MediaAssetRecord (preserving existing file_id and cached status).
func (s *Store) UpsertMediaAsset(ctx context.Context, rec MediaAssetRecord) (MediaAssetRecord, error) {
	if rec.FileID == "" || rec.SourceKey == "" || rec.Kind == "" {
		return MediaAssetRecord{}, fmt.Errorf("store: invalid media asset (%q, %q, %q)", rec.FileID, rec.SourceKey, rec.Kind)
	}
	now := time.Now().UnixMilli()
	if rec.Status == "" {
		rec.Status = MediaStatusPending
	}
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	if rec.LastAccessedAt == 0 {
		rec.LastAccessedAt = now
	}

	_, err := s.w(ctx).ExecContext(ctx, `
		INSERT INTO media_assets (
			file_id, source_key, session_id, msg_id, kind, dc_id, tg_file_id, tg_access_hash,
			file_reference, thumb_size, bot_file_id, mime_type, ext, file_name, size_bytes,
			width, height, duration_ms, sha256, local_path, status, last_accessed_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_key) DO UPDATE SET
			dc_id = CASE WHEN excluded.dc_id > 0 THEN excluded.dc_id ELSE media_assets.dc_id END,
			tg_file_id = CASE WHEN excluded.tg_file_id != 0 THEN excluded.tg_file_id ELSE media_assets.tg_file_id END,
			tg_access_hash = CASE WHEN excluded.tg_access_hash != 0 THEN excluded.tg_access_hash ELSE media_assets.tg_access_hash END,
			file_reference = CASE WHEN length(excluded.file_reference) > 0 THEN excluded.file_reference ELSE media_assets.file_reference END,
			thumb_size = CASE WHEN excluded.thumb_size != '' THEN excluded.thumb_size ELSE media_assets.thumb_size END,
			bot_file_id = CASE WHEN excluded.bot_file_id != '' THEN excluded.bot_file_id ELSE media_assets.bot_file_id END,
			mime_type = CASE
				WHEN media_assets.local_path != '' AND media_assets.mime_type != '' AND media_assets.mime_type != 'application/octet-stream' THEN media_assets.mime_type
				WHEN excluded.mime_type != '' THEN excluded.mime_type
				ELSE media_assets.mime_type
			END,
			ext = CASE
				WHEN media_assets.local_path != '' AND media_assets.ext != '' AND media_assets.mime_type != '' AND media_assets.mime_type != 'application/octet-stream' THEN media_assets.ext
				WHEN excluded.ext != '' THEN excluded.ext
				ELSE media_assets.ext
			END,
			file_name = CASE WHEN excluded.file_name != '' THEN excluded.file_name ELSE media_assets.file_name END,
			size_bytes = CASE WHEN excluded.size_bytes > 0 THEN excluded.size_bytes ELSE media_assets.size_bytes END,
			width = CASE WHEN excluded.width > 0 THEN excluded.width ELSE media_assets.width END,
			height = CASE WHEN excluded.height > 0 THEN excluded.height ELSE media_assets.height END,
			duration_ms = CASE WHEN excluded.duration_ms > 0 THEN excluded.duration_ms ELSE media_assets.duration_ms END,
			session_id = CASE WHEN media_assets.session_id = '' THEN excluded.session_id ELSE media_assets.session_id END,
			msg_id = CASE WHEN media_assets.msg_id = 0 THEN excluded.msg_id ELSE media_assets.msg_id END
	`,
		rec.FileID, rec.SourceKey, rec.SessionID, rec.MsgID, rec.Kind, rec.DCID, rec.TGFileID, rec.TGAccessHash,
		rec.FileReference, rec.ThumbSize, rec.BotFileID, rec.MIMEType, rec.Ext, rec.FileName, rec.SizeBytes,
		rec.Width, rec.Height, rec.DurationMS, rec.SHA256, rec.LocalPath, rec.Status, rec.LastAccessedAt, rec.CreatedAt,
	)
	if err != nil {
		return MediaAssetRecord{}, err
	}
	got, ok, err := s.GetMediaAssetBySourceKey(ctx, rec.SourceKey)
	if err != nil {
		return MediaAssetRecord{}, err
	}
	if !ok {
		return MediaAssetRecord{}, fmt.Errorf("store: media asset missing after upsert: %s", rec.SourceKey)
	}
	return got, nil
}

// UpdateMediaFileReference persists a refreshed MTProto file_reference (and access_hash when non-zero)
// for fileID, and when tgFileID > 0 also heals sibling derived assets within the same Telegram object
// namespace (e.g. tg:doc:<id> with tg:doc:<id>:thumb:* / tg:doc:<id>:caf, or tg:photo:<id>:*),
// strictly avoiding cross-namespace collisions between photo IDs and document IDs (SPEC v2.1 §3.3).
func (s *Store) UpdateMediaFileReference(ctx context.Context, fileID string, tgFileID int64, newRef []byte, newAccessHash int64) error {
	if fileID == "" || (len(newRef) == 0 && newAccessHash == 0) {
		return nil
	}
	return s.WithTx(ctx, func(txCtx context.Context) error {
		q := s.w(txCtx)
		var sourceKey string
		err := q.QueryRowContext(txCtx, `SELECT source_key FROM media_assets WHERE file_id = ?`, fileID).Scan(&sourceKey)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		if _, err := q.ExecContext(txCtx, `
			UPDATE media_assets
			SET file_reference = CASE WHEN length(?) > 0 THEN ? ELSE file_reference END,
			    tg_access_hash = CASE WHEN ? != 0 THEN ? ELSE tg_access_hash END
			WHERE file_id = ?
		`, newRef, newRef, newAccessHash, newAccessHash, fileID); err != nil {
			return err
		}

		if tgFileID > 0 {
			var basePrefix string
			switch {
			case strings.HasPrefix(sourceKey, "tg:doc:"):
				basePrefix = fmt.Sprintf("tg:doc:%d", tgFileID)
			case strings.HasPrefix(sourceKey, "tg:photo:"):
				basePrefix = fmt.Sprintf("tg:photo:%d", tgFileID)
			}
			if basePrefix != "" {
				if _, err := q.ExecContext(txCtx, `
					UPDATE media_assets
					SET file_reference = CASE WHEN length(?) > 0 THEN ? ELSE file_reference END,
					    tg_access_hash = CASE WHEN ? != 0 THEN ? ELSE tg_access_hash END
					WHERE tg_file_id = ?
					  AND (source_key = ? OR source_key LIKE ?)
				`, newRef, newRef, newAccessHash, newAccessHash, tgFileID, basePrefix, basePrefix+":%"); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// MarkMediaCached records a cached local file and updates size/hash/access time.
func (s *Store) MarkMediaCached(ctx context.Context, fileID, localPath string, sizeBytes int64, sha256Hex, mimeType, ext string, accessedAtMS int64) error {
	if accessedAtMS == 0 {
		accessedAtMS = time.Now().UnixMilli()
	}
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE media_assets
		SET local_path = ?,
		    size_bytes = ?,
		    sha256 = ?,
		    mime_type = CASE WHEN ? != '' THEN ? ELSE mime_type END,
		    ext = CASE WHEN ? != '' THEN ? ELSE ext END,
		    status = 'cached',
		    last_accessed_at = ?
		WHERE file_id = ?
	`, localPath, sizeBytes, sha256Hex, mimeType, mimeType, ext, ext, accessedAtMS, fileID)
	return err
}

// TouchMediaAsset updates last_accessed_at for LRU tracking.
func (s *Store) TouchMediaAsset(ctx context.Context, fileID string, accessedAtMS int64) error {
	if accessedAtMS == 0 {
		accessedAtMS = time.Now().UnixMilli()
	}
	_, err := s.w(ctx).ExecContext(ctx, `UPDATE media_assets SET last_accessed_at = ? WHERE file_id = ?`, accessedAtMS, fileID)
	return err
}

// MarkMediaStatus updates a media asset's status and optionally clears local_path when evicted.
func (s *Store) MarkMediaStatus(ctx context.Context, fileID, status string) error {
	if status == MediaStatusEvicted {
		_, err := s.w(ctx).ExecContext(ctx, `UPDATE media_assets SET status = 'evicted', local_path = '' WHERE file_id = ?`, fileID)
		return err
	}
	_, err := s.w(ctx).ExecContext(ctx, `UPDATE media_assets SET status = ? WHERE file_id = ?`, status, fileID)
	return err
}

// TotalCachedMediaBytes sums size_bytes of all cached media_assets.
func (s *Store) TotalCachedMediaBytes(ctx context.Context) (int64, error) {
	var total int64
	err := s.r(ctx).QueryRowContext(ctx, `SELECT COALESCE(SUM(size_bytes), 0) FROM media_assets WHERE status = 'cached'`).Scan(&total)
	return total, err
}

// ListLRUCachedMedia lists cached media assets ordered oldest last_accessed_at first.
func (s *Store) ListLRUCachedMedia(ctx context.Context) ([]MediaAssetRecord, error) {
	rows, err := s.r(ctx).QueryContext(ctx, `
		SELECT file_id, source_key, session_id, msg_id, kind, dc_id, tg_file_id, tg_access_hash,
		       file_reference, thumb_size, bot_file_id, mime_type, ext, file_name, size_bytes,
		       width, height, duration_ms, sha256, local_path, status, last_accessed_at, created_at
		FROM media_assets
		WHERE status = 'cached'
		ORDER BY last_accessed_at ASC, created_at ASC, file_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MediaAssetRecord
	for rows.Next() {
		rec, err := scanMediaAssetRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListCachedMediaOlderThan lists cached media whose last_accessed_at is older than cutoffMS (0 means all cached).
func (s *Store) ListCachedMediaOlderThan(ctx context.Context, cutoffMS int64) ([]MediaAssetRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if cutoffMS <= 0 {
		return s.ListLRUCachedMedia(ctx)
	}
	rows, err = s.r(ctx).QueryContext(ctx, `
		SELECT file_id, source_key, session_id, msg_id, kind, dc_id, tg_file_id, tg_access_hash,
		       file_reference, thumb_size, bot_file_id, mime_type, ext, file_name, size_bytes,
		       width, height, duration_ms, sha256, local_path, status, last_accessed_at, created_at
		FROM media_assets
		WHERE status = 'cached' AND last_accessed_at < ?
		ORDER BY last_accessed_at ASC, file_id ASC
	`, cutoffMS)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []MediaAssetRecord
	for rows.Next() {
		rec, err := scanMediaAssetRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanMediaAssetRow(r rowScanner) (MediaAssetRecord, error) {
	var rec MediaAssetRecord
	err := r.Scan(
		&rec.FileID, &rec.SourceKey, &rec.SessionID, &rec.MsgID, &rec.Kind, &rec.DCID, &rec.TGFileID, &rec.TGAccessHash,
		&rec.FileReference, &rec.ThumbSize, &rec.BotFileID, &rec.MIMEType, &rec.Ext, &rec.FileName, &rec.SizeBytes,
		&rec.Width, &rec.Height, &rec.DurationMS, &rec.SHA256, &rec.LocalPath, &rec.Status, &rec.LastAccessedAt, &rec.CreatedAt,
	)
	if err != nil {
		return MediaAssetRecord{}, err
	}
	return rec, nil
}
