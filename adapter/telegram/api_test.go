package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

const (
	topic    = "telegram:-100:7"
	business = "telegram:biz:conn:42"
)

func TestCallsToTelegram(t *testing.T) {
	tests := []struct {
		name   string
		call   func(ctx context.Context, a *Adapter) error
		method string
		args   map[string]any
	}{
		{
			name:   "delete",
			call:   func(ctx context.Context, a *Adapter) error { return a.DeleteMessage(ctx, topic, "-100:5") },
			method: "deleteMessage", args: map[string]any{"chat_id": "-100", "message_id": 5.0},
		},
		{
			name:   "delete a bare message ID",
			call:   func(ctx context.Context, a *Adapter) error { return a.DeleteMessage(ctx, topic, "5") },
			method: "deleteMessage", args: map[string]any{"chat_id": "-100", "message_id": 5.0},
		},
		{
			name: "add reaction",
			call: func(ctx context.Context, a *Adapter) error {
				return a.AddReaction(ctx, topic, "-100:5", chat.EmojiThumbsUp)
			},
			method: "setMessageReaction",
			args:   map[string]any{"message_id": 5.0, "reaction": []any{map[string]any{"type": "emoji", "emoji": "👍"}}},
		},
		{
			name:   "add a custom reaction",
			call:   func(ctx context.Context, a *Adapter) error { return a.AddReaction(ctx, topic, "-100:5", "custom:77") },
			method: "setMessageReaction",
			args:   map[string]any{"reaction": []any{map[string]any{"type": "custom_emoji", "custom_emoji_id": "77"}}},
		},
		{
			name: "remove reaction",
			call: func(ctx context.Context, a *Adapter) error {
				return a.RemoveReaction(ctx, topic, "-100:5", chat.EmojiThumbsUp)
			},
			method: "setMessageReaction", args: map[string]any{"message_id": 5.0, "reaction": []any{}},
		},
		{
			name: "reply",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.Reply(ctx, topic, "-100:5", chat.Text("yes"))
				return err
			},
			method: "sendMessage",
			args:   map[string]any{"text": "yes", "message_thread_id": 7.0, "reply_parameters": map[string]any{"message_id": 5.0, "allow_sending_without_reply": true}},
		},
		{
			name: "post to a bare chat ID",
			call: func(ctx context.Context, a *Adapter) error {
				_, err := a.PostChannelMessage(ctx, "-100", chat.Text("hello"))
				return err
			},
			method: "sendMessage", args: map[string]any{"chat_id": "-100", "text": "hello"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if err := tt.call(t.Context(), b.adapter); err != nil {
				t.Fatal(err)
			}
			calls := b.api.callsTo(tt.method)
			if len(calls) != 1 {
				t.Fatalf("calls = %v", b.api.methods())
			}
			for k, want := range tt.args {
				if got := calls[0].JSON[k]; !reflect.DeepEqual(got, want) {
					t.Errorf("%s = %v, want %v", k, got, want)
				}
			}
			b.api.failOnce(tt.method, http.StatusForbidden, "Forbidden: bot was kicked")
			if e, ok := errors.AsType[*APIError](tt.call(t.Context(), b.adapter)); !ok || !strings.Contains(e.Description, "kicked") {
				t.Errorf("a refused call returned %v", e)
			}
		})
	}
}

func TestMessageIDsMustFitTheThread(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, tt := range []struct{ thread, message string }{
		{topic, "-200:5"}, {topic, "five"}, {topic, "-5"}, {"slack:C1:1", "5"}, {"telegram:-100:x", "5"},
	} {
		if err := b.adapter.DeleteMessage(t.Context(), tt.thread, tt.message); err == nil {
			t.Errorf("deleting %s in %s succeeded", tt.message, tt.thread)
		}
		if err := b.adapter.AddReaction(t.Context(), tt.thread, tt.message, chat.EmojiHeart); err == nil {
			t.Errorf("reacting to %s in %s succeeded", tt.message, tt.thread)
		}
	}
	if len(b.api.callsTo("deleteMessage"))+len(b.api.callsTo("setMessageReaction")) != 0 {
		t.Errorf("calls = %v", b.api.methods())
	}
}

