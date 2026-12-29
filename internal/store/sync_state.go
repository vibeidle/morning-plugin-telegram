package store

import (
	"context"
	"time"
)

// SyncState mirrors the singleton sync_state row.
type SyncState struct {
	PTS                int64
	QTS                int64
	Date               int64
	Seq                int64
	MTProtoInitialized bool
	BotLastUpdateID    int64
	DialogsSyncedAt    int64
	ContactsHash       int64
	UpdatedAt          int64
}

// GetSyncState reads the singleton sync_state row.
func (s *Store) GetSyncState(ctx context.Context) (SyncState, error) {
	var st SyncState
	var mtprotoInit int
	err := s.r(ctx).QueryRowContext(ctx, `
		SELECT pts, qts, date, seq, mtproto_initialized, bot_last_update_id,
		       dialogs_synced_at, contacts_hash, updated_at
		FROM sync_state WHERE id = 1
	`).Scan(
		&st.PTS, &st.QTS, &st.Date, &st.Seq, &mtprotoInit,
		&st.BotLastUpdateID, &st.DialogsSyncedAt, &st.ContactsHash, &st.UpdatedAt,
	)
	if err != nil {
		return SyncState{}, err
	}
	st.MTProtoInitialized = mtprotoInit != 0
	return st, nil
}

// SetBotLastUpdateID persists the monotonic Bot API getUpdates watermark.
func (s *Store) SetBotLastUpdateID(ctx context.Context, updateID int64) error {
	now := time.Now().UnixMilli()
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE sync_state
		SET bot_last_update_id = MAX(bot_last_update_id, ?), updated_at = ?
		WHERE id = 1
	`, updateID, now)
	return err
}

// SetDialogsSyncedAt updates sync_state.dialogs_synced_at.
func (s *Store) SetDialogsSyncedAt(ctx context.Context, tsMS int64) error {
	if tsMS == 0 {
		tsMS = time.Now().UnixMilli()
	}
	_, err := s.w(ctx).ExecContext(ctx, `
		UPDATE sync_state
		SET dialogs_synced_at = ?, updated_at = ?
		WHERE id = 1
	`, tsMS, tsMS)
	return err
}
