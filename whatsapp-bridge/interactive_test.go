package main

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

func quickButton(id, label string) *waE2E.ButtonsMessage_Button {
	return &waE2E.ButtonsMessage_Button{ButtonID: &id, ButtonText: &waE2E.ButtonsMessage_Button_ButtonText{DisplayText: &label}}
}

func flowButton(name, params string) *waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton {
	return &waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton{Name: &name, ButtonParamsJSON: &params}
}

func nativeFlow(body string, buttons ...*waE2E.InteractiveMessage_NativeFlowMessage_NativeFlowButton) *waE2E.InteractiveMessage {
	return &waE2E.InteractiveMessage{
		Body: &waE2E.InteractiveMessage_Body{Text: &body},
		InteractiveMessage: &waE2E.InteractiveMessage_NativeFlowMessage_{
			NativeFlowMessage: &waE2E.InteractiveMessage_NativeFlowMessage{Buttons: buttons}},
	}
}

func hsm(text string) *waE2E.HighlyStructuredMessage {
	return &waE2E.HighlyStructuredMessage{Params: []string{text}}
}

func hydrated() *waE2E.TemplateMessage_HydratedFourRowTemplate {
	return &waE2E.TemplateMessage_HydratedFourRowTemplate{
		Title:               &waE2E.TemplateMessage_HydratedFourRowTemplate_HydratedTitleText{HydratedTitleText: "Order"},
		HydratedContentText: proto.String("On its way"),
		HydratedFooterText:  proto.String("Shop"),
		HydratedButtons: []*waE2E.HydratedTemplateButton{
			{HydratedButton: &waE2E.HydratedTemplateButton_QuickReplyButton{QuickReplyButton: &waE2E.HydratedTemplateButton_HydratedQuickReplyButton{
				DisplayText: proto.String("Thanks"), ID: proto.String("t")}}},
			{HydratedButton: &waE2E.HydratedTemplateButton_UrlButton{UrlButton: &waE2E.HydratedTemplateButton_HydratedURLButton{
				DisplayText: proto.String("Track"), URL: proto.String("https://x.test/1")}}},
			{HydratedButton: &waE2E.HydratedTemplateButton_CallButton{CallButton: &waE2E.HydratedTemplateButton_HydratedCallButton{
				DisplayText: proto.String("Call"), PhoneNumber: proto.String("+123")}}},
		},
	}
}

var templateOptions = []messageOption{
	{Index: 1, ID: "t", Label: "Thanks", Type: "quick_reply"},
	{Index: 2, Label: "Track", Type: "cta_url", URL: "https://x.test/1"},
	{Index: 3, Label: "Call", Type: "cta_call", URL: "tel:+123"},
}

func cards() *waE2E.Message {
	return &waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{
		Header:      &waE2E.ButtonsMessage_Text{Text: "AMEX Travel"},
		ContentText: proto.String("Choose your card type"),
		FooterText:  proto.String("Reply below"),
		Buttons:     []*waE2E.ButtonsMessage_Button{quickButton("c", "AMEX Centurion"), quickButton("p", "AMEX Platinum")},
	}}
}

const cardsText = "AMEX Travel\nChoose your card type\nReply below"

var cardsOptions = []messageOption{
	{Index: 1, ID: "c", Label: "AMEX Centurion", Type: "quick_reply"},
	{Index: 2, ID: "p", Label: "AMEX Platinum", Type: "quick_reply"},
}