func TestDescribesChats(t *testing.T) {
	ctx := t.Context()
	b := newTestBot(t, Config{})
	chats := map[string]string{
		"-100": `{"id":-100,"type":"supergroup","title":"Ops"}`,
		"42":   `{"id":42,"type":"private","first_name":"Carol","last_name":"Lee"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args struct {
			ChatID string `json:"chat_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&args)
		switch c, ok := chats[args.ChatID]; {
		case strings.HasSuffix(r.URL.Path, "/getWebhookInfo"):
			_, _ = io.WriteString(w, `{"ok":true,"result":{"url":"https://x.test/hook","pending_update_count":3}}`)
		case !ok:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
		case strings.HasSuffix(r.URL.Path, "/getChatMemberCount"):
			_, _ = io.WriteString(w, `{"ok":true,"result":9}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"result":`+c+`}`)
		}
	}))
	t.Cleanup(srv.Close)
	b.adapter.api = srv.URL

	th, err := b.adapter.FetchThread(ctx, topic)
	if err != nil {
		t.Fatal(err)
	}
	if th.ID != topic || th.ChannelID != "telegram:-100" || th.ChannelName != "Ops" || th.IsDM || th.Metadata["messageThreadId"] != int64(7) {
		t.Errorf("topic = %+v", th)
	}
	dm, err := b.adapter.FetchThread(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	if dm.ID != "telegram:42" || dm.ChannelID != "telegram:42" || dm.ChannelName != "Carol Lee" || !dm.IsDM || dm.Visibility != chat.VisibilityPrivate {
		t.Errorf("private chat = %+v", dm)
	}
	channel, err := b.adapter.FetchChannelInfo(ctx, "telegram:-100")
	if err != nil {
		t.Fatal(err)
	}
	if channel.ID != "telegram:-100" || channel.Name != "Ops" || channel.MemberCount != 9 {
		t.Errorf("channel = %+v", channel)
	}
	if customer, err := b.adapter.FetchChannelInfo(ctx, business); err != nil || customer.ID != business {
		t.Errorf("business chat = %+v, %v; want its ID apart from the direct chat's", customer, err)
	}
	user, err := b.adapter.FetchUser(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	if user.UserID != "42" || user.FullName != "Carol Lee" || user.UserName != "Carol" {
		t.Errorf("user = %+v", user)
	}
	if group, err := b.adapter.FetchUser(ctx, "-100"); group != nil || err != nil {
		t.Errorf("a group as a user = %+v, %v", group, err)
	}
	if info, err := b.adapter.WebhookInfo(ctx); err != nil || info.URL != "https://x.test/hook" || info.PendingUpdateCount != 3 {
		t.Errorf("webhook = %+v, %v", info, err)
	}
	for _, id := range []string{"telegram:77", "not a chat"} {
		if _, err := b.adapter.FetchThread(ctx, id); err == nil {
			t.Errorf("FetchThread(%q) succeeded", id)
		}
		if _, err := b.adapter.FetchChannelInfo(ctx, id); err == nil {
			t.Errorf("FetchChannelInfo(%q) succeeded", id)
		}
	}
}

func TestAttachmentsAreSentByType(t *testing.T) {
	data := func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("DATA")), nil }
	tests := []struct {
		name   string
		att    chat.Attachment
		method string
		field  string
		args   map[string]any
	}{
		{"photo by URL", chat.Attachment{Type: chat.AttachmentImage, URL: "https://x.test/a.png"}, "sendPhoto", "", map[string]any{"photo": "https://x.test/a.png", "caption": "look"}},
		{"uploaded photo", chat.Attachment{Type: chat.AttachmentImage, Name: "a.png", Fetch: data}, "sendPhoto", "photo", nil},
		{"uploaded video", chat.Attachment{Type: chat.AttachmentVideo, Name: "a.mp4", Fetch: data, Width: 640, Height: 480}, "sendVideo", "video", map[string]any{"width": 640.0, "height": 480.0}},
		{"audio", chat.Attachment{Type: chat.AttachmentAudio, Name: "a.mp3", Fetch: data}, "sendAudio", "audio", nil},
		{"file", chat.Attachment{Type: chat.AttachmentFile, Name: "a.pdf", Fetch: data}, "sendDocument", "document", nil},
		{"a name with a narrow space and a joined emoji", chat.Attachment{Type: chat.AttachmentFile, Name: "Shot 9.41\u202fAM 👩\u200d💻.pdf", Fetch: data}, "sendDocument", "document", nil},
		{"no type", chat.Attachment{Name: "a.bin", Fetch: data}, "sendDocument", "document", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			m := chat.Text("look")
			m.Attachments = []chat.Attachment{tt.att}
			if _, err := b.adapter.PostMessage(t.Context(), topic, m); err != nil {
				t.Fatal(err)
			}
			calls := b.api.callsTo(tt.method)
			if len(calls) != 1 {
				t.Fatalf("calls = %v", b.api.methods())
			}
			if tt.field != "" && calls[0].Files[tt.field] != tt.att.Name {
				t.Errorf("files = %v", calls[0].Files)
			}
			for k, want := range tt.args {
				if got := calls[0].JSON[k]; got != want {
					t.Errorf("%s = %v, want %v", k, got, want)
				}
			}
		})
	}
}

