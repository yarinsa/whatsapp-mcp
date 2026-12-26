package main

import (
	"context"
	"database/sql"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// What a message replies to, and the reactions to it.

// migrateQuotes creates the tables apart from messages because history syncs
// replace rows there (see migrateTranscripts).
func migrateQuotes(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS quotes (
			message_id TEXT NOT NULL,   -- the reply
			chat_jid TEXT NOT NULL,
			quoted_id TEXT NOT NULL,
			quoted_sender TEXT NOT NULL,
			quoted_text TEXT NOT NULL,  -- the copy inside the reply
			quoted_media_type TEXT NOT NULL,
			PRIMARY KEY (message_id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS reactions (
			message_id TEXT NOT NULL,   -- the message reacted to
			chat_jid TEXT NOT NULL,
			sender TEXT NOT NULL,
			is_from_me BOOLEAN NOT NULL,
			emoji TEXT NOT NULL,        -- '' once removed, so that an older copy can't bring it back
			timestamp INTEGER NOT NULL, -- unix milliseconds
			PRIMARY KEY (message_id, chat_jid, sender)
		);
		CREATE TRIGGER IF NOT EXISTS drop_quote_and_reactions AFTER DELETE ON messages BEGIN
			DELETE FROM quotes WHERE message_id = old.id AND chat_jid = old.chat_jid;
			DELETE FROM reactions WHERE message_id = old.id AND chat_jid = old.chat_jid;
		END;`)
	return err
}

// contextInfo returns the context of a message of any type, nil if it has none.
func contextInfo(msg *waE2E.Message) (info *waE2E.ContextInfo) {
	msg = unwrapMessage(msg)
	if msg == nil {
		return nil
	}
	msg.ProtoReflect().Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if f.Message() == nil || f.IsList() || f.IsMap() {
			return true
		}
		if c := f.Message().Fields().ByName("contextInfo"); c != nil && c.Message() != nil && v.Message().Has(c) {
			info, _ = v.Message().Get(c).Message().Interface().(*waE2E.ContextInfo)
		}
		return info == nil
	})
	return info
}

// StoreQuote records which message msg replies to, if any.
func (store *MessageStore) StoreQuote(id, chatJID string, msg *waE2E.Message) error {
	info := contextInfo(msg)
	if info.GetStanzaID() == "" {
		return nil
	}
	quoted := readMessage(info.GetQuotedMessage())
	mediaType, _, _, _, _, _, _ := extractMediaInfo(quoted.Media)
	_, err := store.db.Exec(`INSERT OR REPLACE INTO quotes
		(message_id, chat_jid, quoted_id, quoted_sender, quoted_text, quoted_media_type) VALUES (?, ?, ?, ?, ?, ?)`,
		id, chatJID, info.GetStanzaID(), info.GetParticipant(), quoted.Text, mediaType)
	return err
}

// StoreReaction records a person's reaction to a message. They have one at most,
// and the newest wins; an empty emoji removes it.
func (store *MessageStore) StoreReaction(targetID string, chat types.JID, sender string, fromMe bool, emoji string, at time.Time) error {
	if targetID == "" || sender == "" {
		return nil
	}
	chatJID := chat.String()
	if chat.Server == types.DefaultUserServer || chat.Server == types.HiddenUserServer {
		// A direct chat may be stored under the person's other identity.
		var other string
		if store.db.QueryRow(`SELECT chat_jid FROM messages WHERE id = ? AND (chat_jid LIKE '%@lid' OR chat_jid LIKE '%@s.whatsapp.net')
			ORDER BY chat_jid = ? DESC LIMIT 1`, targetID, chatJID).Scan(&other) == nil {
			chatJID = other
		}
	}
	_, err := store.db.Exec(`INSERT INTO reactions (message_id, chat_jid, sender, is_from_me, emoji, timestamp) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id, chat_jid, sender) DO UPDATE SET emoji = excluded.emoji, timestamp = excluded.timestamp
		WHERE excluded.timestamp >= reactions.timestamp`,
		targetID, chatJID, sender, fromMe, emoji, at.UnixMilli())
	return err
}

// reactionSender is the name reactions are stored under: the LID when known, so
// that one person's reactions don't count twice, or our own number.
func reactionSender(client *whatsmeow.Client, sender types.JID, fromMe bool) string {
	if client == nil || client.Store == nil {
		return sender.User
	}
	if fromMe && client.Store.ID != nil {
		return client.Store.ID.User
	}
	if sender.Server == types.DefaultUserServer && client.Store.LIDs != nil {
		if lid, err := client.Store.LIDs.GetLIDForPN(context.Background(), sender.ToNonAD()); err == nil && !lid.IsEmpty() {
			return lid.User
		}
	}
	return sender.User
}

func reactionTime(ms int64, fallback time.Time) time.Time {
	if ms > 0 {
		return time.UnixMilli(ms)
	}
	return fallback
}

// handleReaction stores a reaction that just arrived. Other messages are ignored.
func handleReaction(client *whatsmeow.Client, store *MessageStore, msg *events.Message, log waLog.Logger) {
	r, target := msg.Message.GetReactionMessage(), msg.Message.GetReactionMessage().GetKey()
	if enc := msg.Message.GetEncReactionMessage(); enc != nil && client != nil {
		// Announcement groups encrypt reactions once more.
		var err error
		if r, err = client.DecryptReaction(context.Background(), msg); err != nil {
			log.Warnf("Can't read reaction %s: %v", msg.Info.ID, err)
			return
		}
		target = enc.GetTargetMessageKey()
	}
	if r == nil {
		return
	}
	if err := store.StoreReaction(target.GetID(), msg.Info.Chat, reactionSender(client, msg.Info.Sender, msg.Info.IsFromMe),
		msg.Info.IsFromMe, r.GetText(), reactionTime(r.GetSenderTimestampMS(), msg.Info.Timestamp)); err != nil {
		log.Warnf("Failed to store reaction %s: %v", msg.Info.ID, err)
	}
}

// reactionsFromHistory stores the reactions a history sync lists with a message.
func reactionsFromHistory(client *whatsmeow.Client, store *MessageStore, chat types.JID, web *waWeb.WebMessageInfo, log waLog.Logger) {
	for _, r := range web.GetReactions() {
		sender, fromMe := chat, r.GetKey().GetFromMe()
		if p, err := types.ParseJID(r.GetKey().GetParticipant()); err == nil && p.User != "" {
			sender = p
		} else if chat.Server == types.GroupServer && !fromMe {
			continue // doesn't say who
		}
		if err := store.StoreReaction(web.GetKey().GetID(), chat, reactionSender(client, sender, fromMe), fromMe, r.GetText(),
			reactionTime(r.GetSenderTimestampMS(), time.Unix(int64(web.GetMessageTimestamp()), 0))); err != nil {
			log.Warnf("Failed to store a reaction to %s: %v", web.GetKey().GetID(), err)
		}
	}
}
