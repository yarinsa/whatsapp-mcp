package main

import (
	"slices"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestMentionMessage(t *testing.T) {
	lid := types.NewJID("200000000000001", types.HiddenUserServer)
	other := types.NewJID("200000000000002", types.HiddenUserServer)
	member := func(user string) (types.JID, bool) {
		switch user {
		case lid.User, "972500000001":
			return lid, true
		case other.User:
			return other, true
		}
		return types.JID{}, false
	}
	for _, c := range []struct {
		name, in, want string
		mentioned      []string
	}{
		{"lid", "היי\n@200000000000001 אתה בא?", "היי\n@200000000000001 אתה בא?", []string{lid.String()}},
		{"phone becomes the group's lid", "hi @+972500000001!", "hi @200000000000001!", []string{lid.String()}},
		{"full JID", "@200000000000001@lid, hi", "@200000000000001, hi", []string{lid.String()}},
		{"hebrew prefix", "ל@200000000000001", "ל@200000000000001", []string{lid.String()}},
		{"two people, one twice", "@200000000000001 @200000000000002 @972500000001",
			"@200000000000001 @200000000000002 @200000000000001", []string{lid.String(), other.String()}},
		{"not mentions", "a@1234567.com x.com/@1234567 @1234567abc @123", "a@1234567.com x.com/@1234567 @1234567abc @123", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg, err := mentionMessage(c.in, member)
			if err != nil {
				t.Fatal(err)
			}
			if got := extractTextContent(msg); got != c.want {
				t.Errorf("text = %q, want %q", got, c.want)
			}
			if got := msg.GetExtendedTextMessage().GetContextInfo().GetMentionedJID(); !slices.Equal(got, c.mentioned) {
				t.Errorf("mentioned = %v, want %v", got, c.mentioned)
			}
		})
	}
	if _, err := mentionMessage("hi @972599999999", member); err == nil {
		t.Error("tagging a non-member should fail")
	}
}

func TestCaptionFrom(t *testing.T) {
	if caption, info := captionFrom(&waE2E.Message{Conversation: proto.String("")}); caption != nil || info != nil {
		t.Errorf("no text: got %v, %v", caption, info)
	}
	if caption, info := captionFrom(&waE2E.Message{Conversation: proto.String("תראו")}); caption == nil || *caption != "תראו" || info != nil {
		t.Errorf("plain text: got %v, %v", caption, info)
	}
	tagged := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("@123 look"),
		ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"123@lid"}},
	}}
	if caption, info := captionFrom(tagged); caption == nil || *caption != "@123 look" || len(info.GetMentionedJID()) != 1 {
		t.Errorf("mention: got %v, %v", caption, info)
	}
}