func TestAlbums(t *testing.T) {
	image := chat.Attachment{Type: chat.AttachmentImage, URL: "https://x.test/a.png"}
	video := chat.Attachment{Type: chat.AttachmentVideo, Name: "b.mp4", Width: 640, Height: 480, Fetch: func(context.Context) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("DATA")), nil
	}}
	b := newTestBot(t, Config{})
	m := chat.Text("holiday")
	m.Attachments = []chat.Attachment{image, video}
	if _, err := b.adapter.PostMessage(t.Context(), topic, m); err != nil {
		t.Fatal(err)
	}
	calls := b.api.callsTo("sendMediaGroup")
	if len(calls) != 1 || calls[0].Files["media1"] != "b.mp4" {
		t.Fatalf("calls = %+v", calls)
	}
	want := []any{
		map[string]any{"type": "photo", "media": "https://x.test/a.png", "caption": "holiday"},
		map[string]any{"type": "video", "media": "attach://media1", "width": 640.0, "height": 480.0},
	}
	if got := calls[0].JSON["media"]; !reflect.DeepEqual(got, want) {
		t.Errorf("media = %v", got)
	}

	withButtons := chat.CardMessage(&card.Card{Title: "Pick", Children: []card.Child{card.Actions{card.Button{ID: "a", Label: "A"}}}})
	withButtons.Attachments = m.Attachments
	document := chat.Attachment{Type: chat.AttachmentFile, URL: "https://x.test/a.pdf"}
	for name, m := range map[string]chat.PostableMessage{
		"a photo and a document": {Attachments: []chat.Attachment{image, document}, Files: nil, Body: chat.TextBody("x")},
		"eleven photos":          {Attachments: slices.Repeat([]chat.Attachment{image}, 11), Body: chat.TextBody("x")},
		"buttons":                withButtons,
	} {
		if _, err := b.adapter.PostMessage(t.Context(), topic, m); !errors.Is(err, ErrMediaGroup) {
			t.Errorf("an album with %s = %v, want ErrMediaGroup", name, err)
		}
	}
}

func TestAttachmentsThatCannotBeRead(t *testing.T) {
	b := newTestBot(t, Config{})
	gone := errors.New("gone")
	for name, att := range map[string]chat.Attachment{
		"without data": {Name: "a.png", Type: chat.AttachmentImage},
		"failing":      {Name: "a.png", Fetch: func(context.Context) (io.ReadCloser, error) { return nil, gone }},
		"too large": {Name: "a.png", Fetch: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(io.LimitReader(zeros{}, maxUpload+1)), nil
		}},
	} {
		m := chat.Text("x")
		m.Attachments = []chat.Attachment{att}
		if _, err := b.adapter.PostMessage(t.Context(), topic, m); err == nil {
			t.Errorf("an attachment %s was sent", name)
		} else if name == "failing" && !errors.Is(err, gone) {
			t.Errorf("a failing attachment gave %v", err)
		}
	}
}

