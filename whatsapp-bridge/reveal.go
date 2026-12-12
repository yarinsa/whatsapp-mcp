package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Reading scheduled messages made elsewhere. They arrive sealed when they are
// scheduled; the key comes later from the server, in a notification at the
// scheduled time. Ones scheduled on your own phone carry their key right away.
// Both halves are stored, and the message joins its chat once its time comes.

const keepSealed = 30 * 24 * time.Hour

func migrateReveal(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS sealed_messages (
			id TEXT NOT NULL,
			chat_jid TEXT NOT NULL,
			sender TEXT NOT NULL,       -- full JID
			is_from_me BOOLEAN NOT NULL,
			count_unread BOOLEAN NOT NULL,
			reveal_key_id TEXT NOT NULL,
			payload BLOB NOT NULL,      -- the ConditionalRevealMessage
			received_at INTEGER NOT NULL,
			PRIMARY KEY (id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS reveal_keys (
			id TEXT PRIMARY KEY,
			key BLOB NOT NULL,
			reveal_at INTEGER NOT NULL, -- unix seconds
			received_at INTEGER NOT NULL
		);`)
	return err
}

type nodeHandler = func(context.Context, *waBinary.Node)

// nodeHandlers returns whatsmeow's private table of stanza handlers. It fails,
// rather than crash, if whatsmeow changes it.
func nodeHandlers(client *whatsmeow.Client) (map[string]nodeHandler, error) {
	field := reflect.ValueOf(client).Elem().FieldByName("nodeHandlers")
	if !field.IsValid() || field.Kind() != reflect.Map || field.Type().Key().Kind() != reflect.String ||
		!field.Type().Elem().ConvertibleTo(reflect.TypeFor[nodeHandler]()) {
		return nil, errors.New("whatsmeow's node handlers have changed; scheduled messages from others can't be read")
	}
	return *(*map[string]nodeHandler)(unsafe.Pointer(field.UnsafeAddr())), nil
}

// watchNodes calls see with every incoming stanza of the given tags before
// whatsmeow handles it. whatsmeow drops the notifications about scheduled
// messages and has no raw hook for them. Call it before connecting.
func watchNodes(client *whatsmeow.Client, see func(*waBinary.Node), tags ...string) error {
	handlers, err := nodeHandlers(client)
	if err != nil {
		return err
	}
	for _, tag := range tags {
		next, ok := handlers[tag]
		if !ok {
			return errors.New("whatsmeow has no handler for " + tag)
		}
		handlers[tag] = func(ctx context.Context, node *waBinary.Node) {
			see(node)
			next(ctx, node)
		}
	}
	return nil
}

// seeNode picks reveal keys and send confirmations out of a raw stanza.
func (s *Scheduler) seeNode(node *waBinary.Node) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Errorf("Reading a scheduled message stanza panicked: %v", r)
		}
	}()
	switch node.Tag {
	case "message":
		for _, meta := range node.GetChildrenByTag("meta") {
			ag := meta.AttrGetter()
			if ag.OptionalString("type") != "scheduled_message" {
				continue
			}
			for _, k := range meta.GetChildrenByTag("key") {
				key, _ := k.Content.([]byte)
				at, _ := strconv.ParseInt(ag.OptionalString("st"), 10, 64)
				s.saveKey(k.AttrGetter().OptionalString("rkid"), key, at)
			}
		}
	case "notification":
		if node.AttrGetter().OptionalString("type") != "mex" {
			return
		}
		for _, update := range node.GetChildrenByTag("update") {
			if data, ok := update.Content.([]byte); ok && strings.Contains(string(data), "xwa2_notify_scheduled_message_") {
				s.seeNotification(data)
			}
		}
	}
}

func (s *Scheduler) seeNotification(data []byte) {
	var n struct {
		Data struct {
			Reveal *struct {
				Key   string      `json:"rk"`
				KeyID string      `json:"rkid"`
				At    json.Number `json:"st"`
			} `json:"xwa2_notify_scheduled_message_reveal"`
			Post *struct {
				KeyID  string `json:"rkid"`
				Status string `json:"status"`
			} `json:"xwa2_notify_scheduled_message_post"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &n); err != nil {
		s.log.Warnf("Unreadable scheduled message notification: %v", err)
		return
	}
	if r := n.Data.Reveal; r != nil {
		// Standard or URL-safe base64, padded or not.
		key, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(r.Key), "="))
		if err != nil {
			s.log.Warnf("Bad reveal key %s: %v", r.KeyID, err)
			return
		}
		at, _ := r.At.Int64()
		s.saveKey(r.KeyID, key, at)
		s.revealDue(time.Now())
	}
	if p := n.Data.Post; p != nil && p.KeyID != "" && p.Status != "" {
		s.posted(p.KeyID, p.Status == "SUCCESS")
		if p.Status != "SUCCESS" {
			s.log.Warnf("WhatsApp didn't send a scheduled message: %s", p.Status)
		}
	}
}

