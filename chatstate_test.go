package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// A database made before read/archive state existed gets the new columns, keeping its data.
func TestMigrateAddsChatStateColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '',
		is_group INTEGER NOT NULL DEFAULT 0, last_message_time INTEGER NOT NULL DEFAULT 0);
		INSERT INTO chats (jid, name) VALUES ('1@s.whatsapp.net', 'Old')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.GetChat(context.Background(), "1@s.whatsapp.net")
	if err != nil || c == nil || c.Name != "Old" || c.Archived || c.UnreadCount != 0 {
		t.Fatalf("got %+v, %v", c, err)
	}
	s.Close()
	if s, err = OpenMessageStore(path); err != nil { // opening again must not fail
		t.Fatal(err)
	}
}

func TestChatStateStoreAndFilters(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.UpsertChat(ctx, "1@s.whatsapp.net", "Alice", false, base))
	must(s.UpsertChat(ctx, "2@g.us", "Group", true, base))
	for i := 0; i < 3; i++ {
		must(s.SaveMessage(ctx, &Message{ChatJID: "1@s.whatsapp.net", ID: string(rune('a' + i)), Timestamp: base.Add(time.Duration(i) * time.Minute), Type: "text"}))
		must(s.AddUnread(ctx, "1@s.whatsapp.net"))
	}
	must(s.SetArchived(ctx, "2@g.us", true, true))
	must(s.SetArchived(ctx, "2@g.us", true, true)) // repeat is fine

	list := func(f ChatFilter) []string {
		t.Helper()
		f.Limit = 10
		chats, err := s.ListChatsFiltered(ctx, f)
		must(err)
		var jids []string
		for _, c := range chats {
			jids = append(jids, c.JID)
		}
		return jids
	}
	yes, no := true, false
	if got := list(ChatFilter{UnreadOnly: true}); len(got) != 1 || got[0] != "1@s.whatsapp.net" {
		t.Fatalf("unread_only: %v", got)
	}
	if got := list(ChatFilter{Archived: &yes}); len(got) != 1 || got[0] != "2@g.us" {
		t.Fatalf("archived: %v", got)
	}
	if got := list(ChatFilter{Archived: &no}); len(got) != 1 || got[0] != "1@s.whatsapp.net" {
		t.Fatalf("not archived: %v", got)
	}

	// Reading up to the second message leaves one unread.
	must(s.MarkReadUpTo(ctx, "1@s.whatsapp.net", false, base.Add(time.Minute)))
	if c, _ := s.GetChat(ctx, "1@s.whatsapp.net"); c.UnreadCount != 1 {
		t.Fatalf("unread after partial read = %d", c.UnreadCount)
	}
	must(s.SetMarkedUnread(ctx, "2@g.us", true, true))
	if got := list(ChatFilter{UnreadOnly: true}); len(got) != 2 {
		t.Fatalf("marked unread should count as unread: %v", got)
	}
	must(s.MarkReadUpTo(ctx, "2@g.us", true, time.Time{}))
	must(s.MarkReadUpTo(ctx, "1@s.whatsapp.net", false, time.Time{}))
	if got := list(ChatFilter{UnreadOnly: true}); len(got) != 0 {
		t.Fatalf("all read: %v", got)
	}

	// State for a chat with no messages yet creates the chat.
	must(s.SetArchived(ctx, "9@s.whatsapp.net", false, true))
	if c, _ := s.GetChat(ctx, "9@s.whatsapp.net"); c == nil || !c.Archived {
		t.Fatalf("new archived chat: %+v", c)
	}
}

