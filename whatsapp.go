package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// WhatsApp wraps a whatsmeow client and mirrors everything it receives into the MessageStore.
type WhatsApp struct {
	Store    *MessageStore
	DataDir  string
	FilesDir string // the only folder file tools may read from or write to
	Phone    string // the account's number; pairing with any other number is rejected
	log      waLog.Logger

	container *sqlstore.Container
	clientMu  sync.RWMutex
	client    *whatsmeow.Client // replaced with a fresh one when WhatsApp removes the device

	mu        sync.Mutex
	pairCode  string // phone pairing code while pairing, empty otherwise
	qrCode    string // latest QR code while pairing, empty otherwise
	qrPath    string
	pairErr   error
	pairing   bool
	syncCount int // history sync batches processed since start
	removed   *deviceRemoval
	tempBan   string // latest temporary ban notice from WhatsApp, if any

	conn connState

	appStateMu sync.Mutex // one batch of archive/read changes at a time

	groupMu    sync.Mutex
	groupNames map[types.JID]string // known group names; "" means a lookup is pending or failed
}

var setDeviceProps sync.Once

// NewWhatsApp opens the account stored in dataDir. phone is the account's number (digits only).
func NewWhatsApp(ctx context.Context, dataDir, phone string, log waLog.Logger) (*WhatsApp, error) {
	filesDir := filepath.Join(dataDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return nil, err
	}
	setDeviceProps.Do(func() {
		// Ask for as much history as the phone is willing to share when pairing.
		store.DeviceProps.RequireFullSync = proto.Bool(true)
		store.DeviceProps.HistorySyncConfig.FullSyncDaysLimit = proto.Uint32(3650)
		store.DeviceProps.HistorySyncConfig.FullSyncSizeMbLimit = proto.Uint32(10240)
		store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
		store.SetOSInfo("WhatsApp MCP", [3]uint32{0, 1, 0})
	})

	sessionDB := filepath.Join(dataDir, "whatsapp.db")
	container, err := sqlstore.New(ctx, "sqlite", sqliteDSN(sessionDB), log.Sub("Database"))
	if err != nil {
		return nil, fmt.Errorf("failed to open session database: %w", err)
	}
	restrictPermissions(sessionDB)
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load device: %w", err)
	}
	msgStore, err := OpenMessageStore(filepath.Join(dataDir, "messages.db"))
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %w", err)
	}
	wa := &WhatsApp{
		Store:    msgStore,
		DataDir:  dataDir,
		FilesDir: filesDir,
		Phone:    phone,
		qrPath:   filepath.Join(dataDir, "login-qr.png"),
		log:      log,

		container:  container,
		groupNames: make(map[types.JID]string),
		conn:       connState{stop: make(chan struct{})},
	}
	wa.client = wa.newClient(device)
	return wa, nil
}

// deviceRemoval records that WhatsApp unlinked this device while the server was running.
type deviceRemoval struct {
	Reason string
	At     time.Time
}

func (wa *WhatsApp) newClient(device *store.Device) *whatsmeow.Client {
	c := whatsmeow.NewClient(device, wa.log.Sub("Client"))
	// Keep retrying in the background when the network isn't up yet at startup.
	c.InitialAutoReconnect = true
	c.AddEventHandler(func(evt any) { wa.handleEvent(c, evt) })
	return c
}

// Client returns the current whatsmeow client. Don't keep it around: it is replaced
// when WhatsApp removes the linked device, because whatsmeow can't reuse a deleted device.
func (wa *WhatsApp) Client() *whatsmeow.Client {
	wa.clientMu.RLock()
	defer wa.clientMu.RUnlock()
	return wa.client
}

