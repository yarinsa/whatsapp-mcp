package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func quoteStore(t *testing.T) *MessageStore {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestQuoteIsStored(t *testing.T) {
	store := quoteStore(t)
	info := &waE2E.ContextInfo{StanzaID: proto.String("flat"), Participant: proto.String("2@lid"),
		QuotedMessage: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("3 rooms")}}}
	text := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("no"), ContextInfo: info}}
	for id, msg := range map[string]*waE2E.Message{
		"text":      text,
		"image":     {ImageMessage: &waE2E.ImageMessage{ContextInfo: info}},
		"ephemeral": {EphemeralMessage: &waE2E.FutureProofMessage{Message: text}},
	} {
		if err := store.StoreQuote(id, "1@g.us", msg); err != nil {
			t.Fatal(err)
		}
		var quoted, sender, body, media string
		store.db.QueryRow(`SELECT quoted_id, quoted_sender, quoted_text, quoted_media_type FROM quotes WHERE message_id = ?`, id).
			Scan(&quoted, &sender, &body, &media)
		if quoted != "flat" || sender != "2@lid" || body != "3 rooms" || media != "image" {
			t.Errorf("%s: got %q %q %q %q", id, quoted, sender, body, media)
		}
	}
	for _, msg := range []*waE2E.Message{nil, {Conversation: proto.String("hi")},
		{ExtendedTextMessage: &waE2E.ExtendedTextMessage{ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"2@lid"}}}}} {
		if err := store.StoreQuote("none", "1@g.us", msg); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if store.db.QueryRow(`SELECT COUNT(*) FROM quotes`).Scan(&n); n != 3 {
		t.Errorf("%d quotes, want 3", n)
	}
}

func TestReactions(t *testing.T) {
	store := quoteStore(t)
	group, sender := types.NewJID("1", types.GroupServer), types.NewJID("2", types.HiddenUserServer)
	emoji := func() (e string) {
		store.db.QueryRow(`SELECT emoji FROM reactions WHERE message_id = 'flat' AND chat_jid = '1@g.us' AND sender = '2'`).Scan(&e)
		return e
	}
	live := func(text string, ms int64) {
		evt := &events.Message{Message: &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
			Key: &waCommon.MessageKey{ID: proto.String("flat")}, Text: proto.String(text), SenderTimestampMS: proto.Int64(ms)}}}
		evt.Info.Chat, evt.Info.Sender = group, sender
		handleReaction(nil, store, evt, waLog.Noop)
	}
	history := func(text string, ms int64) {
		reactionsFromHistory(nil, store, group, &waWeb.WebMessageInfo{
			Key: &waCommon.MessageKey{ID: proto.String("flat")},
			Reactions: []*waWeb.Reaction{
				{Key: &waCommon.MessageKey{Participant: proto.String("2@lid")}, Text: proto.String(text), SenderTimestampMS: proto.Int64(ms)},
				{Key: &waCommon.MessageKey{}, Text: proto.String("?")},
			}}, waLog.Noop)
	}
	history("👍", 1000)
	if emoji() != "👍" {
		t.Fatalf("from history: %q", emoji())
	}
	live("👎", 2000)
	if emoji() != "👎" {
		t.Fatalf("changed: %q", emoji())
	}
	live("", 3000)
	history("👎", 2000)
	if emoji() != "" {
		t.Fatalf("an older copy brought back a removed reaction: %q", emoji())
	}
	var n int
	if store.db.QueryRow(`SELECT COUNT(*) FROM reactions`).Scan(&n); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

func TestReactionFindsDirectChatUnderOtherIdentity(t *testing.T) {
	store := quoteStore(t)
	store.StoreChat("5@lid", "Dana", "fallback", time.Now())
	store.StoreMessage("m", "5@lid", "5", "hi", nil, time.Now(), false, "", "", "", nil, nil, nil, 0)
	store.StoreReaction("m", types.NewJID("97250", types.DefaultUserServer), "5", false, "👍", time.Now())
	var chat string
	store.db.QueryRow(`SELECT chat_jid FROM reactions`).Scan(&chat)
	if chat != "5@lid" {
		t.Errorf("stored under %q", chat)
	}
	store.db.Exec(`DELETE FROM messages`)
	var n int
	if store.db.QueryRow(`SELECT COUNT(*) FROM reactions`).Scan(&n); n != 0 {
		t.Error("the reaction outlived its deleted message")
	}
}