func TestDownloadFile(t *testing.T) {
	files := map[string]string{
		"ok":      `{"file_id":"ok","file_path":"docs/a.txt"}`,
		"missing": `{"file_id":"missing","file_path":"docs/none.txt"}`,
		"nopath":  `{"file_id":"nopath"}`,
		"huge":    fmt.Sprintf(`{"file_id":"huge","file_path":"docs/a.txt","file_size":%d}`, maxDownload+1),
		"liar":    `{"file_id":"liar","file_path":"docs/endless"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botbot-token/getFile":
			var args map[string]string
			_ = json.NewDecoder(r.Body).Decode(&args)
			if args["file_id"] == "refused" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: file is too big"}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"result":`+files[args["file_id"]]+`}`)
		case "/file/botbot-token/docs/a.txt":
			_, _ = io.WriteString(w, "hello")
		case "/file/botbot-token/docs/endless":
			_, _ = io.Copy(w, io.LimitReader(zeros{}, maxDownload+1000)) // chunked, so without a length
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	b := newTestBot(t, Config{})
	b.adapter.api = srv.URL
	att := b.adapter.RehydrateAttachment(chat.Attachment{FetchMetadata: map[string]string{"fileId": "ok"}})
	body, err := att.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if data, err := io.ReadAll(body); err != nil || string(data) != "hello" {
		t.Errorf("file = %q, %v", data, err)
	}
	for id, want := range map[string]error{"missing": nil, "nopath": nil, "huge": ErrFileTooLarge, "refused": ErrFileTooLarge} {
		if _, err := b.adapter.DownloadFile(t.Context(), id); err == nil || want != nil && !errors.Is(err, want) || strings.Contains(err.Error(), "bot-token") {
			t.Errorf("DownloadFile(%q) = %v", id, err)
		}
	}
	endless, err := b.adapter.DownloadFile(t.Context(), "liar")
	if err != nil {
		t.Fatal(err)
	}
	defer endless.Close()
	if _, err := io.Copy(io.Discard, endless); !errors.Is(err, ErrFileTooLarge) {
		t.Errorf("reading a file that grew = %v", err)
	}
	if att := b.adapter.RehydrateAttachment(chat.Attachment{Name: "other"}); att.Fetch != nil {
		t.Error("an attachment without a file ID can be fetched")
	}
}

// Messages without text say what they are.
func TestMessagesWithoutText(t *testing.T) {
	for want, content := range map[string]string{
		"📍 Cafe, Main St 1":               `"venue":{"title":"Cafe","address":"Main St 1","location":{}},"location":{"latitude":1,"longitude":2}`,
		"📍 52.5, 13.25":                   `"location":{"latitude":52.5,"longitude":13.25}`,
		"👤 Ann Lee +491":                  `"contact":{"first_name":"Ann","last_name":"Lee","phone_number":"+491"}`,
		"📊 Lunch?":                        `"poll":{"question":"Lunch?"}`,
		"🎲 4":                             `"dice":{"emoji":"🎲","value":4}`,
		"🎮 Chess":                         `"game":{"title":"Chess"}`,
		"🧾 Pro plan — 12.50 EUR":          `"invoice":{"title":"Pro plan","currency":"EUR","total_amount":1250}`,
		"🧾 Pro plan — 1250 JPY":           `"invoice":{"title":"Pro plan","currency":"JPY","total_amount":1250}`,
		"🧾 Pro plan — 1.250 JOD":          `"invoice":{"title":"Pro plan","currency":"JOD","total_amount":1250}`,
		"📖 Story":                         `"story":{"id":1}`,
		"☑️ Trip\n\n- [x] pack\n- [ ] go": `"checklist":{"title":"Trip","tasks":[{"id":1,"text":"pack","completion_date":5},{"id":2,"text":"go","completion_date":0}]}`,
		"⭐ Paid media":                    `"paid_media":{"star_count":5,"paid_media":[{"type":"preview"}]}`,
		"👍":                               `"sticker":{"file_id":"s","emoji":"👍"}`,
		"from a rich message here":        `"rich_message":{"blocks":[{"type":"paragraph","text":"from a rich message here"}]}`,
	} {
		var m Message
		if err := json.Unmarshal([]byte(`{"message_id":1,"chat":{"id":1,"type":"private"},`+content+`}`), &m); err != nil {
			t.Fatal(err)
		}
		if got := messageText(&m); got != want {
			t.Errorf("%s reads %q, want %q", content, got, want)
		}
	}
}

