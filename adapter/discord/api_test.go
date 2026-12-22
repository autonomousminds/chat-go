package discord

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/markdown"
)

func TestReadsFromDiscord(t *testing.T) {
	ctx := t.Context()
	replies := map[string]string{
		"GET /channels/222":          `{"id":"222","type":0,"guild_id":"111","name":"general","member_count":12}`,
		"GET /channels/333":          `{"id":"333","type":11,"parent_id":"222","guild_id":"111","name":"deploys"}`,
		"GET /channels/777":          `{"id":"777","type":1}`,
		"GET /channels/222/messages": `[{"id":"602","content":"second","author":{"id":"500","username":"alice"}},{"id":"601","content":"first","author":{"id":"500","username":"alice"}}]`,
		"GET /users/500":             `{"id":"500","username":"alice","global_name":"Alice","avatar":"abc"}`,
		"POST /users/@me/channels":   `{"id":"777","type":1}`,
	}
	a, _ := newScriptedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		reply, ok := replies[r.Method+" "+r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			reply = `{"message":"Missing Access","code":50001}`
		}
		_, _ = io.WriteString(w, reply)
	})

	page, err := a.FetchChannelMessages(ctx, "discord:111:222:333", chat.FetchOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 || page.Messages[0].Text != "first" || page.Messages[0].ThreadID != "discord:111:222" || page.NextCursor != "601" {
		t.Errorf("channel messages = %+v", page)
	}

	thread, err := a.FetchThread(ctx, "discord:111:222:333")
	if err != nil {
		t.Fatal(err)
	}
	if thread.ChannelID != "discord:111:222" || thread.ChannelName != "general" || thread.IsDM {
		t.Errorf("thread = %+v", thread)
	}

	channel, err := a.FetchChannelInfo(ctx, "discord:111:222")
	if err != nil {
		t.Fatal(err)
	}
	if channel.Name != "general" || channel.MemberCount != 12 || channel.IsDM {
		t.Errorf("channel = %+v", channel)
	}

	user, err := a.FetchUser(ctx, "500")
	if err != nil {
		t.Fatal(err)
	}
	if user.FullName != "Alice" || user.AvatarURL != "https://cdn.discordapp.com/avatars/500/abc.png" {
		t.Errorf("user = %+v", user)
	}

	dm, err := a.OpenDM(ctx, "500")
	if err != nil || dm != "discord:@me:777" || !a.IsDM(dm) {
		t.Errorf("OpenDM = %q, %v", dm, err)
	}
	if info, err := a.FetchThread(ctx, dm); err != nil || !info.IsDM {
		t.Errorf("the DM = %+v, %v", info, err)
	}
	if got := a.MentionUser("500"); got != "<@500>" {
		t.Errorf("MentionUser = %q", got)
	}

	for name, read := range map[string]func(id string) error{
		"FetchChannelMessages": func(id string) error {
			_, err := a.FetchChannelMessages(ctx, id, chat.FetchOptions{})
			return err
		},
		"FetchThread":      func(id string) error { _, err := a.FetchThread(ctx, id); return err },
		"FetchChannelInfo": func(id string) error { _, err := a.FetchChannelInfo(ctx, id); return err },
		"OpenDM":           func(id string) error { _, err := a.OpenDM(ctx, id); return err },
	} {
		if err := read("slack:C1"); err == nil {
			t.Errorf("%s accepted a Slack ID", name)
		}
		if name == "OpenDM" {
			continue
		}
		if err := read("discord:111:999"); !hasStatus(err, http.StatusForbidden) {
			t.Errorf("%s of a hidden channel = %v", name, err)
		}
	}
}

func TestRemoveReaction(t *testing.T) {
	b := newTestBot(t, Config{})
	if err := b.adapter.RemoveReaction(t.Context(), "discord:111:222:333", "601", chat.EmojiThumbsUp); err != nil {
		t.Fatal(err)
	}
	if len(b.api.callsTo(http.MethodDelete, "/channels/333/messages/601/reactions/👍/@me")) != 1 {
		t.Errorf("calls = %+v", b.api.calls)
	}
}

// Attachments are downloaded from Discord's signed URLs, without the token.
func TestAttachments(t *testing.T) {
	var auth []string
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.URL.Path != "/plan.pdf" {
			http.Error(w, "expired", http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "the plan")
	}))
	t.Cleanup(cdn.Close)
	b := newTestBot(t, Config{HTTPClient: cdn.Client()})
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error { got = m; return nil })
	message := gatewayMessage("950", "333", "<@"+testAppID+"> see these")
	message["thread"] = map[string]any{"id": "333", "parent_id": "222"}
	var files []any
	for _, f := range [][2]string{{"plan.pdf", "application/pdf"}, {"a.png", "image/png"}, {"a.mp4", "video/mp4"}, {"a.ogg", "audio/ogg"}} {
		files = append(files, map[string]any{"id": "1", "filename": f[0], "content_type": f[1], "size": 8, "url": cdn.URL + "/" + f[0]})
	}
	message["attachments"] = files
	b.mustForward("GATEWAY_MESSAGE_CREATE", message)
	if got == nil || len(got.Attachments) != 4 {
		t.Fatalf("message = %+v", got)
	}
	for i, want := range []chat.AttachmentType{chat.AttachmentFile, chat.AttachmentImage, chat.AttachmentVideo, chat.AttachmentAudio} {
		if got.Attachments[i].Type != want {
			t.Errorf("attachment %d is a %s, want %s", i, got.Attachments[i].Type, want)
		}
	}
	body, err := got.Attachments[0].Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if data, err := io.ReadAll(body); err != nil || string(data) != "the plan" {
		t.Errorf("file = %q, %v", data, err)
	}
	if _, err := got.Attachments[1].Fetch(t.Context()); err == nil || strings.Contains(err.Error(), cdn.URL) {
		t.Errorf("an expired file gave %v, want an error without the signed URL", err)
	}
	if strings.Join(auth, "") != "" {
		t.Errorf("the bot's token went to the CDN: %q", auth)
	}
	if att := b.adapter.RehydrateAttachment(chat.Attachment{URL: "file:///etc/passwd"}); att.Fetch != nil {
		t.Error("a URL that is not https can be fetched")
	}
}