func (s *Scheduler) saveKey(id string, key []byte, at int64) {
	if id == "" || len(key) != 32 {
		return
	}
	now := time.Now().Unix()
	if at <= 0 {
		at = now
	}
	if _, err := s.store.db.Exec(`INSERT INTO reveal_keys (id, key, reveal_at, received_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET key = excluded.key, reveal_at = excluded.reveal_at`, id, key, at, now); err != nil {
		s.log.Warnf("Failed to store reveal key %s: %v", id, err)
	}
}

func (s *Scheduler) saveSealed(id string, chat, sender types.JID, fromMe, countUnread bool, c *waE2E.ConditionalRevealMessage) {
	payload, err := proto.Marshal(c)
	if err == nil {
		_, err = s.store.db.Exec(`INSERT OR IGNORE INTO sealed_messages
			(id, chat_jid, sender, is_from_me, count_unread, reveal_key_id, payload, received_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, chat.String(), sender.ToNonAD().String(), fromMe, countUnread, c.GetRevealKeyID(), payload, time.Now().Unix())
	}
	if err != nil {
		s.log.Warnf("Failed to store sealed message %s: %v", id, err)
	}
}

func isScheduledSeal(c *waE2E.ConditionalRevealMessage) bool {
	return c.GetConditionalRevealMessageType() == waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE && c.GetRevealKeyID() != ""
}

// HandleEvent keeps sealed messages until their time, and drops the ones their
// sender cancels.
func (s *Scheduler) HandleEvent(evt any) {
	msg, ok := evt.(*events.Message)
	if !ok {
		return
	}
	if c := msg.Message.GetConditionalRevealMessage(); isScheduledSeal(c) {
		// Your own message going out doesn't mean you read the chat.
		s.saveSealed(msg.Info.ID, msg.Info.Chat, msg.Info.Sender, msg.Info.IsFromMe, !msg.Info.IsFromMe, c)
		s.revealDue(time.Now())
		return
	}
	p := msg.Message.GetProtocolMessage()
	if p.GetType() != waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE || p.GetKey().GetID() == "" {
		return
	}
	id := p.GetKey().GetID()
	if msg.Info.IsFromMe {
		s.store.db.Exec(`DELETE FROM sealed_messages WHERE id = ? AND is_from_me`, id)
		s.store.db.Exec(`UPDATE scheduled_messages SET status = ? WHERE id = ? AND status IN (?, ?)`,
			schedCancelled, id, schedPending, schedUnconfirmed)
		return
	}
	// The sender may go by a phone number in one message and a LID in the other.
	s.store.db.Exec(`DELETE FROM sealed_messages WHERE id = ? AND NOT is_from_me AND sender IN (?, ?)`,
		id, msg.Info.Sender.ToNonAD().String(), msg.Info.SenderAlt.ToNonAD().String())
}

// FromHistory keeps a sealed message from a history sync, which also carries its key.
func (s *Scheduler) FromHistory(chat types.JID, web *waWeb.WebMessageInfo) {
	c := web.GetMessage().GetConditionalRevealMessage()
	if !isScheduledSeal(c) || web.GetKey().GetID() == "" {
		return
	}
	var stored int
	s.store.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE id = ? AND chat_jid = ?`, web.GetKey().GetID(), chat.String()).Scan(&stored)
	if stored > 0 {
		return
	}
	fromMe := web.GetKey().GetFromMe()
	sender := chat
	if fromMe && s.client != nil && s.client.Store.ID != nil {
		sender = *s.client.Store.ID
	} else if p, err := types.ParseJID(web.GetKey().GetParticipant()); err == nil && !p.IsEmpty() {
		sender = p
	}
	if md := web.GetScheduledMessageMetadata(); md != nil {
		s.saveKey(c.GetRevealKeyID(), md.GetRevealKey(), int64(md.GetScheduledTime()))
	}
	// The history sync brings its own unread counts.
	s.saveSealed(web.GetKey().GetID(), chat, sender, fromMe, false, c)
}

func openSealed(payload, key []byte) (*waE2E.Message, error) {
	var c waE2E.ConditionalRevealMessage
	if err := proto.Unmarshal(payload, &c); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(c.GetEncIV()) != gcm.NonceSize() {
		return nil, errors.New("bad IV")
	}
	plain, err := gcm.Open(nil, c.GetEncIV(), c.GetEncPayload(), nil)
	if err != nil {
		return nil, err
	}
	var msg waE2E.Message
	return &msg, proto.Unmarshal(plain, &msg)
}

// revealDue adds sealed messages whose key is here and whose time has come to
// their chats, as if they had just arrived.
func (s *Scheduler) revealDue(now time.Time) {
	s.revealMu.Lock()
	defer s.revealMu.Unlock()
	type sealed struct {
		id, chat, sender string
		fromMe, count    bool
		payload, key     []byte
		at               int64
	}
	rows, err := s.store.db.Query(`SELECT m.id, m.chat_jid, m.sender, m.is_from_me, m.count_unread, m.payload, k.key, k.reveal_at
		FROM sealed_messages m JOIN reveal_keys k ON k.id = m.reveal_key_id
		WHERE k.reveal_at <= ? ORDER BY k.reveal_at`, now.Unix())
	if err != nil {
		s.log.Warnf("Failed to look up due sealed messages: %v", err)
		return
	}
	var due []sealed
	for rows.Next() {
		var m sealed
		if err := rows.Scan(&m.id, &m.chat, &m.sender, &m.fromMe, &m.count, &m.payload, &m.key, &m.at); err != nil {
			s.log.Warnf("Failed to read a sealed message: %v", err)
			continue
		}
		due = append(due, m)
	}
	rows.Close()
	for _, m := range due {
		inner, err := openSealed(m.payload, m.key)
		if err != nil {
			s.log.Warnf("Can't open scheduled message %s: %v", m.id, err)
		} else {
			chat, _ := types.ParseJID(m.chat)
			sender, _ := types.ParseJID(m.sender)
			evt := &events.Message{RawMessage: inner, Info: types.MessageInfo{ID: m.id, Timestamp: time.Unix(m.at, 0)}}
			evt.Info.Chat, evt.Info.Sender, evt.Info.IsFromMe = chat, sender, m.fromMe
			evt.Info.IsGroup = chat.Server == types.GroupServer
			s.deliver(evt.UnwrapRaw(), m.count)
		}
		s.store.db.Exec(`DELETE FROM sealed_messages WHERE id = ? AND chat_jid = ?`, m.id, m.chat)
	}
}

// posted records WhatsApp's word on whether a scheduled message of ours went out.
func (s *Scheduler) posted(keyID string, ok bool) {
	m, err := scanScheduled(s.store.db.QueryRow(scheduledColumns+`WHERE s.reveal_key_id = ?`, keyID))
	if err != nil {
		if !ok { // one from your phone
			s.store.db.Exec(`DELETE FROM sealed_messages WHERE reveal_key_id = ?`, keyID)
		}
		return
	}
	status := schedSent
	if ok {
		err = s.addToHistory(m)
	} else {
		status = schedFailed
		_, err = s.store.db.Exec(`DELETE FROM messages WHERE id = ? AND chat_jid = ?`, m.ID, m.ChatJID)
	}
	if err == nil {
		_, err = s.store.db.Exec(`UPDATE scheduled_messages SET status = ? WHERE id = ?`, status, m.ID)
	}
	if err != nil {
		s.log.Warnf("Failed to record that scheduled message %s was %s: %v", m.ID, status, err)
	}
}

func (s *Scheduler) dropOldSealed(now time.Time) {
	old := now.Add(-keepSealed).Unix()
	s.store.db.Exec(`DELETE FROM sealed_messages WHERE received_at < ?`, old)
	s.store.db.Exec(`DELETE FROM reveal_keys WHERE received_at < ?`, old)
}