func TestReadMessage(t *testing.T) {
	wrap := func(m *waE2E.Message) *waE2E.FutureProofMessage { return &waE2E.FutureProofMessage{Message: m} }
	menu := `{"title":"Times","sections":[{"title":"Sunday","rows":[{"id":"r1","title":"10:00","description":"Early"},{"id":"r2","title":"12:00"}]}]}`
	newer := &waE2E.Message{MessageContextInfo: &waE2E.MessageContextInfo{}}
	newer.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 9999, protowire.BytesType), []byte("x")))

	for name, c := range map[string]struct {
		msg     *waE2E.Message
		text    string
		options []messageOption
	}{
		"text":    {&waE2E.Message{Conversation: proto.String("hi")}, "hi", nil},
		"buttons": {cards(), cardsText, cardsOptions},
		"buttons with native flow": {&waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{ContentText: proto.String("Pay?"),
			Buttons: []*waE2E.ButtonsMessage_Button{{NativeFlowInfo: &waE2E.ButtonsMessage_Button_NativeFlowInfo{
				Name: proto.String("cta_url"), ParamsJSON: proto.String(`{"display_text":"Pay","url":"https://x.test"}`)}}}}},
			"Pay?", []messageOption{{Index: 1, Label: "Pay", Type: "cta_url", URL: "https://x.test"}}},
		"template": {&waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{HydratedTemplate: hydrated()}},
			"Order\nOn its way\nShop", templateOptions},
		"template hydrated four row": {&waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
			Format: &waE2E.TemplateMessage_HydratedFourRowTemplate_{HydratedFourRowTemplate: hydrated()}}},
			"Order\nOn its way\nShop", templateOptions},
		"template four row": {&waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
			Format: &waE2E.TemplateMessage_FourRowTemplate_{FourRowTemplate: &waE2E.TemplateMessage_FourRowTemplate{
				Content: hsm("Your code"), Buttons: []*waE2E.TemplateButton{{Button: &waE2E.TemplateButton_QuickReplyButton_{
					QuickReplyButton: &waE2E.TemplateButton_QuickReplyButton{ID: proto.String("k"), DisplayText: hsm("OK")}}}}}}}},
			"Your code", []messageOption{{Index: 1, ID: "k", Label: "OK", Type: "quick_reply"}}},
		"template interactive": {&waE2E.Message{TemplateMessage: &waE2E.TemplateMessage{
			Format: &waE2E.TemplateMessage_InteractiveMessageTemplate{
				InteractiveMessageTemplate: nativeFlow("Sure?", flowButton("quick_reply", `{"display_text":"Yes","id":"y"}`))}}},
			"Sure?", []messageOption{{Index: 1, ID: "y", Label: "Yes", Type: "quick_reply"}}},
		"list": {&waE2E.Message{ListMessage: &waE2E.ListMessage{Title: proto.String("Menu"), Description: proto.String("Pick"), FooterText: proto.String("Bye"),
			Sections: []*waE2E.ListMessage_Section{
				{Title: proto.String("Food"), Rows: []*waE2E.ListMessage_Row{{Title: proto.String("Pizza"), RowID: proto.String("1"), Description: proto.String("Hot")}}},
				{Title: proto.String("Drinks"), Rows: []*waE2E.ListMessage_Row{{Title: proto.String("Water"), RowID: proto.String("2")}}}}}},
			"Menu\nPick\nBye", []messageOption{
				{Index: 1, ID: "1", Label: "Pizza", Type: "list_row", Section: "Food", Description: "Hot"},
				{Index: 2, ID: "2", Label: "Water", Type: "list_row", Section: "Drinks"}}},
		"interactive": {&waE2E.Message{InteractiveMessage: nativeFlow("When?",
			flowButton("quick_reply", `{"display_text":"Never","id":"n"}`),
			flowButton("single_select", menu),
			flowButton("cta_url", `{"display_text":"Site","url":"https://x.test"}`),
			flowButton("new_kind", `not json`))},
			"When?", []messageOption{
				{Index: 1, ID: "n", Label: "Never", Type: "quick_reply"},
				{Index: 2, ID: "r1", Label: "10:00", Type: "single_select", Section: "Sunday", Description: "Early"},
				{Index: 3, ID: "r2", Label: "12:00", Type: "single_select", Section: "Sunday"},
				{Index: 4, Label: "Site", Type: "cta_url", URL: "https://x.test"},
				{Index: 5, Label: "new_kind", Type: "new_kind"}}},
		"interactive carousel": {&waE2E.Message{InteractiveMessage: &waE2E.InteractiveMessage{
			Body: &waE2E.InteractiveMessage_Body{Text: proto.String("Deals")},
			InteractiveMessage: &waE2E.InteractiveMessage_CarouselMessage_{CarouselMessage: &waE2E.InteractiveMessage_CarouselMessage{
				Cards: []*waE2E.InteractiveMessage{
					nativeFlow("A", flowButton("quick_reply", `{"display_text":"Buy A","id":"a"}`)),
					nativeFlow("B", flowButton("quick_reply", `{"display_text":"Buy B","id":"b"}`))}}}}},
			"Deals\nA\nB", []messageOption{
				{Index: 1, ID: "a", Label: "Buy A", Type: "quick_reply"}, {Index: 2, ID: "b", Label: "Buy B", Type: "quick_reply"}}},

		"buttons reply": {&waE2E.Message{ButtonsResponseMessage: &waE2E.ButtonsResponseMessage{SelectedButtonID: proto.String("c"),
			Response: &waE2E.ButtonsResponseMessage_SelectedDisplayText{SelectedDisplayText: "AMEX Centurion"}}}, "AMEX Centurion", nil},
		"template reply": {&waE2E.Message{TemplateButtonReplyMessage: &waE2E.TemplateButtonReplyMessage{
			SelectedID: proto.String("t"), SelectedDisplayText: proto.String("Thanks")}}, "Thanks", nil},
		"list reply": {&waE2E.Message{ListResponseMessage: &waE2E.ListResponseMessage{Title: proto.String("Pizza")}}, "Pizza", nil},
		"interactive reply": {&waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
			Body: &waE2E.InteractiveResponseMessage_Body{Text: proto.String("10:00")}}}, "10:00", nil},
		"interactive reply without text": {&waE2E.Message{InteractiveResponseMessage: &waE2E.InteractiveResponseMessage{
			InteractiveResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage_{
				NativeFlowResponseMessage: &waE2E.InteractiveResponseMessage_NativeFlowResponseMessage{ParamsJSON: proto.String(`{"id":"r1"}`)}}}}, "r1", nil},

		"ephemeral": {&waE2E.Message{EphemeralMessage: wrap(cards())}, cardsText, cardsOptions},
		"view once": {&waE2E.Message{ViewOnceMessageV2: wrap(cards())}, cardsText, cardsOptions},
		"nested from own device": {&waE2E.Message{DeviceSentMessage: &waE2E.DeviceSentMessage{
			Message: &waE2E.Message{EphemeralMessage: wrap(&waE2E.Message{ViewOnceMessage: wrap(cards())})}}}, cardsText, cardsOptions},
		"document with caption": {&waE2E.Message{DocumentWithCaptionMessage: wrap(&waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("the bill")}})}, "the bill", nil},

		"unsupported":           {&waE2E.Message{LocationMessage: &waE2E.LocationMessage{}}, "[unsupported: locationMessage]", nil},
		"empty buttons":         {&waE2E.Message{ButtonsMessage: &waE2E.ButtonsMessage{}}, "[unsupported: buttonsMessage]", nil},
		"newer than our schema": {newer, "[unsupported: field 9999]", nil},

		"nothing":          {nil, "", nil},
		"reaction":         {&waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}, "", nil},
		"protocol":         {&waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Key: &waCommon.MessageKey{}}}, "", nil},
		"key distribution": {&waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}, "", nil},
		"scheduled": {&waE2E.Message{ConditionalRevealMessage: &waE2E.ConditionalRevealMessage{RevealKeyID: proto.String("k"),
			ConditionalRevealMessageType: waE2E.ConditionalRevealMessage_SCHEDULED_MESSAGE.Enum()}}, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			// As it would arrive, not as built here.
			if c.msg != nil {
				raw, err := proto.Marshal(c.msg)
				if err != nil {
					t.Fatal(err)
				}
				c.msg = &waE2E.Message{}
				if err := proto.Unmarshal(raw, c.msg); err != nil {
					t.Fatal(err)
				}
			}
			body := readMessage(c.msg)
			if body.Text != c.text {
				t.Errorf("text %q, want %q", body.Text, c.text)
			}
			if !reflect.DeepEqual(body.Options, c.options) {
				t.Errorf("options %+v, want %+v", body.Options, c.options)
			}
		})
	}
}

