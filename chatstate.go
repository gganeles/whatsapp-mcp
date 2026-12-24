package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// Keeping the unread count, "marked as unread" flag and archive flag of every chat in
// step with the phone, and changing them from here.
//
// WhatsApp syncs archive and read state between devices as "app state" mutations keyed by
// chat JID. Direct chats may be keyed by phone number (@s.whatsapp.net) or by LID (@lid),
// while this server stores them by phone number when it knows the mapping, so the JID the
// apps use is remembered in chats.app_jid and used when sending changes.

const (
	settingUnarchiveChats   = "unarchive_chats"     // "true" when new messages unarchive chats
	settingChatStateImport  = "chat_state_imported" // set once the one-time import has run
	appStatePatchSize       = 10                    // chats per app state patch
	appStatePatchPause      = time.Second           // pause between patches, against rate limits
	receiptPause            = 150 * time.Millisecond
	maxReceiptsPerChat      = 300
	minReceiptsPerChat      = 20
	chatStateImportDeadline = 2 * time.Minute
)

// handleChatStateEvent mirrors read and archive changes from WhatsApp into the store.
// It reports whether the event was one of those.
func (wa *WhatsApp) handleChatStateEvent(ctx context.Context, rawEvt any) bool {
	switch evt := rawEvt.(type) {
	case *events.Archive:
		chat := wa.rememberAppJID(ctx, evt.JID)
		wa.logStateErr(chat, wa.Store.SetArchived(ctx, chat.String(), isGroup(chat), evt.Action.GetArchived()))
	case *events.MarkChatAsRead:
		chat := wa.rememberAppJID(ctx, evt.JID)
		if evt.Action.GetRead() {
			upTo := time.Time{}
			if ts := evt.Action.GetMessageRange().GetLastMessageTimestamp(); ts > 0 {
				upTo = time.Unix(ts, 0)
			} else if evt.FromFullSync {
				upTo = evt.Timestamp
			}
			wa.logStateErr(chat, wa.Store.MarkReadUpTo(ctx, chat.String(), isGroup(chat), upTo))
		} else {
			wa.logStateErr(chat, wa.Store.SetMarkedUnread(ctx, chat.String(), isGroup(chat), true))
		}
	case *events.Pin:
		wa.rememberAppJID(ctx, evt.JID)
	case *events.Mute:
		wa.rememberAppJID(ctx, evt.JID)
	case *events.UnarchiveChatsSetting:
		v := "false"
		if evt.Action.GetUnarchiveChats() {
			v = "true"
		}
		_ = wa.Store.PutSetting(ctx, settingUnarchiveChats, v)
	case *events.Receipt:
		// Our own read receipts: the chat was read on the phone or another linked device.
		if !evt.IsFromMe || (evt.Type != types.ReceiptTypeRead && evt.Type != types.ReceiptTypeReadSelf) {
			return false
		}
		chat := wa.normalizeJID(ctx, evt.Chat)
		upTo := evt.Timestamp
		var newest time.Time
		for _, id := range evt.MessageIDs {
			if m, _ := wa.Store.GetMessage(ctx, chat.String(), id); m != nil && m.Timestamp.After(newest) {
				newest = m.Timestamp
			}
		}
		if !newest.IsZero() {
			upTo = newest
		}
		wa.logStateErr(chat, wa.Store.MarkReadUpTo(ctx, chat.String(), isGroup(chat), upTo))
	default:
		return false
	}
	return true
}

func (wa *WhatsApp) logStateErr(chat types.JID, err error) {
	if err != nil {
		wa.log.Warnf("Failed to store read/archive state of %s: %v", chat, err)
	}
}

func isGroup(jid types.JID) bool { return jid.Server == types.GroupServer }

// rememberAppJID records the JID WhatsApp used for a chat in a synced setting and returns
// the JID the chat is stored under.
func (wa *WhatsApp) rememberAppJID(ctx context.Context, appJID types.JID) types.JID {
	chat := wa.normalizeJID(ctx, appJID)
	if appJID.Server == types.DefaultUserServer || appJID.Server == types.HiddenUserServer {
		wa.logStateErr(chat, wa.Store.SetAppJID(ctx, chat.String(), false, appJID.ToNonAD().String()))
	}
	return chat
}

// countLiveMessage updates the unread count for a message that just arrived. existed tells
// whether it was already stored (a redelivery), in which case nothing changes.
func (wa *WhatsApp) countLiveMessage(ctx context.Context, m *Message, existed bool) {
	if m == nil || existed {
		return
	}
	chat, _ := types.ParseJID(m.ChatJID)
	if m.FromMe {
		// Writing in a chat on another device reads it there.
		wa.logStateErr(chat, wa.Store.MarkReadUpTo(ctx, m.ChatJID, isGroup(chat), time.Time{}))
		return
	}
	wa.logStateErr(chat, wa.Store.AddUnread(ctx, m.ChatJID))
	// Unless "Keep chats archived" is on, a new message takes a chat out of the archive.
	if v, _ := wa.Store.Setting(ctx, settingUnarchiveChats); v == "true" {
		wa.logStateErr(chat, wa.Store.SetArchived(ctx, m.ChatJID, isGroup(chat), false))
	}
}

