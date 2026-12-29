package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
)

const (
	peerKindUser    = "user"
	peerKindChat    = "chat"
	peerKindChannel = "channel"

	gotdUsersPrefix   = "users_"
	gotdChatsPrefix   = "chats_"
	gotdChannelPrefix = "channel_"
)

// UpdatesAdapter implements gotd/td updates.StateStorage, updates.ChannelAccessHasher,
// and updates.UserAccessHasher backed by the per-account SQLite Store.
type UpdatesAdapter struct {
	store           *Store
	blockedMu       sync.Mutex
	blockedChannels map[int64]error
}

var (
	_ updates.StateStorage        = (*UpdatesAdapter)(nil)
	_ updates.ChannelAccessHasher = (*UpdatesAdapter)(nil)
	_ updates.UserAccessHasher    = (*UpdatesAdapter)(nil)
)

var errBoundUserMismatch = errors.New("store: userID does not match bound_tg_id")

// NewUpdatesAdapter creates a gotd updates storage/hasher adapter for s.
func NewUpdatesAdapter(s *Store) *UpdatesAdapter {
	return &UpdatesAdapter{
		store:           s,
		blockedChannels: make(map[int64]error),
	}
}

// BlockChannelPts blocks any subsequent SetChannelPts writes for channelID so gotd's
// !diff.Final loop cannot overwrite a rolled-back pts after a persistent gap storage failure
// (Opus R2 §3 Wave 1b #3). Returning an error from SetChannelPts triggers StopOnApplyError.
func (a *UpdatesAdapter) BlockChannelPts(channelID int64, reason error) {
	if reason == nil {
		reason = fmt.Errorf("store: channel %d pts writes blocked after gap rollback", channelID)
	}
	a.blockedMu.Lock()
	if a.blockedChannels == nil {
		a.blockedChannels = make(map[int64]error)
	}
	a.blockedChannels[channelID] = reason
	a.blockedMu.Unlock()
}

// UnblockChannelPts clears a previously set SetChannelPts block for channelID.
func (a *UpdatesAdapter) UnblockChannelPts(channelID int64) {
	a.blockedMu.Lock()
	delete(a.blockedChannels, channelID)
	a.blockedMu.Unlock()
}

func (a *UpdatesAdapter) channelPtsBlockedErr(channelID int64) error {
	a.blockedMu.Lock()
	defer a.blockedMu.Unlock()
	return a.blockedChannels[channelID]
}

func (a *UpdatesAdapter) checkBoundUser(ctx context.Context, userID int64) error {
	var boundTGID int64
	err := a.store.r(ctx).QueryRowContext(ctx, `SELECT bound_tg_id FROM account_meta WHERE id = 1`).Scan(&boundTGID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if boundTGID > 0 && userID != boundTGID {
		return fmt.Errorf("%w: userID %d != bound_tg_id %d", errBoundUserMismatch, userID, boundTGID)
	}
	return nil
}

// GetState implements updates.StateStorage.
func (a *UpdatesAdapter) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		if errors.Is(err, errBoundUserMismatch) {
			return updates.State{}, false, nil
		}
		return updates.State{}, false, err
	}
	var st updates.State
	var initialized int
	err := a.store.r(ctx).QueryRowContext(ctx, `
		SELECT pts, qts, date, seq, mtproto_initialized FROM sync_state WHERE id = 1
	`).Scan(&st.Pts, &st.Qts, &st.Date, &st.Seq, &initialized)
	if errors.Is(err, sql.ErrNoRows) {
		return updates.State{}, false, nil
	}
	if err != nil {
		return updates.State{}, false, err
	}
	if initialized == 0 {
		return updates.State{}, false, nil
	}
	return st, true, nil
}

// SetState implements updates.StateStorage.
// Matching gotd/td FileStorage semantics, SetState resets channel pts while preserving channel access hashes.
func (a *UpdatesAdapter) SetState(ctx context.Context, userID int64, state updates.State) error {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	tx, err := a.store.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO sync_state (id, pts, qts, date, seq, mtproto_initialized, updated_at)
		VALUES (1, ?, ?, ?, ?, 1, ?)
		ON CONFLICT(id) DO UPDATE SET
			pts = excluded.pts,
			qts = excluded.qts,
			date = excluded.date,
			seq = excluded.seq,
			mtproto_initialized = 1,
			updated_at = excluded.updated_at
	`, state.Pts, state.Qts, state.Date, state.Seq, now)
	if err != nil {
		return err
	}
	// Reset channel pts on fresh state initialization; access hashes remain persisted in peer_access_hashes.
	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_sync_state`); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *UpdatesAdapter) updateStateField(ctx context.Context, userID int64, query string, args ...any) error {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	res, err := a.store.w(ctx).ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("internalState not found")
	}
	return nil
}

