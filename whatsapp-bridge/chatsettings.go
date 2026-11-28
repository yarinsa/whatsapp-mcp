package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// ChatSetting changes a chat's mute, archive or pin state on all devices.
// muteHours applies to "mute" only; 0 mutes until unmuted.
func (rs *ReadState) ChatSetting(ctx context.Context, chatJID, action string, muteHours float64) (string, error) {
	if !rs.client.IsConnected() {
		return "", fmt.Errorf("not connected to WhatsApp")
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		return "", fmt.Errorf("invalid chat JID: %v", err)
	}

	var build func(t types.JID, key *waCommon.MessageKey) appstate.PatchInfo
	var baseKey *waCommon.MessageKey // archive only: names the chat, so each target gets its own copy
	var done string
	switch action {
	case "mute", "unmute":
		mute := action == "mute"
		var until *int64
		if mute {
			// -1 is how WhatsApp stores "always".
			end := int64(-1)
			if muteHours > 0 {
				end = time.Now().Add(time.Duration(muteHours * float64(time.Hour))).UnixMilli()
			}
			until = &end
		}
		build = func(t types.JID, _ *waCommon.MessageKey) appstate.PatchInfo {
			return appstate.BuildMuteAbs(t, mute, until)
		}
		done = "Unmuted"
		if mute {
			done = "Muted until you unmute it"
			if muteHours > 0 {
				done = "Muted until " + time.Now().Add(time.Duration(muteHours*float64(time.Hour))).UTC().Format("2006-01-02 15:04 UTC")
			}
		}
	case "pin", "unpin":
		pin := action == "pin"
		build = func(t types.JID, _ *waCommon.MessageKey) appstate.PatchInfo { return appstate.BuildPin(t, pin) }
		done = map[bool]string{true: "Pinned", false: "Unpinned"}[pin]
	case "archive", "unarchive":
		archive := action == "archive"
		ts, key, _, err := rs.anchor(ctx, chat)
		if err != nil {
			return "", err
		}
		baseKey = key
		build = func(t types.JID, k *waCommon.MessageKey) appstate.PatchInfo {
			return appstate.BuildArchive(t, archive, ts, k)
		}
		done = map[bool]string{true: "Archived", false: "Unarchived"}[archive]
	default:
		return "", fmt.Errorf("unknown action %q", action)
	}

	queued := false
	for i, t := range rs.chatTargets(ctx, chat) {
		var k *waCommon.MessageKey
		if baseKey != nil {
			k = proto.Clone(baseKey).(*waCommon.MessageKey)
			k.RemoteJID = proto.String(t.String())
		}
		err := rs.sendAppStateRetry(ctx, build(t, k))
		switch {
		case errors.Is(err, errQueued):
			queued = queued || i == 0
		case err != nil && i == 0:
			return "", fmt.Errorf("%s: %w", action, err)
		case err != nil:
			rs.log.Warnf("%s for alternate JID %s failed: %v", action, t, err)
		}
	}
	if queued {
		return done + " once the phone answers a sync request (queued: open WhatsApp on it)", nil
	}
	return done + " on all devices", nil
}

func (rs *ReadState) registerChatSettingHandler() {
	http.HandleFunc("/api/chat-setting", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ChatJID   string  `json:"chat_jid"`
			Action    string  `json:"action"`
			MuteHours float64 `json:"mute_hours"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChatJID == "" || req.Action == "" {
			http.Error(w, "chat_jid and action are required", http.StatusBadRequest)
			return
		}
		msg, err := rs.ChatSetting(r.Context(), req.ChatJID, req.Action, req.MuteHours)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"success": false, "message": err.Error()})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "message": msg})
	})
}