// storeSyncedChatState records what a history sync says about a conversation.
func (wa *WhatsApp) storeSyncedChatState(ctx context.Context, tx *MessageStore, raw, chat types.JID, unread int, markedUnread, archived bool) error {
	if err := tx.SetSyncedState(ctx, chat.String(), isGroup(chat), unread, markedUnread, archived); err != nil {
		return err
	}
	if raw.Server == types.DefaultUserServer || raw.Server == types.HiddenUserServer {
		return tx.SetAppJID(ctx, chat.String(), false, raw.ToNonAD().String())
	}
	return nil
}

// importChatState fills in archive state for chats synced before this version, once.
// whatsmeow keeps the archive flag of every chat the phone ever archived in its own
// database. Unread counts from before can't be recovered without linking again, so they
// start at zero and are counted from here on.
func (wa *WhatsApp) importChatState() {
	ctx, cancel := context.WithTimeout(context.Background(), chatStateImportDeadline)
	defer cancel()
	if done, _ := wa.Store.Setting(ctx, settingChatStateImport); done != "" {
		return
	}
	own := wa.Client().Store.ID
	if own == nil {
		return
	}
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(wa.DataDir, "whatsapp.db")))
	if err != nil {
		wa.log.Warnf("Chat state import: %v", err)
		return
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT chat_jid, archived FROM whatsmeow_chat_settings WHERE our_jid = ?`, own.String())
	if err != nil {
		wa.log.Warnf("Chat state import: %v", err)
		return
	}
	type setting struct {
		jid      types.JID
		archived bool
	}
	var settings []setting
	for rows.Next() {
		var raw string
		var archived bool
		if rows.Scan(&raw, &archived) != nil {
			continue
		}
		if jid, err := types.ParseJID(raw); err == nil {
			settings = append(settings, setting{jid, archived})
		}
	}
	rows.Close()
	archivedCount := 0
	err = wa.Store.WithTx(ctx, func(tx *MessageStore) error {
		for _, s := range settings {
			chat := wa.normalizeJID(ctx, s.jid)
			if err := tx.SetArchived(ctx, chat.String(), isGroup(chat), s.archived); err != nil {
				return err
			}
			if s.jid.Server == types.DefaultUserServer || s.jid.Server == types.HiddenUserServer {
				if err := tx.SetAppJID(ctx, chat.String(), false, s.jid.ToNonAD().String()); err != nil {
					return err
				}
			}
			if s.archived {
				archivedCount++
			}
		}
		return nil
	})
	if err != nil {
		wa.log.Warnf("Chat state import: %v", err)
		return
	}
	wa.log.Infof("Chat state import: %d chat settings, %d archived chats", len(settings), archivedCount)
	_ = wa.Store.PutSetting(ctx, settingChatStateImport, time.Now().UTC().Format(time.RFC3339))
}

// appStateJID picks the JID to use for a chat in app state patches: the one the phone was
// seen using, else the form that already has synced settings, else the LID if known.
func (wa *WhatsApp) appStateJID(ctx context.Context, chat *Chat) (types.JID, error) {
	jid, err := types.ParseJID(chat.JID)
	if err != nil {
		return jid, err
	}
	if jid.Server != types.DefaultUserServer && jid.Server != types.HiddenUserServer {
		return jid, nil
	}
	if chat.AppJID != "" {
		if app, err := types.ParseJID(chat.AppJID); err == nil {
			return app, nil
		}
	}
	pn, lid := jid, types.EmptyJID
	if jid.Server == types.HiddenUserServer {
		lid, pn = jid, types.EmptyJID
		if p, err := wa.Client().Store.LIDs.GetPNForLID(ctx, jid); err == nil && !p.IsEmpty() {
			pn = p.ToNonAD()
		}
	} else if l, err := wa.Client().Store.LIDs.GetLIDForPN(ctx, jid); err == nil && !l.IsEmpty() {
		lid = l.ToNonAD()
	}
	for _, candidate := range []types.JID{lid, pn} {
		if candidate.IsEmpty() {
			continue
		}
		if cs, err := wa.Client().Store.ChatSettings.GetChatSettings(ctx, candidate); err == nil && cs.Found {
			return candidate, nil
		}
	}
	if !lid.IsEmpty() {
		return lid, nil
	}
	return pn, nil
}

// chatUpdate is one chat's share of a batch of app state changes.
type chatUpdate struct {
	mutations []appstate.MutationInfo
	err       error
}

// sendChatUpdates sends the mutations of many chats in a few paced patches. If a patch
// fails, its chats are retried one by one so each gets its own result. All updates go to
// the regular_low collection.
func (wa *WhatsApp) sendChatUpdates(ctx context.Context, updates []*chatUpdate) {
	wa.appStateMu.Lock()
	defer wa.appStateMu.Unlock()
	first := true
	send := func(batch []*chatUpdate) error {
		if !first {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(appStatePatchPause):
			}
		}
		first = false
		patch := appstate.PatchInfo{Type: appstate.WAPatchRegularLow}
		for _, u := range batch {
			patch.Mutations = append(patch.Mutations, u.mutations...)
		}
		return wa.Client().SendAppState(ctx, patch)
	}
	for start := 0; start < len(updates); start += appStatePatchSize {
		batch := updates[start:min(start+appStatePatchSize, len(updates))]
		err := send(batch)
		if err == nil {
			continue
		}
		if len(batch) == 1 || ctx.Err() != nil {
			for _, u := range batch {
				u.err = err
			}
			continue
		}
		wa.log.Warnf("App state patch for %d chats failed (%v); retrying them one at a time", len(batch), err)
		for _, u := range batch {
			u.err = send([]*chatUpdate{u})
		}
	}
}

// readReceiptType returns the receipt to send when reading messages: "read" (blue ticks)
// only if the account's read receipts privacy setting is on, else "read-self", which only
// tells the user's own devices. If the setting can't be fetched, blue ticks aren't sent.
func (wa *WhatsApp) readReceiptType(ctx context.Context) (types.ReceiptType, string) {
	settings, err := wa.Client().TryFetchPrivacySettings(ctx, false)
	if err != nil {
		wa.log.Warnf("Couldn't fetch privacy settings, so read receipts stay private: %v", err)
		return types.ReceiptTypeReadSelf, "unknown"
	}
	if settings.ReadReceipts == types.PrivacySettingAll {
		return types.ReceiptTypeRead, "on"
	}
	return types.ReceiptTypeReadSelf, "off"
}

// sendReadReceipts sends receipts for the newest incoming messages of a chat, at least
// the ones counted as unread. In groups one receipt goes to each sender.
func (wa *WhatsApp) sendReadReceipts(ctx context.Context, chat *Chat, target types.JID, kind types.ReceiptType) (int, error) {
	n := min(max(chat.UnreadCount, minReceiptsPerChat), maxReceiptsPerChat)
	msgs, err := wa.Store.LatestIncoming(ctx, chat.JID, n)
	if err != nil || len(msgs) == 0 {
		return 0, err
	}
	type group struct {
		sender types.JID
		ids    []types.MessageID
		newest time.Time
	}
	var order []string
	bySender := map[string]*group{}
	for _, m := range msgs {
		key := ""
		if chat.IsGroup {
			key = m.SenderJID
		}
		g := bySender[key]
		if g == nil {
			g = &group{}
			if chat.IsGroup {
				g.sender, _ = types.ParseJID(m.SenderJID)
			}
			bySender[key] = g
			order = append(order, key)
		}
		g.ids = append(g.ids, m.ID)
	}
	sent := 0
	now := time.Now()
	for i, key := range order {
		g := bySender[key]
		if chat.IsGroup && g.sender.IsEmpty() {
			continue
		}
		if i > 0 {
			time.Sleep(receiptPause)
		}
		if err = wa.Client().MarkRead(ctx, g.ids, now, target, g.sender, kind); err != nil {
			return sent, fmt.Errorf("read receipt failed: %w", err)
		}
		sent += len(g.ids)
	}
	return sent, nil
}

// errNoChat is returned for a chat input that doesn't match any stored chat.
var errNoChat = errors.New("no chat found")

// findChat looks up a resolved chat, trying the other of its phone number and LID forms
// when it isn't stored under the first.
func (wa *WhatsApp) findChat(ctx context.Context, jid types.JID) (*Chat, error) {
	chat, err := wa.Store.GetChat(ctx, jid.String())
	if err != nil || chat != nil {
		return chat, err
	}
	var alt types.JID
	switch jid.Server {
	case types.DefaultUserServer:
		alt, _ = wa.Client().Store.LIDs.GetLIDForPN(ctx, jid)
	case types.HiddenUserServer:
		alt, _ = wa.Client().Store.LIDs.GetPNForLID(ctx, jid)
	}
	if !alt.IsEmpty() {
		if chat, err = wa.Store.GetChat(ctx, alt.ToNonAD().String()); err != nil || chat != nil {
			return chat, err
		}
	}
	return nil, errNoChat
}
