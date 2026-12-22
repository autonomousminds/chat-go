package twilio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestMessageResources(t *testing.T) {
	ctx := t.Context()
	const messages = "/2010-04-01/Accounts/AC123/Messages/"
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	thread := ThreadID{Sender: "+15550000001", Recipient: "+15550000002"}.String()
	b.adapter.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		answer := func(status int, body string) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + messages + "SM1.json":
			return answer(http.StatusOK, `{"sid":"SM1","direction":"inbound","from":"+15550000002","body":"look","num_media":"1","date_sent":"Mon, 01 Jan 2024 00:00:03 +0000"}`)
		case "GET " + messages + "SM1/Media.json":
			return answer(http.StatusOK, `{"media_list":[{"uri":"`+messages+`SM1/Media/ME1.json","content_type":"image/png"},{"uri":"`+messages+`SM1/Media/ME2.json","content_type":"video/mp4"},{"uri":"`+messages+`SM1/Media/ME3.json","content_type":"audio/ogg"},{"uri":"`+messages+`SM1/Media/ME4.json","content_type":"text/vcard"}]}`)
		case "GET " + messages + "SM1/Media/ME1":
			return answer(http.StatusOK, "PNG")
		case "GET " + messages + "SM2.json": // a message whose media cannot be listed
			return answer(http.StatusOK, `{"sid":"SM2","direction":"outbound-api","body":"sent","num_media":"1"}`)
		case "DELETE " + messages + "SM1.json":
			return answer(http.StatusNoContent, "")
		}
		return answer(http.StatusNotFound, `{"code":20404,"message":"not found"}`)
	})}

	m, err := b.adapter.FetchMessage(ctx, thread, "SM1")
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "look" || m.Author.UserID != "+15550000002" || m.Author.IsMe || len(m.Attachments) != 4 {
		t.Fatalf("message = %+v", m)
	}
	for i, want := range []chat.AttachmentType{chat.AttachmentImage, chat.AttachmentVideo, chat.AttachmentAudio, chat.AttachmentFile} {
		if m.Attachments[i].Type != want {
			t.Errorf("attachment %d is a %s, want %s", i, m.Attachments[i].Type, want)
		}
	}
	body, err := m.Attachments[0].Fetch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if data, err := io.ReadAll(body); err != nil || string(data) != "PNG" {
		t.Errorf("file = %q, %v", data, err)
	}
	if _, err := m.Attachments[1].Fetch(ctx); err == nil {
		t.Error("a missing file was downloaded")
	}
	elsewhere := b.adapter.RehydrateAttachment(chat.Attachment{URL: "https://evil.test/x"})
	if _, err := elsewhere.Fetch(ctx); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("the account's credentials went to another host: %v", err)
	}

	own, err := b.adapter.FetchMessage(ctx, thread, "SM2")
	if err != nil {
		t.Fatal(err)
	}
	if !own.Author.IsMe || own.Author.UserID != "+15550000001" || own.Text != "sent" || len(own.Attachments) != 0 {
		t.Errorf("own message = %+v", own)
	}

	if err := b.adapter.DeleteMessage(ctx, thread, "SM1"); err != nil {
		t.Errorf("DeleteMessage = %v", err)
	}
	if e, ok := errors.AsType[*APIError](b.adapter.DeleteMessage(ctx, thread, "SM9")); !ok || e.Code != 20404 {
		t.Errorf("deleting an unknown message = %v", e)
	}
	if _, err := b.adapter.FetchMessage(ctx, thread, "SM9"); err == nil {
		t.Error("an unknown message was fetched")
	}
}

