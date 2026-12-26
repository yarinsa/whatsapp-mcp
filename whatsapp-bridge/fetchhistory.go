package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// FetchHistory asks the phone for up to count messages older than the oldest
// one stored for chat. The phone answers with an ON_DEMAND history sync, which
// handleHistorySync stores like any other. It waits up to wait for the answer
// and returns how many new messages arrived.
func (rs *ReadState) FetchHistory(ctx context.Context, chatJID string, count int, wait time.Duration) (int, string, error) {
	if rs.client == nil || !rs.client.IsConnected() || rs.client.Store.ID == nil {
		return 0, "", fmt.Errorf("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return 0, "", fmt.Errorf("invalid chat JID: %v", err)
	}
	if count <= 0 || count > 500 {
		count = 50
	}

	info := rs.historyAnchor(chat, false)
	anchored := info.ID != ""

	var before int
	rs.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&before)

	msg := rs.client.BuildHistorySyncRequest(info, count)
	if _, err := rs.client.SendMessage(ctx, rs.client.Store.ID.ToNonAD(), msg, whatsmeow.SendRequestExtra{Peer: true}); err != nil {
		return 0, "", fmt.Errorf("history request failed: %v", err)
	}

	deadline := time.Now().Add(wait)
	after := before
	for time.Now().Before(deadline) {
		time.Sleep(time.Second)
		rs.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&after)
		if after > before {
			time.Sleep(2 * time.Second) // let the rest of the batch land
			rs.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE chat_jid = ?`, chatJID).Scan(&after)
			break
		}
	}
	note := ""
	if !anchored {
		note = "no stored messages to anchor on, so the phone may ignore the request"
	}
	return after - before, note, nil
}

// historyAnchor returns the oldest or newest stored message of chat, to request
// the history before it. With nothing stored it has no ID and the current time.
func (rs *ReadState) historyAnchor(chat types.JID, newest bool) *types.MessageInfo {
	order := "ASC"
	if newest {
		order = "DESC"
	}
	info := &types.MessageInfo{MessageSource: types.MessageSource{Chat: chat}}
	var id sql.NullString
	var ts sql.NullTime
	var fromMe sql.NullBool
	rs.db.QueryRow(`SELECT id, timestamp, is_from_me FROM messages WHERE chat_jid = ?
		ORDER BY julianday(timestamp) `+order+` LIMIT 1`, chat.String()).Scan(&id, &ts, &fromMe)
	if id.Valid && ts.Valid {
		info.ID, info.Timestamp, info.IsFromMe = id.String, ts.Time, fromMe.Bool
	} else {
		info.Timestamp = time.Now()
	}
	return info
}

// RefreshLatest asks the phone again for the count messages before the newest stored
// one. The answer also brings quotes and reactions missing from messages stored before.
func (rs *ReadState) RefreshLatest(ctx context.Context, chatJID string, count int, wait time.Duration) (added, received int, err error) {
	if rs.client == nil || !rs.client.IsConnected() || rs.client.Store.ID == nil {
		return 0, 0, fmt.Errorf("not connected to WhatsApp")
	}
	if count <= 0 || count > 500 {
		count = 50
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid chat JID: %v", err)
	}
	added, conv, err := rs.fetchBefore(ctx, rs.historyAnchor(chat, true), count, wait)
	return added, len(conv.GetMessages()), err
}

func (rs *ReadState) registerFetchHistoryHandler() {
	http.HandleFunc("/api/fetch-history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatJID     string `json:"chat_jid"`
			Count       int    `json:"count"`
			WaitSeconds int    `json:"wait_seconds"`
			Latest      bool   `json:"latest"`
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "message": "chat_jid is required"})
			return
		}
		if req.WaitSeconds <= 0 || req.WaitSeconds > 60 {
			req.WaitSeconds = 20
		}
		if req.Latest {
			added, received, err := rs.RefreshLatest(r.Context(), req.ChatJID, req.Count, time.Duration(req.WaitSeconds)*time.Second)
			if err != nil {
				json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "fetched": added, "refreshed": received,
				"message": fmt.Sprintf("The phone sent %d messages from before the newest stored one, %d of them new here", received, added)})
			return
		}
		n, note, err := rs.FetchHistory(r.Context(), req.ChatJID, req.Count, time.Duration(req.WaitSeconds)*time.Second)
		if err != nil {
			json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
			return
		}
		msg := fmt.Sprintf("Fetched %d older messages", n)
		if n == 0 {
			msg = "No new messages arrived in time. The phone must be online; it may also have nothing older."
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "fetched": n, "message": msg, "note": note})
	})
}