// linkedTestWhatsApp returns a WhatsApp whose device looks paired, without a connection.
func linkedTestWhatsApp(t *testing.T) *WhatsApp {
	t.Helper()
	ctx := context.Background()
	wa, err := NewWhatsApp(ctx, t.TempDir(), "15550001111", waLog.Noop)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wa.Close)
	c := wa.Client()
	id := types.NewADJID("15550001111", 0, 3)
	c.Store.ID = &id
	c.Store.Account = &waAdv.ADVSignedDeviceIdentity{
		Details: []byte{1}, AccountSignature: make([]byte, 64), AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64)}
	if err = c.Store.Save(ctx); err != nil {
		t.Fatal(err)
	}
	return wa
}

// Changes made on the phone arrive as events and must show up in the store, whether the
// phone addresses the chat by phone number or by LID.
func TestChatStateEventsFromPhone(t *testing.T) {
	ctx := context.Background()
	wa := linkedTestWhatsApp(t)
	c := wa.Client()
	pn := types.NewJID("15550002222", types.DefaultUserServer)
	lid := types.NewJID("987654321", types.HiddenUserServer)
	if err := c.Store.LIDs.PutLIDMapping(ctx, lid, pn); err != nil {
		t.Fatal(err)
	}
	get := func() *Chat {
		t.Helper()
		chat, err := wa.Store.GetChat(ctx, pn.String())
		if err != nil || chat == nil {
			t.Fatalf("chat missing: %v", err)
		}
		return chat
	}

	// Two incoming messages (one delivered twice) count as two unread.
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	for i, id := range []string{"m1", "m2", "m2"} {
		wa.handleEvent(c, &events.Message{
			Info: types.MessageInfo{
				MessageSource: types.MessageSource{Chat: lid, Sender: lid},
				ID:            id, Timestamp: base.Add(time.Duration(i) * time.Minute),
			},
			Message: &waE2E.Message{Conversation: proto.String("hi")},
		})
	}
	if got := get().UnreadCount; got != 2 {
		t.Fatalf("unread = %d, want 2", got)
	}

	wa.handleEvent(c, &events.Archive{JID: lid, Timestamp: time.Now(), Action: &waSyncAction.ArchiveChatAction{Archived: proto.Bool(true)}})
	if chat := get(); !chat.Archived || chat.AppJID != lid.String() {
		t.Fatalf("after archive on phone: %+v", chat)
	}
	if target, _ := wa.appStateJID(ctx, get()); target != lid {
		t.Fatalf("changes should go to the JID the phone uses, got %s", target)
	}

	wa.handleEvent(c, &events.MarkChatAsRead{JID: lid, Timestamp: time.Now(), Action: &waSyncAction.MarkChatAsReadAction{Read: proto.Bool(false)}})
	if !get().MarkedUnread {
		t.Fatal("marked unread on phone not recorded")
	}
	// Reading on the phone sends our own read receipt.
	wa.handleEvent(c, &events.Receipt{
		MessageSource: types.MessageSource{Chat: lid, IsFromMe: true},
		MessageIDs:    []types.MessageID{"m2"}, Timestamp: time.Now(), Type: types.ReceiptTypeReadSelf,
	})
	if chat := get(); chat.UnreadCount != 0 || chat.MarkedUnread {
		t.Fatalf("after reading on phone: %+v", chat)
	}

	wa.handleEvent(c, &events.Archive{JID: pn, Timestamp: time.Now(), Action: &waSyncAction.ArchiveChatAction{Archived: proto.Bool(false)}})
	if get().Archived {
		t.Fatal("unarchive on phone not recorded")
	}

	// A message from the user on another device reads the chat.
	wa.handleEvent(c, &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: pn, Sender: pn}, ID: "m3", Timestamp: time.Now()},
		Message: &waE2E.Message{Conversation: proto.String("hello")},
	})
	if get().UnreadCount != 1 {
		t.Fatal("new message not counted")
	}
	own := types.NewJID("15550001111", types.DefaultUserServer)
	wa.handleEvent(c, &events.Message{
		Info:    types.MessageInfo{MessageSource: types.MessageSource{Chat: pn, Sender: own, IsFromMe: true}, ID: "m4", Timestamp: time.Now()},
		Message: &waE2E.Message{Conversation: proto.String("reply")},
	})
	if get().UnreadCount != 0 {
		t.Fatal("own message should clear unread")
	}
}