// resetDevice replaces the client stale with one holding a brand new, unpaired device,
// so pairing can start over. whatsmeow deletes a device's keys, sessions and contacts when
// it is logged out and then refuses every call on it with store.ErrDeviceDeleted, so the
// old device can't be paired again. The message database is separate and is kept.
// Nothing happens if stale was already replaced.
func (wa *WhatsApp) resetDevice(stale *whatsmeow.Client) {
	wa.clientMu.Lock()
	old := wa.client
	if old != stale {
		wa.clientMu.Unlock()
		return
	}
	wa.client = wa.newClient(wa.container.NewDevice())
	wa.clientMu.Unlock()

	old.RemoveEventHandlers()
	old.Disconnect()
	wa.groupMu.Lock()
	wa.groupNames = make(map[types.JID]string)
	wa.groupMu.Unlock()
	wa.log.Infof("Started a fresh device; call pair_device to link the account again")
}

// Removal reports whether WhatsApp removed this device since the server started.
func (wa *WhatsApp) Removal() *deviceRemoval {
	wa.mu.Lock()
	defer wa.mu.Unlock()
	return wa.removed
}

// TempBan returns the latest temporary ban notice from WhatsApp, if any.
func (wa *WhatsApp) TempBan() string {
	wa.mu.Lock()
	defer wa.mu.Unlock()
	return wa.tempBan
}

// NotLinkedError explains why the tools can't use WhatsApp right now.
func (wa *WhatsApp) NotLinkedError() error {
	if r := wa.Removal(); r != nil {
		return fmt.Errorf("WhatsApp removed this linked device at %s (reason: %s). "+
			"Call pair_device to link it again; stored chats and messages are kept",
			r.At.Format(time.RFC3339), r.Reason)
	}
	return errors.New("WhatsApp isn't linked yet. Use pair_device to link it")
}

// Connect connects to WhatsApp using the stored session. It fails if the device isn't paired yet.
func (wa *WhatsApp) Connect() error {
	if !wa.LoggedIn() {
		return errors.New("not paired with a phone yet")
	}
	return wa.Client().Connect()
}

// StartPairing links this device to a WhatsApp account. With a phone number (international
// format, digits only) it returns an 8-character pairing code to type into WhatsApp on the
// phone under Linked devices > Link with phone number instead. A QR code is generated
// either way and kept as a fallback; onQR is called for every new QR code.
//
// Pairing stays open for about 160 seconds, after which StartPairing has to be called again.
func (wa *WhatsApp) StartPairing(ctx context.Context, phone string, onQR func(code string)) (pairCode string, err error) {
	if wa.LoggedIn() {
		return "", errors.New("already paired; log out first to link a different account")
	}
	// A device WhatsApp removed (or a failed pairing) can't be paired again; start fresh.
	if c := wa.Client(); c.Store.Deleted {
		wa.resetDevice(c)
	}
	wa.mu.Lock()
	if wa.pairing {
		code := wa.pairCode
		wa.mu.Unlock()
		if phone != "" && code != "" {
			return code, nil
		}
		if phone == "" {
			return "", nil
		}
		// A QR-only pairing is running; restart it so we can request a code.
		wa.Client().Disconnect()
		wa.waitPairingDone(5 * time.Second)
		wa.mu.Lock()
	}
	wa.pairing = true
	wa.pairErr = nil
	wa.pairCode = ""
	wa.mu.Unlock()

	fail := func(err error) (string, error) {
		wa.mu.Lock()
		wa.pairing = false
		wa.pairErr = err
		wa.mu.Unlock()
		return "", err
	}
	// The QR channel needs a context that outlives this call; the channel closes by itself
	// when pairing succeeds or times out.
	qrChan, err := wa.Client().GetQRChannel(context.Background())
	if err != nil {
		return fail(err)
	}
	if err = wa.Client().Connect(); err != nil {
		return fail(err)
	}
	ready := make(chan struct{})
	go wa.consumeQR(qrChan, ready, onQR)

	select {
	case <-ready:
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(30 * time.Second):
		return fail(errors.New("timed out waiting for WhatsApp to start pairing"))
	}
	if phone == "" {
		return "", nil
	}
	code, err := wa.Client().PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		wa.mu.Lock()
		wa.pairErr = fmt.Errorf("failed to request pairing code: %w", err)
		wa.mu.Unlock()
		return "", wa.pairErr
	}
	wa.mu.Lock()
	wa.pairCode = code
	wa.mu.Unlock()
	return code, nil
}