// SetPts implements updates.StateStorage.
func (a *UpdatesAdapter) SetPts(ctx context.Context, userID int64, pts int) error {
	return a.updateStateField(ctx, userID,
		`UPDATE sync_state SET pts = ?, updated_at = ? WHERE id = 1 AND mtproto_initialized = 1`,
		pts, time.Now().UnixMilli(),
	)
}

// SetQts implements updates.StateStorage.
func (a *UpdatesAdapter) SetQts(ctx context.Context, userID int64, qts int) error {
	return a.updateStateField(ctx, userID,
		`UPDATE sync_state SET qts = ?, updated_at = ? WHERE id = 1 AND mtproto_initialized = 1`,
		qts, time.Now().UnixMilli(),
	)
}

// SetDate implements updates.StateStorage.
func (a *UpdatesAdapter) SetDate(ctx context.Context, userID int64, date int) error {
	return a.updateStateField(ctx, userID,
		`UPDATE sync_state SET date = ?, updated_at = ? WHERE id = 1 AND mtproto_initialized = 1`,
		date, time.Now().UnixMilli(),
	)
}

// SetSeq implements updates.StateStorage.
func (a *UpdatesAdapter) SetSeq(ctx context.Context, userID int64, seq int) error {
	return a.updateStateField(ctx, userID,
		`UPDATE sync_state SET seq = ?, updated_at = ? WHERE id = 1 AND mtproto_initialized = 1`,
		seq, time.Now().UnixMilli(),
	)
}

// SetDateSeq implements updates.StateStorage.
func (a *UpdatesAdapter) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return a.updateStateField(ctx, userID,
		`UPDATE sync_state SET date = ?, seq = ?, updated_at = ? WHERE id = 1 AND mtproto_initialized = 1`,
		date, seq, time.Now().UnixMilli(),
	)
}

// GetChannelPts implements updates.StateStorage.
func (a *UpdatesAdapter) GetChannelPts(ctx context.Context, userID, channelID int64) (int, bool, error) {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		if errors.Is(err, errBoundUserMismatch) {
			return 0, false, nil
		}
		return 0, false, err
	}
	var initialized int
	if err := a.store.r(ctx).QueryRowContext(ctx, `SELECT mtproto_initialized FROM sync_state WHERE id = 1`).Scan(&initialized); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if initialized == 0 {
		return 0, false, nil
	}
	var pts int
	err := a.store.r(ctx).QueryRowContext(ctx, `SELECT pts FROM channel_sync_state WHERE channel_id = ?`, channelID).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return pts, true, nil
}

// SetChannelPts implements updates.StateStorage.
func (a *UpdatesAdapter) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	if blockedErr := a.channelPtsBlockedErr(channelID); blockedErr != nil {
		return blockedErr
	}
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	var initialized int
	if err := a.store.w(ctx).QueryRowContext(ctx, `SELECT mtproto_initialized FROM sync_state WHERE id = 1`).Scan(&initialized); err != nil {
		return err
	}
	if initialized == 0 {
		return errors.New("user internalState does not exist")
	}

	var accessHash int64
	err := a.store.w(ctx).QueryRowContext(ctx,
		`SELECT access_hash FROM peer_access_hashes WHERE peer_kind = ? AND tg_id = ? AND min_only = 0`,
		peerKindChannel, channelID,
	).Scan(&accessHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	_, err = a.store.w(ctx).ExecContext(ctx, `
		INSERT INTO channel_sync_state (channel_id, pts, access_hash, inaccessible, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(channel_id) DO UPDATE SET
			pts = excluded.pts,
			access_hash = CASE WHEN excluded.access_hash != 0 THEN excluded.access_hash ELSE channel_sync_state.access_hash END,
			updated_at = excluded.updated_at
	`, channelID, pts, accessHash, time.Now().UnixMilli())
	return err
}