func TestConversations(t *testing.T) {
	ctx := t.Context()
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	thread := ThreadID{Sender: "+15550000001", Recipient: "+15550000002"}.String()
	info, err := b.adapter.FetchThread(ctx, thread)
	if err != nil {
		t.Fatal(err)
	}
	if info.ChannelID != thread || !info.IsDM || info.Metadata["recipient"] != "+15550000002" {
		t.Errorf("thread = %+v", info)
	}
	if user, err := b.adapter.FetchUser(ctx, "+15550000002"); err != nil || user.UserID != "+15550000002" {
		t.Errorf("user = %+v, %v", user, err)
	}
	for name, call := range map[string]func(id string) error{
		"ChannelID":     func(id string) error { _, err := b.adapter.ChannelID(id); return err },
		"FetchThread":   func(id string) error { _, err := b.adapter.FetchThread(ctx, id); return err },
		"FetchMessage":  func(id string) error { _, err := b.adapter.FetchMessage(ctx, id, "SM1"); return err },
		"DeleteMessage": func(id string) error { return b.adapter.DeleteMessage(ctx, id, "SM1") },
	} {
		if err := call("slack:C1:1"); !errors.Is(err, chat.ErrInvalidThreadID) {
			t.Errorf("%s of a Slack thread = %v", name, err)
		}
	}
}

func TestChannelOf(t *testing.T) {
	for _, tt := range []struct {
		metadata  string
		addresses []string
		want      Channel
	}{
		{"RCS", nil, ChannelRCS},
		{"mms", nil, ChannelSMS},
		{"whatsapp", nil, ChannelWhatsApp},
		{"", []string{"+1555", "rcs:agent"}, ChannelRCS},
		{"", []string{"whatsapp:+1555"}, ChannelWhatsApp},
		{"", []string{"MG1", "+1555"}, ChannelSMS},
		{"", []string{"MG1", ""}, ""},
	} {
		if got := channelOf(tt.metadata, tt.addresses...); got != tt.want {
			t.Errorf("channelOf(%q, %q) = %q, want %q", tt.metadata, tt.addresses, got, tt.want)
		}
	}
}

// RCS arrives addressed to a phone number, and is answered through the
// Messaging Service or the RCS agent.
func TestRCSThreadsAreKeyedByTheirSender(t *testing.T) {
	const service = "MG00000000000000000000000000000001"
	for _, tt := range []struct {
		name string
		cfg  Config
		form url.Values
		want string
	}{
		{"service in the webhook", Config{}, url.Values{"MessagingServiceSid": {service}}, service},
		{"configured service", Config{MessagingServiceSID: service}, nil, service},
		{"configured agent", Config{RCSSenderID: "agent"}, nil, "rcs:agent"},
		{"neither", Config{PhoneNumber: "+15550000001"}, nil, "+15550000001"},
	} {
		b := newTestBot(t, tt.cfg)
		var got string
		b.chat.OnDirectMessage(func(_ context.Context, th *chat.Thread, _ *chat.Message) error { got = th.ID(); return nil })
		form := smsForm("SM00000000000000000000000000000001", "hi")
		form.Set("ChannelMetadata", `{"type":"rcs"}`)
		for k, v := range tt.form {
			form[k] = v
		}
		b.mustServe(form)
		if want := (ThreadID{Sender: tt.want, Recipient: "+15550000002"}).String(); got != want {
			t.Errorf("%s: thread %q, want %q", tt.name, got, want)
		}
	}
}

// Two processes may create the same template at once; the one that is late
// uses the other's.
func TestTemplateCreatedByAnotherProcess(t *testing.T) {
	b := newTestBot(t, Config{PhoneNumber: "+15550000001"})
	content := &Content{Language: "en", Types: map[string]any{"twilio/text": map[string]any{"body": "hi"}}}
	hash, err := contentHash(content)
	if err != nil {
		t.Fatal(err)
	}
	name := "chat_sdk_" + primaryType(content) + "_" + hash[:16]
	lists := 0
	b.adapter.http = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusConflict, `{"code":20409,"message":"exists"}`
		if r.Method == http.MethodGet {
			lists++
			status, body = http.StatusOK, `{"contents":[],"meta":{}}`
			if lists > 1 {
				body = `{"contents":[{"sid":"HX7","friendly_name":"` + name + `"}],"meta":{}}`
			}
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	for range 2 {
		if sid, err := b.adapter.contentSID(t.Context(), content); err != nil || sid != "HX7" {
			t.Errorf("contentSID = %q, %v", sid, err)
		}
	}
	if lists != 2 {
		t.Errorf("the templates were listed %d times, want 2: the SID is remembered", lists)
	}
}

func TestParseMessage(t *testing.T) {
	if got := markdown.PlainText(ParseMessage("call me")); got != "call me" {
		t.Errorf("ParseMessage = %q", got)
	}
}