func TestAChecklistKeepsItsFormatting(t *testing.T) {
	var raw Message
	if err := json.Unmarshal([]byte(`{"message_id":1,"chat":{"id":1,"type":"private"},"checklist":{
		"title":"🏝 Trip","title_entities":[{"type":"bold","offset":3,"length":4}],
		"tasks":[{"id":3,"text":"🎒 pack"},{"id":7,"text":"Read the brief","text_entities":[{"type":"text_link","offset":9,"length":5,"url":"https://x.dev/brief"}]}]}}`), &raw); err != nil {
		t.Fatal(err)
	}
	m := New(Config{}).parseMessage(&raw, "telegram:1", nil)
	if want := "☑️ 🏝 **Trip**\n\n- [ ] 🎒 pack\n- [ ] Read the [brief](https://x.dev/brief)"; m.Text != want {
		t.Errorf("text = %q, want %q", m.Text, want)
	}
	if id := raw.Checklist.Tasks[1].ID; id != 7 {
		t.Errorf("task ID = %d, want 7", id)
	}
}

func TestIncomingAttachments(t *testing.T) {
	a := New(Config{})
	for content, want := range map[string]chat.Attachment{
		`"photo":[{"file_id":"s"},{"file_id":"l","width":9,"height":8}]`:                                                                             {Type: chat.AttachmentImage, MIMEType: "image/jpeg", Width: 9, Height: 8},
		`"video":{"file_id":"v","file_name":"a.mp4","mime_type":"video/mp4"}`:                                                                        {Type: chat.AttachmentVideo, Name: "a.mp4", MIMEType: "video/mp4"},
		`"audio":{"file_id":"v","mime_type":"audio/mpeg"}`:                                                                                           {Type: chat.AttachmentAudio, MIMEType: "audio/mpeg"},
		`"voice":{"file_id":"v","mime_type":"audio/ogg"}`:                                                                                            {Type: chat.AttachmentAudio, MIMEType: "audio/ogg"},
		`"document":{"file_id":"v","file_name":"a.pdf"}`:                                                                                             {Type: chat.AttachmentFile, Name: "a.pdf"},
		`"video_note":{"file_id":"v","length":240}`:                                                                                                  {Type: chat.AttachmentVideo, Width: 240, Height: 240},
		`"animation":{"file_id":"v","mime_type":"video/mp4"},"document":{"file_id":"v"}`:                                                             {Type: chat.AttachmentVideo, MIMEType: "video/mp4"},
		`"sticker":{"file_id":"v"}`:                                                                                                                  {Type: chat.AttachmentImage, MIMEType: "image/webp"},
		`"sticker":{"file_id":"v","is_video":true}`:                                                                                                  {Type: chat.AttachmentVideo, MIMEType: "video/webm"},
		`"sticker":{"file_id":"v","is_animated":true}`:                                                                                               {Type: chat.AttachmentFile, MIMEType: "application/x-tgsticker"},
		`"rich_message":{"blocks":[{"type":"details","blocks":[{"type":"photo","photo":[{"file_id":"p"}]}]}]}`:                                       {Type: chat.AttachmentImage, MIMEType: "image/jpeg"},
		`"rich_message":{"blocks":[{"type":"list","items":[{"blocks":[{"type":"audio","audio":{"file_id":"p"}}]}]}]}`:                                {Type: chat.AttachmentAudio},
		`"rich_message":{"blocks":[{"type":"expandable_blockquote","blocks":[{"type":"document","document":{"file_id":"p","file_name":"a.pdf"}}]}]}`: {Type: chat.AttachmentFile, Name: "a.pdf"},
		`"paid_media":{"paid_media":[{"type":"photo","photo":[{"file_id":"p","width":9}]}]}`:                                                         {Type: chat.AttachmentImage, MIMEType: "image/jpeg", Width: 9},
		`"paid_media":{"paid_media":[{"type":"live_photo","live_photo":{"file_id":"v","photo":[{"file_id":"p","width":9}]}}]}`:                       {Type: chat.AttachmentImage, MIMEType: "image/jpeg", Width: 9},
		`"paid_media":{"paid_media":[{"type":"live_photo","live_photo":{"file_id":"p","mime_type":"video/mp4"}}]}`:                                   {Type: chat.AttachmentVideo, MIMEType: "video/mp4"},
		`"paid_media":{"paid_media":[{"type":"video","video":{"file_id":"p","mime_type":"video/mp4"}}]}`:                                             {Type: chat.AttachmentVideo, MIMEType: "video/mp4"},
		`"rich_message":{"blocks":[{"type":"video","video":{"file_id":"p"}}]}`:                                                                       {Type: chat.AttachmentVideo},
		`"rich_message":{"blocks":[{"type":"voice_note","voice_note":{"file_id":"p"}}]}`:                                                             {Type: chat.AttachmentAudio},
		`"rich_message":{"blocks":[{"type":"animation","animation":{"file_id":"p","mime_type":"image/gif"}}]}`:                                       {Type: chat.AttachmentImage, MIMEType: "image/gif"},
	} {
		var m Message
		if err := json.Unmarshal([]byte("{"+content+"}"), &m); err != nil {
			t.Fatal(err)
		}
		got := a.attachments(&m)
		if len(got) != 1 || got[0].Fetch == nil {
			t.Errorf("%s has %+v", content, got)
			continue
		}
		g := got[0]
		if g.Type != want.Type || g.Name != want.Name || g.MIMEType != want.MIMEType || g.Width != want.Width || g.Height != want.Height {
			t.Errorf("%s = %+v, want %+v", content, g, want)
		}
	}
}

