package main

import (
	"crypto/aes"
	"crypto/cipher"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

func TestSealScheduledOpensWithKey(t *testing.T) {
	msg, key, keyID, err := sealScheduled(&waE2E.Message{Conversation: proto.String("שלום 🌞")})
	if err != nil {
		t.Fatal(err)
	}
	c := msg.GetConditionalRevealMessage()
	if c.GetRevealKeyID() != keyID || len(keyID) != 32 || len(key) != 32 {
		t.Fatalf("bad key ID %q or key length %d", keyID, len(key))
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, c.GetEncIV(), c.GetEncPayload(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var inner waE2E.Message
	if err := proto.Unmarshal(plain, &inner); err != nil {
		t.Fatal(err)
	}
	if inner.GetConversation() != "שלום 🌞" {
		t.Fatalf("got %q", inner.GetConversation())
	}
	if string(inner.MessageContextInfo.MessageSecret) != string(msg.MessageContextInfo.MessageSecret) {
		t.Fatal("inner and outer message secrets differ")
	}
}

func TestUnscheduleEncodesAsUnschedule(t *testing.T) {
	cli := whatsmeow.NewClient(&store.Device{}, waLog.Noop)
	chat := types.NewJID("123", types.GroupServer)
	msg := asUnschedule(cli.BuildRevoke(chat, types.EmptyJID, "ABC"))
	if msg.ProtocolMessage.GetType() != waE2E.ProtocolMessage_REVOKE {
		t.Fatal("whatsmeow needs to see REVOKE to set edit=7")
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	var got waE2E.Message
	if err := proto.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	p := got.GetProtocolMessage()
	if p.GetType() != waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE || p.GetKey().GetID() != "ABC" || !p.GetKey().GetFromMe() {
		t.Fatalf("decoded as %v", p)
	}
}

func TestCheckScheduleTime(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 30, 0, time.UTC)
	for _, c := range []struct {
		in time.Duration
		ok bool
	}{{-time.Hour, false}, {9 * time.Minute, false}, {10 * time.Minute, true}, {14 * 24 * time.Hour, true}, {14*24*time.Hour + time.Minute, false}} {
		if _, err := checkScheduleTime(now.Add(c.in), now); (err == nil) != c.ok {
			t.Errorf("%v: err = %v", c.in, err)
		}
	}
}

func TestReleaseDue(t *testing.T) {
	t.Chdir(t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	s := &Scheduler{store: ms, log: waLog.Noop}
	now := time.Now()
	for id, row := range map[string]struct {
		at     time.Time
		status string
	}{
		"due":    {now.Add(-2 * time.Minute), schedPending},
		"later":  {now.Add(time.Hour), schedPending},
		"unsure": {now.Add(-2 * time.Minute), schedUnconfirmed},
		"gone":   {now.Add(-2 * time.Minute), schedCancelled},
	} {
		if _, err := ms.db.Exec(`INSERT INTO scheduled_messages VALUES (?, '1@g.us', '1@g.us', 'hi', ?, 'K', ?, 0)`, id, row.at.Unix(), row.status); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // a second pass must change nothing
		if err := s.releaseDue(now); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var id string
	ms.db.QueryRow(`SELECT COUNT(*), MAX(id) FROM messages`).Scan(&n, &id)
	if n != 1 || id != "due" {
		t.Fatalf("stored %d messages, last %q", n, id)
	}
	if list, err := s.List(false); err != nil || len(list) != 2 {
		t.Fatalf("waiting: %v, %v", list, err)
	}
}

func TestCaptionsAndStickers(t *testing.T) {
	img := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look")}}
	if got := extractTextContent(img); got != "look" {
		t.Errorf("caption = %q", got)
	}
	if mt, _, _, _, _, _, _ := extractMediaInfo(&waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}); mt != "sticker" {
		t.Errorf("sticker type = %q", mt)
	}
}
