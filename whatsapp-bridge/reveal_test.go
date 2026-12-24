package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

var (
	testChat = types.NewJID("120363", types.GroupServer)
	dana     = types.NewJID("555", types.HiddenUserServer)
)

func testScheduler(t *testing.T) (*Scheduler, *[]string) {
	t.Chdir(t.TempDir())
	ms, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ms.Close() })
	got := &[]string{}
	return &Scheduler{store: ms, log: waLog.Noop, deliver: func(m *events.Message, count bool) {
		*got = append(*got, fmt.Sprintf("%s %s %s %v", m.Info.ID, m.Info.Sender, extractTextContent(m.Message), count))
	}}, got
}

func msgEvent(id string, sender types.JID, fromMe bool, m *waE2E.Message) *events.Message {
	e := &events.Message{Message: m, RawMessage: m, Info: types.MessageInfo{ID: id}}
	e.Info.Chat, e.Info.Sender, e.Info.IsFromMe = testChat, sender, fromMe
	return e
}

func mexNode(json string) *waBinary.Node {
	return &waBinary.Node{Tag: "notification", Attrs: waBinary.Attrs{"type": "mex"},
		Content: []waBinary.Node{{Tag: "update", Content: []byte(json)}}}
}

func revealNode(keyID string, key []byte, enc *base64.Encoding) *waBinary.Node {
	return mexNode(fmt.Sprintf(`{"data":{"xwa2_notify_scheduled_message_reveal":{"rkid":%q,"rk":%q,"st":%d}}}`,
		keyID, enc.EncodeToString(key), time.Now().Unix()-1))
}

func TestWatchNodesRunsBeforeWhatsmeow(t *testing.T) {
	cli := whatsmeow.NewClient(&store.Device{}, waLog.Noop)
	var seen []string
	if err := watchNodes(cli, func(n *waBinary.Node) { seen = append(seen, n.Tag) }, "notification", "message"); err != nil {
		t.Fatal(err)
	}
	// A node without a type makes whatsmeow's own handler return early.
	handlers, err := nodeHandlers(cli)
	if err != nil {
		t.Fatal(err)
	}
	handlers["notification"](context.Background(), &waBinary.Node{Tag: "notification", Attrs: waBinary.Attrs{}})
	if len(seen) != 1 {
		t.Fatalf("saw %v", seen)
	}
}

func TestRevealEitherOrder(t *testing.T) {
	for _, keyFirst := range []bool{false, true} {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawURLEncoding} {
			t.Run(fmt.Sprint(keyFirst), func(t *testing.T) {
				s, got := testScheduler(t)
				msg, key, keyID, _ := sealScheduled(&waE2E.Message{Conversation: proto.String("hello")})
				steps := []func(){func() { s.HandleEvent(msgEvent("A", dana, false, msg)) }, func() { s.seeNode(revealNode(keyID, key, enc)) }}
				if keyFirst {
					steps[0], steps[1] = steps[1], steps[0]
				}
				steps[0]()
				if len(*got) != 0 {
					t.Fatalf("shown early: %v", *got)
				}
				steps[1]()
				s.revealDue(time.Now())
				if len(*got) != 1 || (*got)[0] != "A 555@lid hello true" {
					t.Fatalf("got %v", *got)
				}
			})
		}
	}
}

func TestPhoneScheduledWaitsAndCanBeCancelled(t *testing.T) {
	s, got := testScheduler(t)
	me := types.NewJID("1", types.HiddenUserServer)
	at := time.Now().Add(time.Hour)
	for _, id := range []string{"KEEP", "DROP"} {
		msg, key, keyID, _ := sealScheduled(&waE2E.Message{Conversation: proto.String(id)})
		s.seeNode(&waBinary.Node{Tag: "message", Content: []waBinary.Node{scheduleMeta(keyID, key, at)}})
		s.HandleEvent(msgEvent(id, me, true, msg))
	}
	if len(*got) != 0 {
		t.Fatalf("shown early: %v", *got)
	}
	cancel := func(sender types.JID, fromMe bool, id string) {
		s.HandleEvent(msgEvent("X", sender, fromMe, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE.Enum(), Key: &waCommon.MessageKey{ID: proto.String(id)}}}))
	}
	cancel(me, true, "DROP")
	cancel(dana, false, "KEEP") // someone else can't cancel yours
	s.revealDue(at.Add(time.Second))
	if len(*got) != 1 || (*got)[0] != "KEEP 1@lid KEEP false" {
		t.Fatalf("got %v", *got)
	}
}

func TestRevealFromHistory(t *testing.T) {
	s, got := testScheduler(t)
	msg, key, keyID, _ := sealScheduled(&waE2E.Message{Conversation: proto.String("old")})
	s.FromHistory(testChat, &waWeb.WebMessageInfo{
		Key:     &waCommon.MessageKey{ID: proto.String("H"), Participant: proto.String(dana.String())},
		Message: msg,
		ScheduledMessageMetadata: &waWeb.ScheduledMessageMetadata{RevealKeyID: &keyID, RevealKey: key,
			ScheduledTime: proto.Uint64(uint64(time.Now().Add(-time.Hour).Unix()))},
	})
	s.revealDue(time.Now())
	if len(*got) != 1 || (*got)[0] != "H 555@lid old false" {
		t.Fatalf("got %v", *got)
	}
}

func TestPostedSetsStatus(t *testing.T) {
	s, _ := testScheduler(t)
	for _, id := range []string{"OK", "BAD"} {
		if _, err := s.store.db.Exec(`INSERT INTO scheduled_messages VALUES (?, '1@g.us', '1@g.us', 'hi', ?, ?, ?, 0)`,
			id, time.Now().Add(-2*time.Minute).Unix(), "K"+id, schedPending); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.releaseDue(time.Now()); err != nil {
		t.Fatal(err)
	}
	s.seeNode(mexNode(`{"data":{"xwa2_notify_scheduled_message_post":{"rkid":"KOK","status":"SUCCESS"}}}`))
	s.seeNode(mexNode(`{"data":{"xwa2_notify_scheduled_message_post":{"rkid":"KBAD","status":"FAILED"}}}`))
	for id, want := range map[string]string{"OK": schedSent, "BAD": schedFailed} {
		if m, err := s.get(id); err != nil || m.Status != want {
			t.Errorf("%s: %+v %v", id, m, err)
		}
	}
	var ids string
	s.store.db.QueryRow(`SELECT GROUP_CONCAT(id) FROM messages`).Scan(&ids)
	if ids != "OK" {
		t.Errorf("history has %q", ids)
	}
}