// ForEachChannels implements updates.StateStorage.
// Rows are materialized into memory before invoking f so callbacks may safely call back into the Store.
func (a *UpdatesAdapter) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	var initialized int
	if err := a.store.r(ctx).QueryRowContext(ctx, `SELECT mtproto_initialized FROM sync_state WHERE id = 1`).Scan(&initialized); err != nil {
		return err
	}
	if initialized == 0 {
		return errors.New("channels map does not exist")
	}

	rows, err := a.store.r(ctx).QueryContext(ctx, `SELECT channel_id, pts FROM channel_sync_state WHERE inaccessible = 0 ORDER BY channel_id ASC`)
	if err != nil {
		return err
	}
	type item struct {
		channelID int64
		pts       int
	}
	var list []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.channelID, &it.pts); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	for _, it := range list {
		if err := f(ctx, it.channelID, it.pts); err != nil {
			return err
		}
	}
	return nil
}

// SetChannelAccessHash implements updates.ChannelAccessHasher.
func (a *UpdatesAdapter) SetChannelAccessHash(ctx context.Context, userID, channelID, accessHash int64) error {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	tx, err := a.store.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO peer_access_hashes (peer_kind, tg_id, access_hash, min_only, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(peer_kind, tg_id) DO UPDATE SET
			access_hash = excluded.access_hash,
			min_only = 0,
			updated_at = excluded.updated_at
	`, peerKindChannel, channelID, accessHash, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE channel_sync_state SET access_hash = ?, updated_at = ? WHERE channel_id = ?
	`, accessHash, now, channelID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkChannelInaccessible marks a channel as inaccessible in channel_sync_state so
// ForEachChannels no longer attempts to track it across restarts.
func (a *UpdatesAdapter) MarkChannelInaccessible(ctx context.Context, channelID int64) error {
	_, err := a.store.w(ctx).ExecContext(ctx, `
		UPDATE channel_sync_state SET inaccessible = 1, updated_at = ? WHERE channel_id = ?
	`, time.Now().UnixMilli(), channelID)
	return err
}

// GetChannelAccessHash implements updates.ChannelAccessHasher.
func (a *UpdatesAdapter) GetChannelAccessHash(ctx context.Context, userID, channelID int64) (int64, bool, error) {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		if errors.Is(err, errBoundUserMismatch) {
			return 0, false, nil
		}
		return 0, false, err
	}
	var hash int64
	err := a.store.r(ctx).QueryRowContext(ctx, `
		SELECT access_hash FROM peer_access_hashes
		WHERE peer_kind = ? AND tg_id = ? AND min_only = 0
	`, peerKindChannel, channelID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return hash, true, nil
}

// SetUserAccessHash implements updates.UserAccessHasher.
func (a *UpdatesAdapter) SetUserAccessHash(ctx context.Context, userID, targetUserID, accessHash int64) error {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		return err
	}
	_, err := a.store.w(ctx).ExecContext(ctx, `
		INSERT INTO peer_access_hashes (peer_kind, tg_id, access_hash, min_only, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(peer_kind, tg_id) DO UPDATE SET
			access_hash = excluded.access_hash,
			min_only = 0,
			updated_at = excluded.updated_at
	`, peerKindUser, targetUserID, accessHash, time.Now().UnixMilli())
	return err
}

// GetUserAccessHash implements updates.UserAccessHasher.
func (a *UpdatesAdapter) GetUserAccessHash(ctx context.Context, userID, targetUserID int64) (int64, bool, error) {
	if err := a.checkBoundUser(ctx, userID); err != nil {
		if errors.Is(err, errBoundUserMismatch) {
			return 0, false, nil
		}
		return 0, false, err
	}
	var hash int64
	err := a.store.r(ctx).QueryRowContext(ctx, `
		SELECT access_hash FROM peer_access_hashes
		WHERE peer_kind = ? AND tg_id = ? AND min_only = 0
	`, peerKindUser, targetUserID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return hash, true, nil
}

// PeersStorage implements gotd/td peers.Storage backed by peer_access_hashes and sync_state.
type PeersStorage struct {
	store *Store
}

var _ peers.Storage = (*PeersStorage)(nil)

// NewPeersStorage creates a gotd peers.Storage adapter for s.
func NewPeersStorage(s *Store) *PeersStorage {
	return &PeersStorage{store: s}
}

func prefixToPeerKind(prefix string) string {
	switch prefix {
	case gotdUsersPrefix:
		return peerKindUser
	case gotdChatsPrefix:
		return peerKindChat
	case gotdChannelPrefix:
		return peerKindChannel
	default:
		return prefix
	}
}

func peerKindToPrefix(kind string) string {
	switch kind {
	case peerKindUser:
		return gotdUsersPrefix
	case peerKindChat:
		return gotdChatsPrefix
	case peerKindChannel:
		return gotdChannelPrefix
	default:
		return kind
	}
}

// Save implements peers.Storage.
func (p *PeersStorage) Save(ctx context.Context, key peers.Key, value peers.Value) error {
	kind := prefixToPeerKind(key.Prefix)
	_, err := p.store.w(ctx).ExecContext(ctx, `
		INSERT INTO peer_access_hashes (peer_kind, tg_id, access_hash, min_only, updated_at)
		VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(peer_kind, tg_id) DO UPDATE SET
			access_hash = excluded.access_hash,
			min_only = 0,
			updated_at = excluded.updated_at
	`, kind, key.ID, value.AccessHash, time.Now().UnixMilli())
	return err
}

// Find implements peers.Storage.
func (p *PeersStorage) Find(ctx context.Context, key peers.Key) (peers.Value, bool, error) {
	kind := prefixToPeerKind(key.Prefix)
	var hash int64
	err := p.store.r(ctx).QueryRowContext(ctx, `
		SELECT access_hash FROM peer_access_hashes
		WHERE peer_kind = ? AND tg_id = ? AND min_only = 0
	`, kind, key.ID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return peers.Value{}, false, nil
	}
	if err != nil {
		return peers.Value{}, false, err
	}
	return peers.Value{AccessHash: hash}, true, nil
}

// SavePhone implements peers.Storage.
func (p *PeersStorage) SavePhone(ctx context.Context, phone string, key peers.Key) error {
	kind := prefixToPeerKind(key.Prefix)
	now := time.Now().UnixMilli()
	tx, err := p.store.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if phone != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE peer_access_hashes SET phone = '' WHERE phone = ?`, phone); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO peer_access_hashes (peer_kind, tg_id, access_hash, min_only, phone, updated_at)
		VALUES (?, ?, 0, 1, ?, ?)
		ON CONFLICT(peer_kind, tg_id) DO UPDATE SET
			phone = excluded.phone,
			updated_at = excluded.updated_at
	`, kind, key.ID, phone, now); err != nil {
		return err
	}
	return tx.Commit()
}

// FindPhone implements peers.Storage.
func (p *PeersStorage) FindPhone(ctx context.Context, phone string) (peers.Key, peers.Value, bool, error) {
	if phone == "" {
		return peers.Key{}, peers.Value{}, false, nil
	}
	var kind string
	var id, hash int64
	err := p.store.r(ctx).QueryRowContext(ctx, `
		SELECT peer_kind, tg_id, access_hash
		FROM peer_access_hashes
		WHERE phone = ? AND min_only = 0
		LIMIT 1
	`, phone).Scan(&kind, &id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return peers.Key{}, peers.Value{}, false, nil
	}
	if err != nil {
		return peers.Key{}, peers.Value{}, false, err
	}
	return peers.Key{Prefix: peerKindToPrefix(kind), ID: id}, peers.Value{AccessHash: hash}, true, nil
}

// GetContactsHash implements peers.Storage.
func (p *PeersStorage) GetContactsHash(ctx context.Context) (int64, error) {
	var hash int64
	err := p.store.r(ctx).QueryRowContext(ctx, `SELECT contacts_hash FROM sync_state WHERE id = 1`).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return hash, err
}

// SaveContactsHash implements peers.Storage.
func (p *PeersStorage) SaveContactsHash(ctx context.Context, hash int64) error {
	_, err := p.store.w(ctx).ExecContext(ctx, `
		INSERT INTO sync_state (id, contacts_hash, updated_at)
		VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			contacts_hash = excluded.contacts_hash,
			updated_at = excluded.updated_at
	`, hash, time.Now().UnixMilli())
	return err
}
