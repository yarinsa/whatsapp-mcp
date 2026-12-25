package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// mentionPattern finds "@" + a phone number or LID, with or without its server.
// The character before it must not make it part of an email address or a link.
// Hebrew prefixes ("ל@972…") are fine, so only Latin letters are ruled out.
var mentionPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_.+@/-])@\+?([0-9]{7,20})(@lid|@s\.whatsapp\.net)?`)

// newTextMessage builds a text message for a chat. In groups, "@<phone or LID>"
// becomes a real mention, which WhatsApp shows as the person's name; without
// the mention data it would show the bare digits. A number that isn't a member
// is an error, so that no one receives such digits.
func newTextMessage(ctx context.Context, client *whatsmeow.Client, to types.JID, text string) (*waE2E.Message, error) {
	if to.Server != types.GroupServer || !mentionPattern.MatchString(text) {
		return &waE2E.Message{Conversation: proto.String(text)}, nil
	}
	info, err := client.GetGroupInfo(ctx, to)
	if err != nil {
		return nil, fmt.Errorf("could not look up the group's members to tag them: %w", err)
	}
	members := map[string]types.JID{}
	for _, p := range info.Participants {
		for _, id := range []types.JID{p.JID, p.PhoneNumber, p.LID} {
			if !id.IsEmpty() {
				members[id.User] = p.JID.ToNonAD()
			}
		}
	}
	return mentionMessage(text, func(user string) (types.JID, bool) {
		if jid, ok := members[user]; ok {
			return jid, true
		}
		// The group may list only one of the person's two identities.
		if pn, err := client.Store.LIDs.GetPNForLID(ctx, types.NewJID(user, types.HiddenUserServer)); err == nil && !pn.IsEmpty() {
			if jid, ok := members[pn.User]; ok {
				return jid, true
			}
		}
		if lid, err := client.Store.LIDs.GetLIDForPN(ctx, types.NewJID(user, types.DefaultUserServer)); err == nil && !lid.IsEmpty() {
			if jid, ok := members[lid.User]; ok {
				return jid, true
			}
		}
		return types.JID{}, false
	})
}

// captionFrom turns a message from newTextMessage into a media caption and the
// context info that carries its mentions. Both are nil when there is no text.
func captionFrom(msg *waE2E.Message) (*string, *waE2E.ContextInfo) {
	if ext := msg.GetExtendedTextMessage(); ext != nil {
		return ext.Text, ext.ContextInfo
	}
	if msg.GetConversation() == "" {
		return nil, nil
	}
	return msg.Conversation, nil
}

// mentionMessage rewrites each mention in text to the JID the group knows the
// member by, since WhatsApp matches the digits in the text to the mentioned JIDs.
func mentionMessage(text string, member func(user string) (types.JID, bool)) (*waE2E.Message, error) {
	var out strings.Builder
	var mentioned []string
	seen := map[string]bool{}
	last := 0
	for _, m := range mentionPattern.FindAllStringSubmatchIndex(text, -1) {
		if next, _ := utf8.DecodeRuneInString(text[m[1]:]); m[1] < len(text) && (unicode.IsLetter(next) || unicode.IsDigit(next) || next == '_') {
			continue // part of a longer handle
		}
		user := text[m[4]:m[5]]
		jid, ok := member(user)
		if !ok {
			return nil, fmt.Errorf("can't tag @%s: not a member of this group", user)
		}
		out.WriteString(text[last:m[3]]) // up to the "@"
		out.WriteString("@" + jid.User)
		last = m[1]
		if !seen[jid.String()] {
			seen[jid.String()] = true
			mentioned = append(mentioned, jid.String())
		}
	}
	if len(mentioned) == 0 {
		return &waE2E.Message{Conversation: proto.String(text)}, nil
	}
	out.WriteString(text[last:])
	return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String(out.String()),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: mentioned},
	}}, nil
}