func (wa *WhatsApp) consumeQR(qrChan <-chan whatsmeow.QRChannelItem, ready chan struct{}, onQR func(string)) {
	first := true
	for item := range qrChan {
		wa.mu.Lock()
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			wa.qrCode = item.Code
			_ = qrcode.WriteFile(item.Code, qrcode.Medium, 512, wa.qrPath)
		case whatsmeow.QRChannelSuccess.Event:
			wa.qrCode, wa.pairCode = "", ""
			_ = os.Remove(wa.qrPath)
			if id := wa.Client().Store.ID; id != nil && wa.Phone != "" && id.User != wa.Phone {
				// Someone linked a different WhatsApp account than this one belongs to.
				wa.pairErr = fmt.Errorf("the phone that was linked is +%s, but this account is +%s; it has been unlinked", id.User, wa.Phone)
				wa.log.Warnf("%v", wa.pairErr)
				go wa.unlinkWrongNumber()
			} else {
				wa.log.Infof("Pairing successful")
			}
		default:
			wa.qrCode, wa.pairCode = "", ""
			_ = os.Remove(wa.qrPath)
			if item.Error != nil {
				wa.pairErr = item.Error
			} else {
				wa.pairErr = fmt.Errorf("pairing ended: %s", item.Event)
			}
			wa.log.Warnf("Pairing ended: %v", wa.pairErr)
		}
		wa.mu.Unlock()
		if item.Event == whatsmeow.QRChannelEventCode && onQR != nil {
			onQR(item.Code)
		}
		if first {
			first = false
			close(ready)
		}
	}
	wa.mu.Lock()
	wa.pairing = false
	wa.mu.Unlock()
}

// unlinkWrongNumber removes a device that was paired with a number other than the account's.
func (wa *WhatsApp) unlinkWrongNumber() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for !wa.Client().IsLoggedIn() && ctx.Err() == nil {
		time.Sleep(200 * time.Millisecond)
	}
	if err := wa.Client().Logout(ctx); err != nil {
		wa.Client().Disconnect()
		_ = wa.Client().Store.Delete(ctx)
	}
}

func (wa *WhatsApp) LoggedIn() bool {
	return wa.Client().Store.ID != nil && (wa.Phone == "" || wa.Client().Store.ID.User == wa.Phone)
}

