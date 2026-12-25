package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Reading messages with buttons, lists and menus, and naming the types we can't read.

// messageOption is one thing the recipient can pick, as stored in messages.options.
type messageOption struct {
	Index       int    `json:"index"` // from 1, in the order shown
	ID          string `json:"id"`
	Label       string `json:"label"`
	Type        string `json:"type"` // quick_reply, list_row, cta_url, cta_call, or WhatsApp's own button name
	URL         string `json:"url,omitempty"`
	Section     string `json:"section,omitempty"`
	Description string `json:"description,omitempty"`
}

// messageBody is what we keep of a message. It is empty for messages that
// aren't shown in a chat, such as reactions.
type messageBody struct {
	Text    string
	Options []messageOption
	// Media holds the message's attachment, also when it is a header above buttons.
	Media *waE2E.Message
	// Unsupported names the type when we can't read it.
	Unsupported string
}

func migrateOptions(db *sql.DB) error {
	if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN options TEXT`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		return fmt.Errorf("add messages.options: %w", err)
	}
	return nil
}

// silentFields are message types that don't show as a message of their own.
var silentFields = map[protoreflect.Name]bool{
	"messageContextInfo":                         true,
	"senderKeyDistributionMessage":               true,
	"fastRatchetKeySenderKeyDistributionMessage": true,
	"groupRootKeyShare":                          true,
	"rootSecretDistributeMessage":                true,
	"protocolMessage":                            true, // edits, deletions, settings
	"secretEncryptedMessage":                     true, // encrypted edits
	"reactionMessage":                            true,
	"encReactionMessage":                         true,
	"pollUpdateMessage":                          true, // votes
	"pollAddOptionMessage":                       true,
	"encEventResponseMessage":                    true,
	"keepInChatMessage":                          true,
	"pinInChatMessage":                           true,
	"stickerSyncRmrMessage":                      true,
	"messageHistoryBundle":                       true,
	"messageHistoryNotice":                       true,
	"albumMessage":                               true, // its photos arrive on their own
	"associatedChildMessage":                     true, // a second copy of an album photo
}

// unwrapMessage takes a message out of its envelopes: disappearing, view once,
// sent from another device, document with caption and so on.
func unwrapMessage(msg *waE2E.Message) *waE2E.Message {
	for depth := 0; msg != nil && depth < 10; depth++ {
		inner := msg.GetDeviceSentMessage().GetMessage()
		if inner == nil {
			msg.ProtoReflect().Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
				if f.Message() == nil || silentFields[f.Name()] {
					return true
				}
				if w, ok := v.Message().Interface().(*waE2E.FutureProofMessage); ok {
					inner = w.GetMessage()
				}
				return inner == nil
			})
		}
		if inner == nil {
			break
		}
		msg = inner
	}
	return msg
}

// readMessage reads any message, and names its type if it can't.
func readMessage(msg *waE2E.Message) messageBody {
	msg = unwrapMessage(msg)
	if msg == nil {
		return messageBody{}
	}
	body, known := readInteractive(msg)
	if !known {
		body = messageBody{Text: extractTextContent(msg), Media: msg}
	}
	for i := range body.Options {
		body.Options[i].Index = i + 1
	}
	if mediaType, _, _, _, _, _, _ := extractMediaInfo(body.Media); body.Text == "" && len(body.Options) == 0 && mediaType == "" {
		body.Unsupported = unsupportedType(msg)
		if body.Unsupported != "" {
			body.Text = "[unsupported: " + body.Unsupported + "]"
		}
	}
	return body
}

// readForStorage is readMessage that also logs types we can't read.
func readForStorage(msg *waE2E.Message, id string, log waLog.Logger) messageBody {
	body := readMessage(msg)
	if body.Unsupported != "" {
		log.Warnf("Message %s has an unsupported type: %s", id, body.Unsupported)
	}
	return body
}

// optionsJSON is the value for messages.options, NULL without options.
func (b messageBody) optionsJSON() any {
	if len(b.Options) == 0 {
		return nil
	}
	data, err := json.Marshal(b.Options)
	if err != nil {
		return nil
	}
	return string(data)
}

// unsupportedType names the content of a message, or returns "" if it has none to show.
func unsupportedType(msg *waE2E.Message) string {
	if isScheduledSeal(msg.GetConditionalRevealMessage()) {
		return "" // shown once it is due, see reveal.go
	}
	name, silent := "", false
	m := msg.ProtoReflect()
	m.Range(func(f protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		switch {
		case f.Name() == "conversation" || f.Name() == "extendedTextMessage": // blank text
			silent = true
		case !silentFields[f.Name()]:
			name = string(f.Name())
			return false
		case f.Name() != "messageContextInfo" && f.Name() != "senderKeyDistributionMessage":
			silent = true
		}
		return true
	})
	if name != "" || silent {
		return name
	}
	// A type newer than our copy of WhatsApp's schema only has a number.
	if num, _, n := protowire.ConsumeTag(m.GetUnknown()); n > 0 {
		return fmt.Sprintf("field %d", num)
	}
	return ""
}

// readInteractive reads messages with buttons or lists, and the replies to
// them. known is false for every other type.
func readInteractive(msg *waE2E.Message) (body messageBody, known bool) {
	switch {
	case msg.GetButtonsMessage() != nil:
		return readButtons(msg.GetButtonsMessage()), true
	case msg.GetTemplateMessage() != nil:
		return readTemplate(msg.GetTemplateMessage()), true
	case msg.GetHighlyStructuredMessage() != nil:
		h := msg.GetHighlyStructuredMessage()
		if h.GetHydratedHsm() != nil {
			return readTemplate(h.GetHydratedHsm()), true
		}
		return messageBody{Text: hsmText(h)}, true
	case msg.GetListMessage() != nil:
		return readList(msg.GetListMessage()), true
	case msg.GetInteractiveMessage() != nil:
		return readNativeFlow(msg.GetInteractiveMessage()), true

	case msg.GetButtonsResponseMessage() != nil:
		r := msg.GetButtonsResponseMessage()
		return messageBody{Text: firstOf(r.GetSelectedDisplayText(), r.GetSelectedButtonID())}, true
	case msg.GetTemplateButtonReplyMessage() != nil:
		r := msg.GetTemplateButtonReplyMessage()
		return messageBody{Text: firstOf(r.GetSelectedDisplayText(), r.GetSelectedID())}, true
	case msg.GetListResponseMessage() != nil:
		r := msg.GetListResponseMessage()
		return messageBody{Text: firstOf(joinText(r.GetTitle(), r.GetDescription()), r.GetSingleSelectReply().GetSelectedRowID())}, true
	case msg.GetInteractiveResponseMessage() != nil:
		r := msg.GetInteractiveResponseMessage()
		p := parseParams(r.GetNativeFlowResponseMessage().GetParamsJSON())
		return messageBody{Text: firstOf(r.GetBody().GetText(), p.DisplayText, p.Title, p.ID)}, true
	}
	return messageBody{}, false
}

func readButtons(b *waE2E.ButtonsMessage) messageBody {
	body := messageBody{
		Text:  joinText(b.GetText(), b.GetContentText(), b.GetFooterText()),
		Media: headerMedia(b.GetImageMessage(), b.GetVideoMessage(), b.GetDocumentMessage()),
	}
	for _, btn := range b.GetButtons() {
		if flow := btn.GetNativeFlowInfo(); flow != nil {
			body.Options = append(body.Options, flowOptions(flow.GetName(), flow.GetParamsJSON(), btn.GetButtonText().GetDisplayText())...)
			continue
		}
		body.Options = append(body.Options, messageOption{
			ID: btn.GetButtonID(), Label: firstOf(btn.GetButtonText().GetDisplayText(), btn.GetButtonID()), Type: "quick_reply"})
	}
	return body
}

func readTemplate(t *waE2E.TemplateMessage) messageBody {
	if i := t.GetInteractiveMessageTemplate(); i != nil {
		return readNativeFlow(i)
	}
	h := t.GetHydratedTemplate()
	if h == nil {
		h = t.GetHydratedFourRowTemplate()
	}
	if h == nil {
		return readRawTemplate(t.GetFourRowTemplate())
	}
	body := messageBody{
		Text:  joinText(h.GetHydratedTitleText(), h.GetHydratedContentText(), h.GetHydratedFooterText()),
		Media: headerMedia(h.GetImageMessage(), h.GetVideoMessage(), h.GetDocumentMessage()),
	}
	for _, btn := range h.GetHydratedButtons() {
		if b := btn.GetQuickReplyButton(); b != nil {
			body.Options = append(body.Options, messageOption{ID: b.GetID(), Label: firstOf(b.GetDisplayText(), b.GetID()), Type: "quick_reply"})
		} else if b := btn.GetUrlButton(); b != nil {
			body.Options = append(body.Options, messageOption{Label: firstOf(b.GetDisplayText(), b.GetURL()), Type: "cta_url", URL: b.GetURL()})
		} else if b := btn.GetCallButton(); b != nil {
			body.Options = append(body.Options, callOption("", b.GetDisplayText(), b.GetPhoneNumber()))
		}
	}
	return body
}

// readRawTemplate reads the older template form, whose texts are name + parameters.
func readRawTemplate(t *waE2E.TemplateMessage_FourRowTemplate) messageBody {
	body := messageBody{
		Text:  joinText(hsmText(t.GetHighlyStructuredMessage()), hsmText(t.GetContent()), hsmText(t.GetFooter())),
		Media: headerMedia(t.GetImageMessage(), t.GetVideoMessage(), t.GetDocumentMessage()),
	}
	for _, btn := range t.GetButtons() {
		if b := btn.GetQuickReplyButton(); b != nil {
			body.Options = append(body.Options, messageOption{ID: b.GetID(), Label: firstOf(hsmText(b.GetDisplayText()), b.GetID()), Type: "quick_reply"})
		} else if b := btn.GetUrlButton(); b != nil {
			url := hsmText(b.GetURL())
			body.Options = append(body.Options, messageOption{Label: firstOf(hsmText(b.GetDisplayText()), url), Type: "cta_url", URL: url})
		} else if b := btn.GetCallButton(); b != nil {
			body.Options = append(body.Options, callOption("", hsmText(b.GetDisplayText()), hsmText(b.GetPhoneNumber())))
		}
	}
	return body
}

func readList(l *waE2E.ListMessage) messageBody {
	body := messageBody{Text: joinText(l.GetTitle(), l.GetDescription(), l.GetFooterText())}
	for _, s := range l.GetSections() {
		for _, r := range s.GetRows() {
			body.Options = append(body.Options, messageOption{ID: r.GetRowID(), Label: firstOf(r.GetTitle(), r.GetRowID()),
				Type: "list_row", Section: s.GetTitle(), Description: r.GetDescription()})
		}
	}
	return body
}

func readNativeFlow(i *waE2E.InteractiveMessage) messageBody {
	h := i.GetHeader()
	body := messageBody{
		Text:  joinText(h.GetTitle(), h.GetSubtitle(), i.GetBody().GetText(), i.GetFooter().GetText()),
		Media: headerMedia(h.GetImageMessage(), h.GetVideoMessage(), h.GetDocumentMessage()),
	}
	for _, btn := range i.GetNativeFlowMessage().GetButtons() {
		body.Options = append(body.Options, flowOptions(btn.GetName(), btn.GetButtonParamsJSON(), "")...)
	}
	for _, c := range i.GetCarouselMessage().GetCards() {
		card := readNativeFlow(c)
		body.Text = joinText(body.Text, card.Text)
		body.Options = append(body.Options, card.Options...)
		if body.Media == nil {
			body.Media = card.Media
		}
	}
	return body
}

// flowParams is the JSON inside native flow buttons and the replies to them.
type flowParams struct {
	DisplayText string `json:"display_text"`
	Title       string `json:"title"`
	ID          string `json:"id"`
	URL         string `json:"url"`
	PhoneNumber string `json:"phone_number"`
	CopyCode    string `json:"copy_code"`
	Sections    []struct {
		Title string `json:"title"`
		Rows  []struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"rows"`
	} `json:"sections"`
}