func TestAuthorsWithoutAUser(t *testing.T) {
	a := New(Config{})
	for content, want := range map[string]chat.Author{
		`"sender_chat":{"id":-5,"title":"News"}`:                                           {UserID: "chat:-5", FullName: "News", IsBot: chat.BotUnknown},
		`"sender_business_bot":{"id":8,"is_bot":true,"first_name":"Shop"},"from":{"id":9}`: {UserID: "8", FullName: "Shop", IsBot: chat.Bot},
		`"text":"hi"`: {UserID: "-7", FullName: "Ops", IsBot: chat.BotUnknown},
	} {
		var m Message
		if err := json.Unmarshal([]byte(`{"chat":{"id":-7,"title":"Ops"},`+content+"}"), &m); err != nil {
			t.Fatal(err)
		}
		if got := a.messageAuthor(&m); got.UserID != want.UserID || got.FullName != want.FullName || got.IsBot != want.IsBot {
			t.Errorf("%s is by %+v, want %+v", content, got, want)
		}
	}
}

func TestEveryRichBlock(t *testing.T) {
	tests := []struct{ block, markdown, text string }{
		{`{"type":"paragraph","text":[{"type":"italic","text":"a"},{"type":"underline","text":"b"},{"type":"strikethrough","text":"c"},{"type":"spoiler","text":"d"},{"type":"marked","text":"e"}]}`, "*a*<u>b</u>~~c~~||d||==e==", "abcde"},
		{`{"type":"paragraph","text":["H",{"type":"subscript","text":"2"},"O",{"type":"superscript","text":"x"}]}`, "H<sub>2</sub>O<sup>x</sup>", "H2Ox"},
		{`{"type":"paragraph","text":[{"type":"email_address","text":"mail","email_address":"a@x.test"},{"type":"phone_number","text":"call","phone_number":"+49"},{"type":"anchor","name":"top"}]}`, "[mail](<mailto:a@x.test>)[call](<tel:+49>)", "mailcall"},
		{`{"type":"paragraph","text":{"type":"mathematical_expression","expression":"x^2"}}`, "$x^2$", "x^2"},
		{`{"type":"mathematical_expression","expression":"x^2"}`, "$$x^2$$", "x^2"},
		{`{"type":"divider"}`, "---", ""},
		{`{"type":"list","items":[{"label":"1.","blocks":[{"type":"paragraph","text":"one"},{"type":"paragraph","text":"more"}]},{"label":"-","has_checkbox":true,"is_checked":true,"blocks":[{"type":"paragraph","text":"done"}]},{"label":"-","has_checkbox":true,"blocks":[{"type":"paragraph","text":"open"}]}]}`, "1. one\n   \n   more\n- [x] done\n- [ ] open", "1. one\n  more\n- [x] done\n- [ ] open"},
		{`{"type":"blockquote","blocks":[{"type":"paragraph","text":"wise"}],"credit":"Me"}`, "> wise\n> \n> Me", "wise\n\nMe"},
		{`{"type":"pullquote","text":"wise","credit":"Me"}`, "> wise\n> \n> Me", "wise\n\nMe"},
		{`{"type":"collage","blocks":[{"type":"photo","caption":{"text":"left"}}],"caption":{"text":"both","credit":"Ann"}}`, "left\n\nboth\nAnn", "left\n\nboth\nAnn"},
		{`{"type":"details","summary":"More","blocks":[{"type":"paragraph","text":"inside"}]}`, "More\n\ninside", "More\n\ninside"},
		{`{"type":"map","caption":{"text":"here"}}`, "here", "here"},
		{`{"type":"map","location":{"latitude":52.5,"longitude":13.4},"caption":{"text":"here"}}`, "here", "here"},
		{`{"type":"map"}`, "", ""},
		{`{"type":"map","location":{"latitude":52.5,"longitude":13.4},"zoom":3}`, "📍 52.5, 13.4", "📍 52.5, 13.4"},
		{`{"type":"table","caption":"Builds","cells":[[{"text":"a"},{"text":"b"}]]}`, "Builds\n\n| a | b |\n| --- | --- |", "Builds\n\na\tb"},
		{`{"type":"table","caption":"Empty"}`, "Empty", "Empty"},
		{`{"type":"list","items":[{"label":"•","blocks":[{"type":"paragraph","text":"a"}]},{"label":"•","blocks":[{"type":"paragraph","text":"b"}]}]}`, "- a\n- b", "• a\n• b"},
		{`{"type":"expandable_blockquote","blocks":[{"type":"paragraph","text":"wise"}],"credit":"Me"}`, "> wise\n> \n> Me", "wise\n\nMe"},
		{`{"type":"expandable_blockquote","text":"wise"}`, "> wise", "wise"},
		{`{"type":"document","document":{"file_id":"d"},"caption":{"text":"the report"}}`, "the report", "the report"},
		{`{"type":"buttons","buttons":[{"text":"Yes","callback_data":"y"},{"text":"No","callback_data":"n"}]}`, "Yes / No", "Yes / No"},
		{`{"type":"paragraph","text":["Press ",{"type":"button","button":{"text":"Start","callback_data":"s"}}]}`, "Press Start", "Press Start"},
		{`{"type":"from the future","text":"?"}`, "", ""},
	}
	for _, tt := range tests {
		m := richMessage(t, `{"blocks":[`+tt.block+`]}`)
		if got := RichToMarkdown(m); got != tt.markdown {
			t.Errorf("%s\nas Markdown %q\n       want %q", tt.block, got, tt.markdown)
		}
		if got := RichToText(m); got != strings.TrimSpace(tt.text) {
			t.Errorf("%s\nas text %q\n   want %q", tt.block, got, tt.text)
		}
	}
}