func (wa *WhatsApp) waitPairingDone(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		wa.mu.Lock()
		done := !wa.pairing
		wa.mu.Unlock()
		if done {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// WaitForLogin blocks until pairing finishes, returning nil once the device is paired.
func (wa *WhatsApp) WaitForLogin(ctx context.Context) error {
	for {
		_, _, _, pairing, err := wa.PairingState()
		if wa.LoggedIn() {
			return nil
		}
		if !pairing {
			if err == nil {
				err = errors.New("pairing ended")
			}
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// PairingState returns the current pairing code and QR code (if pairing is in progress) and the last pairing error.
func (wa *WhatsApp) PairingState() (pairCode, qr, qrPath string, pairing bool, err error) {
	wa.mu.Lock()
	defer wa.mu.Unlock()
	return wa.pairCode, wa.qrCode, wa.qrPath, wa.pairing, wa.pairErr
}

func (wa *WhatsApp) SyncCount() int {
	wa.mu.Lock()
	defer wa.mu.Unlock()
	return wa.syncCount
}

func (wa *WhatsApp) Close() {
	wa.conn.stopOnce.Do(func() { close(wa.conn.stop) })
	wa.Client().Disconnect()
	_ = wa.Store.Close()
}

// handleEvent handles an event from client c, which may already have been replaced.
func (wa *WhatsApp) handleEvent(c *whatsmeow.Client, rawEvt any) {
	ctx := context.Background()
	if c == wa.Client() && wa.handleConnEvent(rawEvt) {
		return
	}
	if wa.handleChatStateEvent(ctx, rawEvt) {
		return
	}
	switch evt := rawEvt.(type) {
	case *events.Message:
		existed, _ := wa.Store.MessageExists(ctx, wa.normalizeJID(ctx, evt.Info.Chat).String(), evt.Info.ID)
		wa.countLiveMessage(ctx, wa.storeMessage(ctx, wa.Store, evt), existed)
	case *events.HistorySync:
		wa.storeHistorySync(ctx, evt.Data)
	case *events.Connected:
		wa.log.Infof("Connected to WhatsApp")
		go wa.refreshGroups(ctx)
		go wa.importChatState()
	case *events.GroupInfo:
		if evt.Name != nil {
			wa.setGroupName(ctx, evt.JID, evt.Name.Name)
		}
	case *events.JoinedGroup:
		wa.setGroupName(ctx, evt.JID, evt.GroupName.Name)
	case *events.LoggedOut:
		wa.log.Warnf("Logged out from WhatsApp (reason: %s); link the account again with pair_device or the login command", evt.Reason)
		wa.mu.Lock()
		wa.removed = &deviceRemoval{Reason: evt.Reason.String(), At: time.Now()}
		wa.mu.Unlock()
		// Runs separately: whatsmeow is still dispatching this event and deleting the device.
		go wa.resetDevice(c)
	case *events.TemporaryBan:
		wa.log.Warnf("WhatsApp temporarily banned this account: %s", evt)
		wa.mu.Lock()
		wa.tempBan = evt.String()
		wa.mu.Unlock()
	case *events.PairSuccess:
		wa.mu.Lock()
		wa.removed, wa.tempBan = nil, ""
		wa.mu.Unlock()
	}
}

// refreshGroups fetches the names of all joined groups, since messages don't carry them.
func (wa *WhatsApp) refreshGroups(ctx context.Context) {
	groups, err := wa.Client().GetJoinedGroups(ctx)
	if err != nil {
		wa.log.Warnf("Failed to fetch joined groups: %v", err)
		return
	}
	for _, g := range groups {
		wa.setGroupName(ctx, g.JID, g.Name)
	}
}

func (wa *WhatsApp) setGroupName(ctx context.Context, jid types.JID, name string) {
	wa.groupMu.Lock()
	wa.groupNames[jid] = name
	wa.groupMu.Unlock()
	_ = wa.Store.UpsertChat(ctx, jid.String(), name, true, time.Time{})
}

// normalizeJID maps LID-addressed users to their phone-number JID when the mapping is
// known, so the same person doesn't show up as two different chats.
func (wa *WhatsApp) normalizeJID(ctx context.Context, jid types.JID) types.JID {
	if jid.Server == types.HiddenUserServer {
		if pn, err := wa.Client().Store.LIDs.GetPNForLID(ctx, jid); err == nil && !pn.IsEmpty() {
			return pn.ToNonAD()
		}
	}
	return jid.ToNonAD()
}

// ContactName returns the best known display name for a user JID.
func (wa *WhatsApp) ContactName(ctx context.Context, jid types.JID) string {
	for _, candidate := range []types.JID{jid.ToNonAD(), wa.normalizeJID(ctx, jid)} {
		info, err := wa.Client().Store.Contacts.GetContact(ctx, candidate)
		if err != nil || !info.Found {
			continue
		}
		for _, name := range []string{info.FullName, info.FirstName, info.PushName, info.BusinessName} {
			if name != "" {
				return name
			}
		}
	}
	return ""
}

// chatName returns a display name for a chat without blocking on the network: unknown
// group names are looked up in the background and filled in when they arrive.
func (wa *WhatsApp) chatName(ctx context.Context, st *MessageStore, chat types.JID) string {
	if chat.Server != types.GroupServer {
		if name := wa.ContactName(ctx, chat); name != "" {
			return name
		}
		if chat.Server == types.DefaultUserServer {
			return "+" + chat.User
		}
		return ""
	}
	wa.groupMu.Lock()
	name, known := wa.groupNames[chat]
	if !known {
		wa.groupNames[chat] = ""
	}
	wa.groupMu.Unlock()
	if known {
		return name
	}
	if name, _ = st.ChatName(ctx, chat.String()); name != "" {
		wa.groupMu.Lock()
		wa.groupNames[chat] = name
		wa.groupMu.Unlock()
		return name
	}
	if wa.Client().IsConnected() {
		go func() {
			if info, err := wa.Client().GetGroupInfo(context.Background(), chat); err == nil {
				wa.setGroupName(context.Background(), chat, info.Name)
			}
		}()
	}
	return ""
}

// storeMessage stores a message and returns it, or nil if it isn't one that gets stored.
func (wa *WhatsApp) storeMessage(ctx context.Context, st *MessageStore, evt *events.Message) *Message {
	chat := wa.normalizeJID(ctx, evt.Info.Chat)
	if chat.Server == types.BroadcastServer && chat.User == "status" {
		return nil // skip status updates
	}
	sender := wa.normalizeJID(ctx, evt.Info.Sender)
	if !evt.Info.SenderAlt.IsEmpty() && sender.Server == types.HiddenUserServer {
		sender = evt.Info.SenderAlt.ToNonAD()
	}

	// Edits and deletes arrive as protocol messages that point at an earlier message.
	if pm := evt.Message.GetProtocolMessage(); pm != nil {
		target := pm.GetKey().GetID()
		switch pm.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if text, _ := extractContent(pm.GetEditedMessage()); text != "" {
				_ = st.EditMessage(ctx, chat.String(), target, text)
			}
		case waE2E.ProtocolMessage_REVOKE:
			_ = st.DeleteMessage(ctx, chat.String(), target)
		}
		return nil
	}

	m := buildMessage(evt.Message)
	if m == nil {
		return nil
	}
	m.ChatJID = chat.String()
	m.ID = evt.Info.ID
	m.SenderJID = sender.String()
	m.FromMe = evt.Info.IsFromMe
	m.Timestamp = evt.Info.Timestamp
	m.SenderName = evt.Info.PushName
	if m.FromMe {
		m.SenderName = "me"
	} else if name := wa.ContactName(ctx, sender); name != "" {
		m.SenderName = name
	}

	if err := st.UpsertChat(ctx, m.ChatJID, wa.chatName(ctx, st, chat), chat.Server == types.GroupServer, m.Timestamp); err != nil {
		wa.log.Warnf("Failed to store chat %s: %v", m.ChatJID, err)
	}
	if err := st.SaveMessage(ctx, m); err != nil {
		wa.log.Warnf("Failed to store message %s: %v", m.ID, err)
		return nil
	}
	return m
}

func (wa *WhatsApp) storeHistorySync(ctx context.Context, data *waHistorySync.HistorySync) {
	wa.mu.Lock()
	wa.syncCount++
	wa.mu.Unlock()
	stored := 0
	// Bootstrap, full and recent syncs carry each chat's current unread count and flags.
	withState := false
	switch data.GetSyncType() {
	case waHistorySync.HistorySync_INITIAL_BOOTSTRAP, waHistorySync.HistorySync_FULL, waHistorySync.HistorySync_RECENT:
		withState = true
	}
	err := wa.Store.WithTx(ctx, func(tx *MessageStore) error {
		for _, conv := range data.GetConversations() {
			chatJID, err := types.ParseJID(conv.GetID())
			if err != nil {
				continue
			}
			normalized := wa.normalizeJID(ctx, chatJID)
			name := conv.GetName()
			if name == "" {
				name = conv.GetDisplayName()
			}
			if name == "" {
				name = wa.chatName(ctx, tx, normalized)
			} else if normalized.Server == types.GroupServer {
				wa.groupMu.Lock()
				wa.groupNames[normalized] = name
				wa.groupMu.Unlock()
			}
			var last time.Time
			if ts := conv.GetConversationTimestamp(); ts > 0 {
				last = time.Unix(int64(ts), 0)
			}
			if err = tx.UpsertChat(ctx, normalized.String(), name, normalized.Server == types.GroupServer, last); err != nil {
				return err
			}
			if withState {
				if err = wa.storeSyncedChatState(ctx, tx, chatJID, normalized, int(conv.GetUnreadCount()),
					conv.GetMarkedAsUnread(), conv.GetArchived()); err != nil {
					return err
				}
			}
			for _, hm := range conv.GetMessages() {
				evt, err := wa.Client().ParseWebMessage(chatJID, hm.GetMessage())
				if err != nil {
					continue
				}
				wa.storeMessage(ctx, tx, evt)
				stored++
			}
		}
		return nil
	})
	if err != nil {
		wa.log.Errorf("Failed to store history sync: %v", err)
		return
	}
	wa.log.Infof("History sync (%s): stored %d messages from %d conversations",
		data.GetSyncType(), stored, len(data.GetConversations()))
}

// buildMessage turns a WhatsApp message into a storable Message, or nil for
// message kinds that aren't worth keeping (reactions, receipts, key distribution, ...).
func buildMessage(msg *waE2E.Message) *Message {
	if msg == nil {
		return nil
	}
	text, kind := extractContent(msg)
	if kind == "" {
		return nil
	}
	m := &Message{Type: kind, Text: text}
	if ctxInfo := contextInfo(msg); ctxInfo != nil {
		m.QuotedID = ctxInfo.GetStanzaID()
	}
	switch {
	case msg.ImageMessage != nil:
		m.MediaType, m.MimeType = "image", msg.ImageMessage.GetMimetype()
		m.Raw, _ = proto.Marshal(&waE2E.Message{ImageMessage: msg.ImageMessage})
	case msg.VideoMessage != nil:
		m.MediaType, m.MimeType = "video", msg.VideoMessage.GetMimetype()
		m.Raw, _ = proto.Marshal(&waE2E.Message{VideoMessage: msg.VideoMessage})
	case msg.AudioMessage != nil:
		m.MediaType, m.MimeType = "audio", msg.AudioMessage.GetMimetype()
		m.Raw, _ = proto.Marshal(&waE2E.Message{AudioMessage: msg.AudioMessage})
	case msg.DocumentMessage != nil:
		m.MediaType, m.MimeType = "document", msg.DocumentMessage.GetMimetype()
		m.FileName = msg.DocumentMessage.GetFileName()
		m.Raw, _ = proto.Marshal(&waE2E.Message{DocumentMessage: msg.DocumentMessage})
	case msg.StickerMessage != nil:
		m.MediaType, m.MimeType = "sticker", msg.StickerMessage.GetMimetype()
		m.Raw, _ = proto.Marshal(&waE2E.Message{StickerMessage: msg.StickerMessage})
	}
	return m
}

// extractContent returns the human readable text of a message and its kind.
// An empty kind means the message has no user-visible content.
func extractContent(msg *waE2E.Message) (text, kind string) {
	switch {
	case msg == nil:
		return "", ""
	case msg.Conversation != nil:
		return msg.GetConversation(), "text"
	case msg.ExtendedTextMessage != nil:
		return msg.ExtendedTextMessage.GetText(), "text"
	case msg.ImageMessage != nil:
		return msg.ImageMessage.GetCaption(), "image"
	case msg.VideoMessage != nil:
		if msg.VideoMessage.GetGifPlayback() {
			return msg.VideoMessage.GetCaption(), "gif"
		}
		return msg.VideoMessage.GetCaption(), "video"
	case msg.AudioMessage != nil:
		if msg.AudioMessage.GetPTT() {
			return "", "voice_note"
		}
		return "", "audio"
	case msg.DocumentMessage != nil:
		return msg.DocumentMessage.GetCaption(), "document"
	case msg.StickerMessage != nil:
		return "", "sticker"
	case msg.LocationMessage != nil:
		l := msg.LocationMessage
		return strings.TrimSpace(fmt.Sprintf("%s %s (%f, %f)", l.GetName(), l.GetAddress(), l.GetDegreesLatitude(), l.GetDegreesLongitude())), "location"
	case msg.LiveLocationMessage != nil:
		l := msg.LiveLocationMessage
		return fmt.Sprintf("live location (%f, %f)", l.GetDegreesLatitude(), l.GetDegreesLongitude()), "location"
	case msg.ContactMessage != nil:
		return msg.ContactMessage.GetDisplayName(), "contact"
	case msg.ContactsArrayMessage != nil:
		var names []string
		for _, c := range msg.ContactsArrayMessage.GetContacts() {
			names = append(names, c.GetDisplayName())
		}
		return strings.Join(names, ", "), "contact"
	case msg.PollCreationMessage != nil, msg.PollCreationMessageV2 != nil, msg.PollCreationMessageV3 != nil:
		poll := msg.GetPollCreationMessage()
		if poll == nil {
			poll = msg.GetPollCreationMessageV2()
		}
		if poll == nil {
			poll = msg.GetPollCreationMessageV3()
		}
		var opts []string
		for _, o := range poll.GetOptions() {
			opts = append(opts, o.GetOptionName())
		}
		return poll.GetName() + " [" + strings.Join(opts, " / ") + "]", "poll"
	case msg.EventMessage != nil:
		return msg.EventMessage.GetName() + " " + msg.EventMessage.GetDescription(), "event"
	}
	return "", ""
}

func contextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	switch {
	case msg.ExtendedTextMessage != nil:
		return msg.ExtendedTextMessage.GetContextInfo()
	case msg.ImageMessage != nil:
		return msg.ImageMessage.GetContextInfo()
	case msg.VideoMessage != nil:
		return msg.VideoMessage.GetContextInfo()
	case msg.AudioMessage != nil:
		return msg.AudioMessage.GetContextInfo()
	case msg.DocumentMessage != nil:
		return msg.DocumentMessage.GetContextInfo()
	case msg.StickerMessage != nil:
		return msg.StickerMessage.GetContextInfo()
	}
	return nil
}

// RequestHistory asks the phone for older messages in a chat. The messages arrive
// asynchronously as a history sync and are stored automatically.
func (wa *WhatsApp) RequestHistory(ctx context.Context, chat types.JID, count int) error {
	oldest, err := wa.Store.OldestMessage(ctx, chat.String())
	if err != nil {
		return err
	}
	if oldest == nil {
		return errors.New("no messages stored for this chat yet, so there's no anchor to request older history from")
	}
	sender, _ := types.ParseJID(oldest.SenderJID)
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: oldest.FromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            oldest.ID,
		Timestamp:     oldest.Timestamp,
	}
	_, err = wa.Client().SendPeerMessage(ctx, wa.Client().BuildHistorySyncRequest(info, count))
	return err
}

// recordSent stores a message we just sent so it shows up immediately in reads.
func (wa *WhatsApp) recordSent(ctx context.Context, to types.JID, id types.MessageID, ts time.Time, msg *waE2E.Message) {
	m := buildMessage(msg)
	if m == nil {
		return
	}
	m.ChatJID = to.String()
	m.ID = id
	m.FromMe = true
	m.SenderName = "me"
	if own := wa.Client().Store.ID; own != nil {
		m.SenderJID = own.ToNonAD().String()
	}
	m.Timestamp = ts
	_ = wa.Store.UpsertChat(ctx, m.ChatJID, wa.chatName(ctx, wa.Store, to), to.Server == types.GroupServer, ts)
	_ = wa.Store.SaveMessage(ctx, m)
}
