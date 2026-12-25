package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// srcChannel marks a chat name as the channel's own, so that a later message,
// which only carries the channel's number, doesn't replace it.
const srcChannel = "channel"

// nameChannel stores the real name of a channel on its chat, if it has one here.
func (rs *ReadState) nameChannel(n *types.NewsletterMetadata) {
	if name := n.ThreadMeta.Name.Text; name != "" {
		rs.db.Exec(`UPDATE chats SET name = ?, name_source = ? WHERE jid = ?`, name, srcChannel, n.ID.String())
	}
}

// SyncChannelNames stores the real names of followed channels, which history
// sync leaves as bare numbers, so chat lists and approval prompts show them.
func (rs *ReadState) SyncChannelNames(ctx context.Context) {
	list, err := rs.client.GetSubscribedNewsletters(ctx)
	if err != nil {
		return
	}
	for _, n := range list {
		rs.nameChannel(n)
	}
}

// Channels returns the followed channels, plus those that only have messages
// stored here. WhatsApp's own list can leave out a channel, so those are looked
// up one by one.
//
// The note says what WhatsApp answered when its list came back empty.
func (rs *ReadState) Channels(ctx context.Context) (channels []map[string]any, note string, err error) {
	list, err := rs.client.GetSubscribedNewsletters(ctx)
	if err != nil {
		return nil, "", err
	}
	if len(list) == 0 {
		note = "WhatsApp listed no followed channels. Its answer: " + rs.rawChannelList(ctx)
	}
	out := []map[string]any{}
	listed := map[string]bool{}
	add := func(n *types.NewsletterMetadata, followed bool) {
		rs.nameChannel(n)
		role := ""
		if n.ViewerMeta != nil {
			role = string(n.ViewerMeta.Role)
			followed = followed || (role != "" && role != string(types.NewsletterRoleGuest))
		}
		out = append(out, map[string]any{"jid": n.ID.String(), "name": n.ThreadMeta.Name.Text,
			"subscribers": n.ThreadMeta.SubscriberCount, "role": role, "followed": followed})
	}
	for _, n := range list {
		listed[n.ID.String()] = true
		add(n, true)
	}

	rows, err := rs.db.QueryContext(ctx, `SELECT jid, COALESCE(name, '') FROM chats WHERE jid LIKE '%@newsletter'
		ORDER BY julianday(last_message_time) DESC LIMIT 20`)
	if err != nil {
		return nil, "", err
	}
	var stored [][2]string
	for rows.Next() {
		var c [2]string
		if rows.Scan(&c[0], &c[1]) == nil && !listed[c[0]] {
			stored = append(stored, c)
		}
	}
	rows.Close()
	for _, c := range stored {
		jid, err := types.ParseJID(c[0])
		if err != nil {
			continue
		}
		if n, err := rs.client.GetNewsletterInfo(ctx, jid); err == nil && n != nil {
			add(n, false)
		} else {
			why := "WhatsApp returned no details for this channel"
			if err != nil {
				why += ": " + err.Error()
			}
			out = append(out, map[string]any{"jid": c[0], "name": c[1], "followed": false, "note": why})
		}
	}
	return out, note, nil
}

// rawChannelList is the start of WhatsApp's answer to the followed channels
// query. An empty list looks the same as one whatsmeow couldn't read.
func (rs *ReadState) rawChannelList(ctx context.Context) string {
	const querySubscribed = "6388546374527196" // querySubscribedNewsletters in whatsmeow
	raw, err := rs.client.DangerousInternals().SendMexIQ(ctx, querySubscribed, map[string]any{})
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("%.500s", raw)
}

// findChannel looks up a channel by JID or invite link.
func (rs *ReadState) findChannel(ctx context.Context, channel string) (*types.NewsletterMetadata, error) {
	if _, invite, ok := strings.Cut(channel, "whatsapp.com/channel/"); ok {
		invite, _, _ = strings.Cut(invite, "?")
		invite, _, _ = strings.Cut(invite, "/") // a link to one post ends with its number
		n, err := rs.client.GetNewsletterInfoWithInvite(ctx, invite)
		if err == nil && n == nil {
			err = fmt.Errorf("no channel has this link")
		}
		return n, err
	}
	jid, err := types.ParseJID(channel)
	if err != nil || jid.Server != types.NewsletterServer {
		return nil, fmt.Errorf("not a channel JID or link: %s", channel)
	}
	if n, err := rs.client.GetNewsletterInfo(ctx, jid); err == nil && n != nil {
		return n, nil
	}
	return &types.NewsletterMetadata{ID: jid}, nil // its messages may still load
}

// channelEvent turns a fetched channel message into the event a live one
// arrives as, nil if it has no content (a deleted message).
func channelEvent(channel types.JID, m *types.NewsletterMessage) *events.Message {
	if m.Message == nil {
		return nil
	}
	id := m.MessageID
	if id == "" {
		id = fmt.Sprint(m.MessageServerID)
	}
	evt := &events.Message{RawMessage: m.Message, Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: channel, Sender: channel},
		ID:            id, ServerID: m.MessageServerID, Timestamp: m.Timestamp}}
	return evt.UnwrapRaw()
}

// registerChannelHandlers serves the channels (newsletters), their messages and unfollowing them.
// deliver stores a message.
func (rs *ReadState) registerChannelHandlers(deliver func(*events.Message)) {
	fail := func(w http.ResponseWriter, err error) {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
	}
	http.HandleFunc("/api/channels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		out, note, err := rs.Channels(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		reply := map[string]any{"success": true, "channels": out}
		if note != "" {
			reply["note"] = note
		}
		json.NewEncoder(w).Encode(reply)
	})
	// Fetches a page of messages from WhatsApp's servers (not the phone) and
	// stores them. It doesn't mark them viewed.
	http.HandleFunc("/api/channel-messages", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Channel string `json:"channel"`
			Count   int    `json:"count"`
			Before  int    `json:"before"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Count <= 0 || req.Count > 100 {
			req.Count = 20
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		channel, err := rs.findChannel(ctx, req.Channel)
		if err != nil {
			fail(w, err)
			return
		}
		list, err := rs.client.GetNewsletterMessages(ctx, channel.ID,
			&whatsmeow.GetNewsletterMessagesParams{Count: req.Count, Before: req.Before})
		if err != nil {
			fail(w, err)
			return
		}
		ids, oldest := []string{}, 0
		for _, m := range list {
			if oldest == 0 || m.MessageServerID < oldest {
				oldest = m.MessageServerID
			}
			if evt := channelEvent(channel.ID, m); evt != nil {
				deliver(evt)
				ids = append(ids, evt.Info.ID)
			}
		}
		rs.nameChannel(channel)
		json.NewEncoder(w).Encode(map[string]any{"success": true, "jid": channel.ID.String(),
			"name": channel.ThreadMeta.Name.Text, "message_ids": ids, "next_before": oldest})
	})
	http.HandleFunc("/api/unfollow-channel", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			JID string `json:"jid"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		jid, err := types.ParseJID(req.JID)
		if err == nil && jid.Server != types.NewsletterServer {
			err = fmt.Errorf("not a channel JID: %s", req.JID)
		}
		if err == nil {
			err = rs.client.UnfollowNewsletter(r.Context(), jid)
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "message": "Unfollowed the channel"})
	})
}
