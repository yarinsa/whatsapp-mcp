package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// WhatsApp's own scheduled messages. The message is sent right away, sealed
// with a random key that only the server gets, along with the time to hand it
// out. The server reveals it then, whether or not this bridge is running.
// The wire format follows WhatsApp Web (WAWebScheduledMsgSenderJob and
// WAWebScheduledMsgUnscheduleDirectSend); whatsmeow has no API for it yet.

const (
	scheduleMin = 10 * time.Minute
	scheduleMax = 14 * 24 * time.Hour
	// WhatsApp's error when a chat already holds its maximum of scheduled messages.
	scheduleLimitCode = "419"
)

// Scheduled message states. "unconfirmed" means scheduling got no clear answer,
// so WhatsApp may or may not have taken it. "released" means its time passed
// without WhatsApp saying whether it went out ("sent") or not ("failed").
const (
	schedPending     = "scheduled"
	schedUnconfirmed = "unconfirmed"
	schedReleased    = "released"
	schedSent        = "sent"
	schedFailed      = "failed"
	// How long to wait for WhatsApp's word before going by the clock.
	postGrace      = time.Minute
	schedCancelled = "cancelled"
)

// Scheduler schedules messages with WhatsApp and remembers them, since
// WhatsApp has no way to list them.
type Scheduler struct {
	client *whatsmeow.Client
	store  *MessageStore
	log    waLog.Logger
	mu     sync.Mutex // serializes cancel and release of the same message
	// deliver stores a message that was revealed (see reveal.go).
	deliver  func(msg *events.Message, countUnread bool)
	revealMu sync.Mutex
}

type scheduledMessage struct {
	ID        string `json:"id"`
	ChatJID   string `json:"chat_jid"`
	ChatName  string `json:"chat_name"`
	Text      string `json:"text"`
	SendAt    string `json:"send_at"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

func migrateSchedule(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS scheduled_messages (
			id TEXT PRIMARY KEY,
			chat_jid TEXT NOT NULL,   -- the chat it was scheduled for, as in chats.jid
			wire_jid TEXT NOT NULL,   -- the address it was sent to (a LID for people)
			text TEXT NOT NULL,
			send_at INTEGER NOT NULL, -- unix seconds
			reveal_key_id TEXT NOT NULL,
			status TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);`)
	return err
}

// checkScheduleTime rounds at down to the minute, as WhatsApp does, and checks
// that WhatsApp accepts it.
func checkScheduleTime(at, now time.Time) (time.Time, error) {
	at = at.Truncate(time.Minute)
	if at.Sub(now.Truncate(time.Minute)) < scheduleMin || at.Sub(now) > scheduleMax {
		return at, errors.New("WhatsApp only schedules messages from 10 minutes to 14 days ahead")
	}
	return at, nil
}

// sealScheduled encrypts content so that only the holder of the returned key can
// read it. It adds the message secret to content.
func sealScheduled(content *waE2E.Message) (msg *waE2E.Message, key []byte, keyID string, err error) {
	buf := make([]byte, 32+32+12+16)
	if _, err = rand.Read(buf); err != nil {
		return nil, nil, "", err
	}
	key, secret, iv := buf[:32], buf[32:64], buf[64:76]
	keyID = strings.ToUpper(hex.EncodeToString(buf[76:]))

	content.MessageContextInfo = &waE2E.MessageContextInfo{MessageSecret: secret}
	plain, err := proto.Marshal(content)
	if err != nil {
		return nil, nil, "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, "", err
	}
	return &waE2E.Message{
		ConditionalRevealMessage: &waE2E.ConditionalRevealMessage{
			EncPayload:                   gcm.Seal(nil, iv, plain, nil),
			EncIV:                        iv,
			ConditionalRevealMessageType: waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE.Enum(),
			RevealKeyID:                  proto.String(keyID),
		},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: secret},
	}, key, keyID, nil
}

// scheduleMeta is the part of the stanza only the server reads. A nil key
// makes the cancel form, which names the key without a time.
func scheduleMeta(keyID string, key []byte, at time.Time) waBinary.Node {
	attrs := waBinary.Attrs{"type": "scheduled_message"}
	keyNode := waBinary.Node{Tag: "key", Attrs: waBinary.Attrs{"rkid": keyID}}
	if key != nil {
		attrs["st"] = strconv.FormatInt(at.Unix(), 10)
		keyNode.Content = key
	}
	return waBinary.Node{Tag: "meta", Attrs: attrs, Content: []waBinary.Node{keyNode}}
}

