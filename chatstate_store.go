package main

import (
	"context"
	"database/sql"
	"time"
)

// Read and archive state of chats. WhatsApp keeps these in sync between the phone and
// linked devices; the handlers in chatstate.go mirror every change into these columns.

// ensureChat creates an empty chat row so state can be recorded before any message arrives.
func (s *MessageStore) ensureChat(ctx context.Context, jid string, isGroup bool) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO chats (jid, is_group) VALUES (?, ?) ON CONFLICT (jid) DO NOTHING`, jid, isGroup)
	return err
}

// SetArchived records whether a chat is archived.
func (s *MessageStore) SetArchived(ctx context.Context, jid string, isGroup, archived bool) error {
	if err := s.ensureChat(ctx, jid, isGroup); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx, `UPDATE chats SET archived = ? WHERE jid = ?`, archived, jid)
	return err
}

// SetMarkedUnread records the "mark as unread" flag of a chat.
func (s *MessageStore) SetMarkedUnread(ctx context.Context, jid string, isGroup, marked bool) error {
	if err := s.ensureChat(ctx, jid, isGroup); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx, `UPDATE chats SET marked_unread = ? WHERE jid = ?`, marked, jid)
	return err
}

// MarkReadUpTo records that everything in a chat up to and including upTo was read:
// it clears the "marked as unread" flag and counts as unread only incoming messages
// newer than upTo. A zero upTo means everything was read.
func (s *MessageStore) MarkReadUpTo(ctx context.Context, jid string, isGroup bool, upTo time.Time) error {
	if err := s.ensureChat(ctx, jid, isGroup); err != nil {
		return err
	}
	if upTo.IsZero() {
		_, err := s.q.ExecContext(ctx, `UPDATE chats SET unread_count = 0, marked_unread = 0 WHERE jid = ?`, jid)
		return err
	}
	_, err := s.q.ExecContext(ctx, `
		UPDATE chats SET marked_unread = 0, unread_count = MIN(unread_count, (
			SELECT COUNT(*) FROM messages WHERE chat_jid = ? AND from_me = 0 AND deleted = 0 AND timestamp > ?
		)) WHERE jid = ?`, jid, upTo.Unix(), jid)
	return err
}

// AddUnread counts one more unread incoming message in a chat.
func (s *MessageStore) AddUnread(ctx context.Context, jid string) error {
	_, err := s.q.ExecContext(ctx, `UPDATE chats SET unread_count = unread_count + 1 WHERE jid = ?`, jid)
	return err
}

// SetSyncedState records the unread count and flags WhatsApp sends in a history sync.
func (s *MessageStore) SetSyncedState(ctx context.Context, jid string, isGroup bool, unread int, markedUnread, archived bool) error {
	if err := s.ensureChat(ctx, jid, isGroup); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx, `UPDATE chats SET unread_count = ?, marked_unread = ?, archived = ? WHERE jid = ?`,
		unread, markedUnread, archived, jid)
	return err
}

// SetAppJID records the JID WhatsApp's apps use for a chat in synced settings.
func (s *MessageStore) SetAppJID(ctx context.Context, jid string, isGroup bool, appJID string) error {
	if err := s.ensureChat(ctx, jid, isGroup); err != nil {
		return err
	}
	_, err := s.q.ExecContext(ctx, `UPDATE chats SET app_jid = ? WHERE jid = ?`, appJID, jid)
	return err
}

// MessageExists reports whether a message is already stored.
func (s *MessageStore) MessageExists(ctx context.Context, chatJID, id string) (bool, error) {
	var n int
	err := s.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE chat_jid = ? AND id = ?`, chatJID, id).Scan(&n)
	return n > 0, err
}

// LatestMessage returns the newest stored message in a chat, or nil.
func (s *MessageStore) LatestMessage(ctx context.Context, chatJID string) (*Message, error) {
	msgs, err := s.queryMessages(ctx, "WHERE m.chat_jid = ? ORDER BY m.timestamp DESC, m.rowid DESC LIMIT 1", chatJID)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	return &msgs[0], nil
}

// LatestIncoming returns up to n of the newest incoming messages in a chat, newest first.
func (s *MessageStore) LatestIncoming(ctx context.Context, chatJID string, n int) ([]Message, error) {
	return s.queryMessages(ctx, "WHERE m.chat_jid = ? AND m.from_me = 0 AND m.deleted = 0 ORDER BY m.timestamp DESC, m.rowid DESC LIMIT ?", chatJID, n)
}

// Setting reads a value from the settings table, or "" when it isn't set.
func (s *MessageStore) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// PutSetting stores a value in the settings table.
func (s *MessageStore) PutSetting(ctx context.Context, key, value string) error {
	_, err := s.q.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