// parseParams keeps whatever it could read of params it doesn't fully understand.
func parseParams(params string) flowParams {
	var p flowParams
	json.Unmarshal([]byte(params), &p)
	return p
}

// flowOptions returns the options of one native flow button: a menu has many.
func flowOptions(name, params, label string) []messageOption {
	p := parseParams(params)
	label = firstOf(label, p.DisplayText, p.Title, p.ID, name)
	switch name {
	case "single_select":
		var options []messageOption
		for _, s := range p.Sections {
			for _, r := range s.Rows {
				options = append(options, messageOption{ID: r.ID, Label: firstOf(r.Title, r.ID),
					Type: name, Section: s.Title, Description: r.Description})
			}
		}
		if len(options) > 0 {
			return options
		}
	case "cta_call":
		return []messageOption{callOption(p.ID, label, p.PhoneNumber)}
	case "cta_copy":
		return []messageOption{{ID: firstOf(p.ID, p.CopyCode), Label: label, Type: name, Description: p.CopyCode}}
	}
	return []messageOption{{ID: p.ID, Label: label, Type: firstOf(name, "button"), URL: p.URL}}
}

func callOption(id, label, phone string) messageOption {
	o := messageOption{ID: id, Label: firstOf(label, phone), Type: "cta_call"}
	if phone != "" {
		o.URL = "tel:" + phone
	}
	return o
}

// headerMedia wraps the attachment above the buttons as a message, nil without one.
func headerMedia(img *waE2E.ImageMessage, vid *waE2E.VideoMessage, doc *waE2E.DocumentMessage) *waE2E.Message {
	if img == nil && vid == nil && doc == nil {
		return nil
	}
	return &waE2E.Message{ImageMessage: img, VideoMessage: vid, DocumentMessage: doc}
}

func hsmText(h *waE2E.HighlyStructuredMessage) string {
	if h.GetHydratedHsm() != nil {
		return readTemplate(h.GetHydratedHsm()).Text
	}
	params := h.GetParams()
	if len(params) == 0 {
		for _, p := range h.GetLocalizableParams() {
			params = append(params, p.GetDefault())
		}
	}
	return firstOf(strings.Join(params, " "), h.GetElementName())
}

func firstOf(texts ...string) string {
	for _, t := range texts {
		if strings.TrimSpace(t) != "" {
			return t
		}
	}
	return ""
}

// joinText puts the parts that have text on lines of their own.
func joinText(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}