// The archive flags whatsmeow already synced are imported once into the chat list.
func TestImportChatState(t *testing.T) {
	ctx := context.Background()
	wa := linkedTestWhatsApp(t)
	c := wa.Client()
	group := types.NewJID("123-456", types.GroupServer)
	lid := types.NewJID("555", types.HiddenUserServer)
	if err := c.Store.ChatSettings.PutArchived(ctx, group, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Store.ChatSettings.PutArchived(ctx, lid, true); err != nil {
		t.Fatal(err)
	}
	wa.importChatState()
	for _, jid := range []string{group.String(), lid.String()} {
		chat, _ := wa.Store.GetChat(ctx, jid)
		if chat == nil || !chat.Archived {
			t.Fatalf("%s not imported as archived: %+v", jid, chat)
		}
	}
	if v, _ := wa.Store.Setting(ctx, settingChatStateImport); v == "" {
		t.Fatal("import not marked done")
	}
}

// Each entry of a batch is resolved on its own: a bad entry doesn't stop the others,
// duplicates are done once, and ambiguous names are refused.
func TestResolveBatch(t *testing.T) {
	ctx := context.Background()
	wa := linkedTestWhatsApp(t)
	tl := &tools{wa: wa}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	pn := types.NewJID("15550002222", types.DefaultUserServer)
	lid := types.NewJID("987654321", types.HiddenUserServer)
	must(wa.Client().Store.LIDs.PutLIDMapping(ctx, lid, pn))
	must(wa.Store.UpsertChat(ctx, pn.String(), "Bob", false, time.Now()))
	must(wa.Store.UpsertChat(ctx, "1-2@g.us", "Family", true, time.Now()))
	must(wa.Store.UpsertChat(ctx, "3-4@g.us", "Team", true, time.Now()))
	must(wa.Store.UpsertChat(ctx, "5-6@g.us", "Team", true, time.Now()))

	entries, err := tl.resolveBatch(ctx, toolRequest(map[string]any{
		"chats": []any{"+1 555 000 2222", lid.String(), "Family", "+19999999999", "Team"},
	}))
	must(err)
	if len(entries) != 5 {
		t.Fatalf("got %d entries", len(entries))
	}
	if e := entries[0]; e.chat == nil || e.chat.JID != pn.String() || e.target != lid {
		t.Fatalf("phone number entry: %+v target %s", e.result, e.target)
	}
	if e := entries[1]; e.dupOf != entries[0] {
		t.Fatalf("LID of the same person should be a duplicate: %+v", e.result)
	}
	if e := entries[2]; e.chat == nil || e.target.String() != "1-2@g.us" {
		t.Fatalf("group by name: %+v", e.result)
	}
	if e := entries[3]; e.chat != nil || e.result.Error == "" {
		t.Fatalf("unknown number should fail: %+v", e.result)
	}
	if e := entries[4]; e.chat != nil || e.result.Error == "" {
		t.Fatalf("ambiguous name should fail: %+v", e.result)
	}

	// Results: duplicates copy the first entry's outcome under their own input.
	entries[0].update = &chatUpdate{}
	entries[0].result.Success = true
	res, _ := batchResults(entries, nil)
	var out struct {
		Succeeded int          `json:"succeeded"`
		Results   []chatResult `json:"results"`
	}
	must(json.Unmarshal([]byte(res.Content[0].(mcp.TextContent).Text), &out))
	if out.Succeeded != 2 || out.Results[1].Input != lid.String() || !out.Results[1].Success {
		t.Fatalf("results: %+v", out)
	}

	if _, err = tl.resolveBatch(ctx, toolRequest(map[string]any{"chats": []any{}})); err == nil {
		t.Fatal("empty list should fail")
	}
}