// getChat may not know a business customer, whose last message then says who
// they are.
func TestBusinessThreadInfo(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.failOnce("getChat", http.StatusBadRequest, "Bad Request: chat not found")
	if _, err := b.adapter.FetchThread(t.Context(), business); err == nil {
		t.Error("an unknown customer was described")
	}
	if err := b.adapter.AddReaction(t.Context(), business, "42:5", chat.EmojiHeart); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("AddReaction = %v", err)
	}
}

func TestTokenFunc(t *testing.T) {
	broken := errors.New("vault is sealed")
	tests := []struct {
		name  string
		token string
		err   error
		ok    bool
	}{
		{"a token", "123:abc", nil, true},
		{"an error", "", broken, false},
		{"no token", "", nil, false},
	}
	for _, tt := range tests {
		a := New(Config{BotToken: "unused", TokenFunc: func(context.Context) (string, error) { return tt.token, tt.err }})
		got, err := a.token(t.Context())
		if got != tt.token || (err == nil) != tt.ok || tt.err != nil && !errors.Is(err, tt.err) {
			t.Errorf("%s: token = %q, %v", tt.name, got, err)
		}
	}
}

// Telegram says how long to wait in the body, a proxy before it in a header.
func TestRateLimitSaysHowLongToWait(t *testing.T) {
	tests := []struct {
		body, header string
		want         time.Duration
	}{
		{`{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`, "", 7 * time.Second},
		{`{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`, "30", 7 * time.Second},
		{`{"ok":false,"error_code":429}`, "30", 30 * time.Second},
	}
	for _, tt := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", tt.header)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, tt.body)
		}))
		err := New(Config{BotToken: "t", APIURL: srv.URL}).doOnce(t.Context(), srv.Client(), "sendMessage", []byte("{}"), "application/json", nil)
		srv.Close()
		var limited *chat.RateLimitError
		if !errors.As(err, &limited) || limited.RetryAfter != tt.want {
			t.Errorf("%s with Retry-After %q: %v, want a wait of %v", tt.body, tt.header, err, tt.want)
		}
	}
}

// zeros is an endless file.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