func TestHeaderImageIsMedia(t *testing.T) {
	msg := cards()
	msg.ButtonsMessage.Header = &waE2E.ButtonsMessage_ImageMessage{ImageMessage: &waE2E.ImageMessage{URL: proto.String("https://x.test/i")}}
	if mt, _, url, _, _, _, _ := extractMediaInfo(readMessage(msg).Media); mt != "image" || url != "https://x.test/i" {
		t.Fatalf("got %q %q", mt, url)
	}
}

func TestOptionsAreStored(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := migrateOptions(store.db); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	now := time.Now()
	store.StoreChat("1@lid", "Bot", "fallback", now)
	body := readMessage(cards())
	if err := store.StoreMessage("m", "1@lid", "1", body.Text, body.optionsJSON(), now, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreMessage("plain", "1@lid", "1", "hi", messageBody{}.optionsJSON(), now, false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	var text string
	var options, none sql.NullString
	store.db.QueryRow(`SELECT content, options FROM messages WHERE id = 'm'`).Scan(&text, &options)
	store.db.QueryRow(`SELECT options FROM messages WHERE id = 'plain'`).Scan(&none)
	var got []messageOption
	if err := json.Unmarshal([]byte(options.String), &got); err != nil || text != cardsText || !reflect.DeepEqual(got, cardsOptions) {
		t.Fatalf("stored %q %s (%v)", text, options.String, err)
	}
	if none.Valid {
		t.Fatalf("plain text got options %q", none.String)
	}
}

func TestTranscriptsOutliveHistorySyncs(t *testing.T) {
	t.Chdir(t.TempDir())
	store, err := NewMessageStore()
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	store.StoreChat("1@lid", "Dana", "fallback", now)
	save := func() {
		if err := store.StoreMessage("v", "1@lid", "1", "", nil, now, false, "audio", "a.ogg", "", nil, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	count := func() (n int) {
		store.db.QueryRow(`SELECT COUNT(*) FROM transcripts`).Scan(&n)
		return n
	}
	save()
	if _, err := store.db.Exec(`INSERT INTO transcripts VALUES ('v', '1@lid', 'hi')`); err != nil {
		t.Fatal(err)
	}
	save()
	if count() != 1 {
		t.Fatal("storing the message again dropped its transcript")
	}
	store.db.Exec(`DELETE FROM messages WHERE chat_jid = '1@lid'`)
	if count() != 0 {
		t.Fatal("the transcript outlived its deleted message")
	}
}
