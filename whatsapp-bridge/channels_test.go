package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestChannelMessagesAreStored(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	names = NewNameResolver(nil, store.db, waLog.Noop)
	rs := &ReadState{db: store.db}
	jid := types.NewJID("1203", types.NewsletterServer)
	posted := time.Now().Add(-time.Hour)
	save := func(m types.NewsletterMessage) {
		m.Timestamp = posted
		if evt := channelEvent(jid, &m); evt != nil {
			handleMessage(nil, store, evt, false, waLog.Noop)
		}
	}
	text := func(s string) *waE2E.Message { return &waE2E.Message{Conversation: &s} }

	save(types.NewsletterMessage{MessageServerID: 7, MessageID: "A", Message: text("news")})
	info := &types.NewsletterMetadata{ID: jid}
	info.ThreadMeta.Name.Text = "Daily News"
	rs.nameChannel(info)
	save(types.NewsletterMessage{MessageServerID: 7, MessageID: "A", Message: text("news, edited")})
	save(types.NewsletterMessage{MessageServerID: 8, MessageID: "deleted"})
	save(types.NewsletterMessage{MessageServerID: 9, MessageID: "P", Message: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("look"), DirectPath: proto.String("/o1/v/x?a=b"), FileSHA256: make([]byte, 32)}}})

	var n, unread int
	var name, content, url string
	store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = '1203@newsletter'`).Scan(&n)
	store.db.QueryRow(`SELECT name, unread_count FROM chats WHERE jid = '1203@newsletter'`).Scan(&name, &unread)
	store.db.QueryRow(`SELECT content FROM messages WHERE id = 'A'`).Scan(&content)
	store.db.QueryRow(`SELECT url FROM messages WHERE id = 'P'`).Scan(&url)
	if n != 2 || unread != 0 || name != "Daily News" || content != "news, edited" {
		t.Fatalf("got %d messages, %d unread, name %q, content %q", n, unread, name, content)
	}
	if p := extractDirectPathFromURL(url); p != "/o1/v/x?a=b" {
		t.Fatalf("file path %q from %q", p, url)
	}
}