// asUnschedule turns a revoke into a MESSAGE_UNSCHEDULE. WhatsApp wants it in a
// stanza with edit="7", which whatsmeow sets only for messages whose type reads
// REVOKE. So the type stays REVOKE in memory and the real one is appended to
// the encoded message: in protobuf, the last value of a field is the one used.
func asUnschedule(revoke *waE2E.Message) *waE2E.Message {
	raw := protowire.AppendTag(nil, 2, protowire.VarintType) // ProtocolMessage.type
	raw = protowire.AppendVarint(raw, uint64(waE2E.ProtocolMessage_MESSAGE_UNSCHEDULE))
	revoke.ProtocolMessage.ProtoReflect().SetUnknown(raw)
	return revoke
}

// Schedule hands a text message to WhatsApp to show at the given time.
func (s *Scheduler) Schedule(ctx context.Context, recipient, text string, at time.Time) (*scheduledMessage, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("the message is empty")
	}
	if !strings.Contains(recipient, "@") {
		recipient += "@" + types.DefaultUserServer
	}
	to, err := types.ParseJID(recipient)
	if err != nil {
		return nil, fmt.Errorf("bad recipient: %w", err)
	}
	switch to.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
	default:
		return nil, errors.New("only direct chats and groups take scheduled messages")
	}
	at, err = checkScheduleTime(at, time.Now())
	if err != nil {
		return nil, err
	}
	if !s.client.IsConnected() {
		return nil, errors.New("not connected to WhatsApp")
	}
	content, err := newTextMessage(ctx, s.client, to, text)
	if err != nil {
		return nil, fmt.Errorf("nothing was scheduled: %w", err)
	}
	text = extractTextContent(content)
	msg, key, keyID, err := sealScheduled(content)
	if err != nil {
		return nil, err
	}

	// Saved before sending: if the answer gets lost, it can still be cancelled.
	id := s.client.GenerateMessageID()
	if _, err := s.store.db.Exec(`INSERT INTO scheduled_messages
		(id, chat_jid, wire_jid, text, send_at, reveal_key_id, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, to.String(), to.String(), text, at.Unix(), keyID, schedUnconfirmed, time.Now().Unix()); err != nil {
		return nil, err
	}
	nodes := []waBinary.Node{scheduleMeta(keyID, key, at)}
	resp, err := s.client.SendMessage(ctx, to, msg, whatsmeow.SendRequestExtra{ID: id, AdditionalNodes: &nodes})
	if errors.Is(err, whatsmeow.ErrServerReturnedError) {
		s.store.db.Exec(`DELETE FROM scheduled_messages WHERE id = ?`, id)
		if strings.HasSuffix(err.Error(), " "+scheduleLimitCode) {
			return nil, errors.New("this chat already has as many scheduled messages as WhatsApp allows; nothing was scheduled")
		}
		return nil, fmt.Errorf("WhatsApp refused the scheduled message: %w", err)
	}
	if !resp.Chat.IsEmpty() {
		s.store.db.Exec(`UPDATE scheduled_messages SET wire_jid = ? WHERE id = ?`, resp.Chat.String(), id)
	}
	if err != nil {
		return nil, fmt.Errorf("no clear answer from WhatsApp, so the message may or may not be scheduled. "+
			"Don't schedule it again before cancelling %s: %w", id, err)
	}
	if _, err := s.store.db.Exec(`UPDATE scheduled_messages SET status = ? WHERE id = ?`, schedPending, id); err != nil {
		s.log.Warnf("Failed to record scheduled message %s: %v", id, err)
	}
	return s.get(id)
}

// Cancel takes back a scheduled message that hasn't been shown yet.
func (s *Scheduler) Cancel(ctx context.Context, id string) (*scheduledMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var wire, keyID, status string
	var at int64
	err := s.store.db.QueryRow(`SELECT wire_jid, reveal_key_id, status, send_at FROM scheduled_messages WHERE id = ?`, id).
		Scan(&wire, &keyID, &status, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("no scheduled message with this ID; messages scheduled from the phone can only be cancelled there")
	} else if err != nil {
		return nil, err
	}
	if status == schedCancelled {
		return nil, errors.New("this message was already cancelled")
	}
	if status == schedReleased || status == schedSent || status == schedFailed || time.Now().Unix() >= at {
		return nil, errors.New("too late to cancel: its time has passed")
	}
	chat, err := types.ParseJID(wire)
	if err != nil {
		return nil, err
	}
	if !s.client.IsConnected() {
		return nil, errors.New("not connected to WhatsApp")
	}
	nodes := []waBinary.Node{scheduleMeta(keyID, nil, time.Time{})}
	msg := asUnschedule(s.client.BuildRevoke(chat, types.EmptyJID, id))
	if _, err := s.client.SendMessage(ctx, chat, msg, whatsmeow.SendRequestExtra{AdditionalNodes: &nodes}); err != nil {
		return nil, fmt.Errorf("the message may still be sent; cancelling failed: %w", err)
	}
	if _, err := s.store.db.Exec(`UPDATE scheduled_messages SET status = ? WHERE id = ?`, schedCancelled, id); err != nil {
		return nil, fmt.Errorf("cancelled on WhatsApp, but not recorded here: %w", err)
	}
	return s.get(id)
}

const scheduledColumns = `SELECT s.id, s.chat_jid, COALESCE(c.name, ''), s.text, s.send_at, s.status, s.created_at
	FROM scheduled_messages s LEFT JOIN chats c ON c.jid = s.chat_jid `

func scanScheduled(row interface{ Scan(...any) error }) (*scheduledMessage, error) {
	var m scheduledMessage
	var at, created int64
	if err := row.Scan(&m.ID, &m.ChatJID, &m.ChatName, &m.Text, &at, &m.Status, &created); err != nil {
		return nil, err
	}
	m.SendAt = time.Unix(at, 0).UTC().Format(time.RFC3339)
	m.CreatedAt = time.Unix(created, 0).UTC().Format(time.RFC3339)
	return &m, nil
}

func (s *Scheduler) get(id string) (*scheduledMessage, error) {
	return scanScheduled(s.store.db.QueryRow(scheduledColumns+`WHERE s.id = ?`, id))
}

// List returns messages still waiting, soonest first, or with all set, past ones too.
func (s *Scheduler) List(all bool) ([]*scheduledMessage, error) {
	rows, err := s.store.db.Query(scheduledColumns+`WHERE ? OR s.status IN (?, ?) ORDER BY s.send_at`,
		all, schedPending, schedUnconfirmed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []*scheduledMessage{}
	for rows.Next() {
		m, err := scanScheduled(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// releaseDue moves messages whose time has come into the chat's history.
// Normally the server's notice does that first (see posted); this covers for
// one that got lost. Unconfirmed ones aren't added, since they may never have been sent.
func (s *Scheduler) releaseDue(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.store.db.Query(scheduledColumns+`WHERE s.status = ? AND s.send_at <= ?`, schedPending, now.Add(-postGrace).Unix())
	if err != nil {
		return err
	}
	var due []*scheduledMessage
	for rows.Next() {
		m, err := scanScheduled(rows)
		if err != nil {
			rows.Close()
			return err
		}
		due = append(due, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range due {
		if err := s.addToHistory(m); err != nil {
			return err
		}
		if _, err := s.store.db.Exec(`UPDATE scheduled_messages SET status = ? WHERE id = ? AND status = ?`,
			schedReleased, m.ID, schedPending); err != nil {
			return err
		}
	}
	return nil
}

// addToHistory stores a scheduled message that went out in its chat. It leaves
// unread counts alone, since sending it doesn't mean you read the chat.
func (s *Scheduler) addToHistory(m *scheduledMessage) error {
	self := ""
	if s.client != nil && s.client.Store.ID != nil {
		self = s.client.Store.ID.User
	}
	at, err := time.Parse(time.RFC3339, m.SendAt)
	if err != nil {
		return err
	}
	name := m.ChatName
	if name == "" {
		name = strings.Split(m.ChatJID, "@")[0]
	}
	if err := s.store.StoreChat(m.ChatJID, name, "fallback", at.Local()); err != nil {
		return err
	}
	return s.store.StoreMessage(m.ID, m.ChatJID, self, m.Text, nil, at.Local(), true, "", "", "", nil, nil, nil, 0)
}

// Run keeps the history up to date with messages whose time has come.
func (s *Scheduler) Run() {
	for {
		now := time.Now()
		if err := s.releaseDue(now); err != nil {
			s.log.Warnf("Failed to record due scheduled messages: %v", err)
		}
		s.revealDue(now)
		s.dropOldSealed(now)
		time.Sleep(30 * time.Second)
	}
}

func (s *Scheduler) registerHandlers() {
	http.HandleFunc("/api/scheduled", func(w http.ResponseWriter, r *http.Request) {
		list, err := s.List(r.URL.Query().Get("all") == "1")
		writeJSON(w, err, map[string]any{"scheduled": list})
	})
	post := func(path string, handle func(r *http.Request) (*scheduledMessage, error)) {
		http.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			m, err := handle(r)
			writeJSON(w, err, map[string]any{"scheduled": m})
		})
	}
	// Not tied to the request: giving up halfway would leave the outcome unknown.
	post("/api/schedule", func(r *http.Request) (*scheduledMessage, error) {
		var req struct {
			Recipient string    `json:"recipient"`
			Message   string    `json:"message"`
			SendAt    time.Time `json:"send_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, fmt.Errorf("invalid request: %w", err)
		}
		return s.Schedule(context.Background(), req.Recipient, req.Message, req.SendAt)
	})
	post("/api/schedule/cancel", func(r *http.Request) (*scheduledMessage, error) {
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, fmt.Errorf("invalid request: %w", err)
		}
		return s.Cancel(context.Background(), req.ID)
	})
}