// Interactions that arrive over the Gateway are acknowledged with a call.
func TestGatewayInteractionsAndReactions(t *testing.T) {
	gw := newScriptedGateway(t, func(ctx context.Context, conn *websocket.Conn, _ int) {
		serveHello(ctx, conn, time.Minute)
		send := func(event string, data []byte) {
			_ = wsjson.Write(ctx, conn, payload{Op: opDispatch, T: event, D: data})
		}
		send("CHANNEL_CREATE", []byte(`{"id":"222","type":0,"guild_id":"111"}`))
		send("THREAD_LIST_SYNC", []byte(`{"threads":[{"id":"333","type":11,"parent_id":"222"}]}`))
		send("MESSAGE_CREATE", []byte(`{"id":7}`))
		send("INTERACTION_CREATE", interaction(InteractionMessageComponent, `{"custom_id":"approve","component_type":2}`))
		send("INTERACTION_CREATE", interaction(InteractionApplicationCommand, `{"name":"deploy"}`))
		reaction := `{"user_id":"%u","channel_id":"333","message_id":"601","guild_id":"111","emoji":{"name":"👍"}}`
		send("MESSAGE_REACTION_ADD", []byte(strings.Replace(reaction, "%u", testAppID, 1)))
		send("MESSAGE_REACTION_ADD", []byte(strings.Replace(reaction, "%u", "500", 1)))
		_ = readUntilClosed(ctx, conn)
	})
	b := newTestBot(t, Config{GatewayURL: gw.url()})
	seen := make(chan string, 10)
	b.chat.OnAction("approve", func(_ context.Context, e *chat.ActionEvent) error {
		seen <- "action by " + e.User.UserID
		return nil
	})
	b.chat.OnSlashCommand("/deploy", func(context.Context, *chat.SlashCommandEvent) error {
		seen <- "command"
		return nil
	})
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error {
		seen <- "reaction by " + e.User.UserID
		return nil
	})
	stop := runGateway(t, b.adapter)
	want := map[string]bool{"action by 500": true, "command": true, "reaction by 500": true}
	for len(want) > 0 {
		select {
		case s := <-seen:
			if !want[s] {
				t.Errorf("unexpected %s", s)
			}
			delete(want, s)
		case <-time.After(5 * time.Second):
			t.Fatalf("missing %v", want)
		}
	}
	stop()
	if calls := b.api.callsTo(http.MethodPost, "/interactions/1/int-token/callback"); len(calls) != 2 {
		t.Errorf("%d acknowledgements, want 2", len(calls))
	}
}

func TestSectionsInComponentsV2(t *testing.T) {
	table := card.Table{Headers: []string{"Name", "State"}, Rows: [][]string{{"a|b", "up\nnow"}}}
	button := card.Actions{card.Button{ID: "go", Label: "Go"}}
	tests := []struct {
		name string
		card *card.Card
		want []string // parts of the JSON
	}{
		{"text beside a button", &card.Card{Children: []card.Child{card.Section{card.Text{Content: "Ready?"}, button}}}, []string{`"accessory":{"type":2`, `"content":"Ready?"`}},
		{"a button without text", &card.Card{Children: []card.Child{card.Section{button}}}, []string{`"type":1,"components":[{"type":2`}},
		{"an image without text", &card.Card{Children: []card.Child{card.Section{card.Image{URL: "https://x.test/a.png", Alt: "Chart"}}}}, []string{`"type":12`, `"description":"Chart"`}},
		{"a table", &card.Card{Children: []card.Child{card.Section{table}}}, []string{`| Name | State |\n| --- | --- |\n| a\\|b | up now |`}},
		{"a link, a divider and a nested section", &card.Card{Children: []card.Child{card.Section{
			card.Link{Label: "Docs", URL: "https://x.test"}, card.Divider{}, card.Section{card.Fields{{Label: "Owner", Value: "Alice"}}},
		}}}, []string{`[Docs](https://x.test)`, `"type":14`, `**Owner**\nAlice`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := renderJSON(t, tt.card, ContentComponentsV2)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("no %s in %s", want, got)
				}
			}
		})
	}
}

func TestPostKinds(t *testing.T) {
	b := newTestBot(t, Config{})
	for body, want := range map[string]chat.PostableMessage{
		"plain *text*": chat.Text("plain *text*"),
		"**bold**":     chat.Markdown("**bold**"),
		"from a tree":  chat.FromAST(markdown.Doc(markdown.P(markdown.T("from a tree")))),
	} {
		if _, err := b.adapter.PostChannelMessage(t.Context(), "discord:111:222:333", want); err != nil {
			t.Fatal(err)
		}
		calls := b.api.callsTo(http.MethodPost, "/channels/222/messages")
		if got := calls[len(calls)-1].JSON["content"]; got != body {
			t.Errorf("content = %q, want %q", got, body)
		}
	}
}
