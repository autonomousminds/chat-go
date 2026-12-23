package slack

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/failstore"
)

func TestCallsToSlack(t *testing.T) {
	const thread = "slack:C1:1.2"
	tests := []struct {
		name   string
		call   func(ctx context.Context, a *Adapter) (string, error)
		reply  map[string]any
		method string
		args   map[string]string
		want   string // what the call returns
	}{
		{
			name: "add reaction",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.AddReaction(ctx, thread, "1.3", chat.EmojiThumbsUp)
			},
			method: "reactions.add", args: map[string]string{"channel": "C1", "timestamp": "1.3", "name": "+1"},
		},
		{
			name: "remove reaction",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.RemoveReaction(ctx, thread, "1.3", "party_parrot")
			},
			method: "reactions.remove", args: map[string]string{"channel": "C1", "timestamp": "1.3", "name": "party_parrot"},
		},
		{
			name: "ephemeral message",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return sentID(a.PostEphemeral(ctx, thread, "U2", chat.Markdown("only **you**")))
			},
			reply:  map[string]any{"ok": true, "message_ts": "1.4"},
			method: "chat.postEphemeral", args: map[string]string{"channel": "C1", "thread_ts": "1.2", "user": "U2", "markdown_text": "only **you**"},
			want: "1.4",
		},
		{
			name: "cancel a scheduled message",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.CancelScheduledMessage(ctx, &chat.ScheduledMessage{ID: "Q1", ChannelID: "slack:C1"})
			},
			method: "chat.deleteScheduledMessage", args: map[string]string{"channel": "C1", "scheduled_message_id": "Q1"},
		},
		{
			name: "suggested prompts",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.SetSuggestedPrompts(ctx, thread, "Try", []SuggestedPrompt{{Title: "Sum", Message: "Summarise"}})
			},
			method: "assistant.threads.setSuggestedPrompts",
			args:   map[string]string{"channel_id": "C1", "thread_ts": "1.2", "title": "Try", "prompts": `[{"title":"Sum","message":"Summarise"}]`},
		},
		{
			name: "assistant title",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.SetAssistantTitle(ctx, thread, "Plans")
			},
			method: "assistant.threads.setTitle", args: map[string]string{"channel_id": "C1", "thread_ts": "1.2", "title": "Plans"},
		},
		{
			name:   "open a DM",
			call:   func(ctx context.Context, a *Adapter) (string, error) { return a.OpenDM(ctx, "U2") },
			reply:  map[string]any{"ok": true, "channel": map[string]any{"id": "D9"}},
			method: "conversations.open", args: map[string]string{"users": "U2"},
			want: "slack:D9:",
		},
		{
			name: "publish the App Home",
			call: func(ctx context.Context, a *Adapter) (string, error) {
				return "", a.PublishHomeView(ctx, "U2", []Block{{"type": "divider"}})
			},
			method: "views.publish", args: map[string]string{"user_id": "U2", "view": `{"blocks":[{"type":"divider"}],"type":"home"}`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			if tt.reply != nil {
				b.api.respond(tt.method, func(url.Values) any { return tt.reply })
			}
			got, err := tt.call(t.Context(), b.adapter)
			if err != nil || got != tt.want {
				t.Fatalf("returned %q, %v; want %q", got, err, tt.want)
			}
			calls := b.api.callsTo(tt.method)
			if len(calls) != 1 {
				t.Fatalf("%d calls to %s", len(calls), tt.method)
			}
			for k, want := range tt.args {
				if got := calls[0].Args.Get(k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}

			b.api.respond(tt.method, func(url.Values) any { return slackError("not_in_channel") })
			if got, err := tt.call(t.Context(), b.adapter); err == nil || got != "" {
				t.Errorf("Slack refuses: returned %q, %v", got, err)
			}
		})
	}
}

func TestModalIsOpenedAndUpdated(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("views.open", func(url.Values) any { return map[string]any{"ok": true, "view": map[string]any{"id": "V1"}} })
	modal := &card.Modal{CallbackID: "form", Title: "Feedback", PrivateMetadata: "secret note", Children: []card.ModalChild{card.TextInput{ID: "text", Label: "Text"}}}
	id, err := b.adapter.OpenModal(t.Context(), "trigger", modal, "ctx1")
	if err != nil || id != "V1" {
		t.Fatalf("OpenModal = %q, %v", id, err)
	}
	if err := b.adapter.UpdateModal(t.Context(), id, modal); err != nil {
		t.Fatal(err)
	}
	opened, updated := b.api.callsTo("views.open")[0].Args, b.api.callsTo("views.update")[0].Args
	if opened.Get("trigger_id") != "trigger" || updated.Get("view_id") != "V1" {
		t.Errorf("opened with %v, updated with %v", opened, updated)
	}
	for name, args := range map[string]url.Values{"open": opened, "update": updated} {
		var view struct {
			CallbackID string `json:"callback_id"`
			Metadata   string `json:"private_metadata"`
		}
		if err := json.Unmarshal([]byte(args.Get("view")), &view); err != nil {
			t.Fatal(err)
		}
		if view.CallbackID != "form" || !strings.Contains(view.Metadata, "secret note") {
			t.Errorf("%s: view %+v", name, view)
		}
	}
}

// An updated modal still knows where it was opened from.
func TestUpdatedModalKeepsItsThread(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("views.open", func(url.Values) any { return map[string]any{"ok": true, "view": map[string]any{"id": "V1"}} })
	b.chat.OnAction("open", func(ctx context.Context, e *chat.ActionEvent) error {
		id, err := e.OpenModal(&card.Modal{CallbackID: "form", Title: "Loading"})
		if err != nil {
			return err
		}
		return b.adapter.UpdateModal(ctx, id, &card.Modal{CallbackID: "form", Title: "Ready", PrivateMetadata: "note"})
	})
	var got *chat.ModalSubmitEvent
	b.chat.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		got = e
		return chat.ModalResponse{}, nil
	})
	b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"block_actions","user":{"id":"U1"},"team":{"id":"T0"},"trigger_id":"T1","channel":{"id":"C1"},
		"message":{"ts":"1700000000.000200","thread_ts":"1700000000.000100"},"actions":[{"type":"button","action_id":"open"}]}`}}))
	updates := b.api.callsTo("views.update")
	if len(updates) != 1 {
		t.Fatalf("%d calls to views.update", len(updates))
	}
	view := strings.TrimSuffix(updates[0].Args.Get("view"), "}") + `,"id":"V1"}`
	b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"view_submission","user":{"id":"U1"},"team":{"id":"T0"},"view":` + view + `}`}}))
	if got == nil || got.PrivateMetadata != "note" {
		t.Fatalf("submitted %+v", got)
	}
	if got.RelatedThread == nil || got.RelatedThread.ID() != "slack:C1:1700000000.000100" {
		t.Errorf("RelatedThread = %+v", got.RelatedThread)
	}
}

func TestFetchThreadAndChannel(t *testing.T) {
	tests := []struct {
		channel string
		info    map[string]any
		want    chat.ChannelVisibility
		dm      bool
	}{
		{"C1", map[string]any{"name": "general", "num_members": 7, "topic": map[string]any{"value": "News"}}, chat.VisibilityWorkspace, false},
		{"C1", map[string]any{"name": "general", "is_private": true}, chat.VisibilityPrivate, false},
		{"C1", map[string]any{"name": "general", "is_ext_shared": true, "is_private": true}, chat.VisibilityExternal, false},
		{"D1", map[string]any{"is_im": true}, chat.VisibilityPrivate, true},
		{"X1", map[string]any{}, chat.VisibilityUnknown, false},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{})
		b.api.respond("conversations.info", func(url.Values) any { return map[string]any{"ok": true, "channel": tt.info} })
		name, _ := tt.info["name"].(string)
		th, err := b.adapter.FetchThread(t.Context(), "slack:"+tt.channel+":1.2")
		if err != nil {
			t.Fatal(err)
		}
		if th.ChannelID != "slack:"+tt.channel || th.ChannelName != name || th.Visibility != tt.want || th.IsDM != tt.dm {
			t.Errorf("%s %v: thread %+v", tt.channel, tt.info, th)
		}
		ch, err := b.adapter.FetchChannelInfo(t.Context(), "slack:"+tt.channel)
		if err != nil {
			t.Fatal(err)
		}
		members, _ := tt.info["num_members"].(int)
		if ch.Name != name || ch.Visibility != tt.want || ch.IsDM != tt.dm || ch.MemberCount != members {
			t.Errorf("%s %v: channel %+v", tt.channel, tt.info, ch)
		}
	}
}

func TestOAuthInstallsTheApp(t *testing.T) {
	team := map[string]any{"ok": true, "access_token": "xoxb-new", "bot_user_id": "UB", "team": map[string]any{"id": "T1", "name": "Acme"}}
	org := map[string]any{"ok": true, "access_token": "xoxb-org", "bot_user_id": "UB", "is_enterprise_install": true, "enterprise": map[string]any{"id": "E1", "name": "Acme Org"}}
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	for name, tt := range map[string]struct {
		key   string
		reply map[string]any
		want  OAuthResult
	}{
		"workspace":       {"", team, OAuthResult{"T1", Installation{BotToken: "xoxb-new", BotUserID: "UB", TeamName: "Acme"}}},
		"encrypted":       {key, team, OAuthResult{"T1", Installation{BotToken: "xoxb-new", BotUserID: "UB", TeamName: "Acme"}}},
		"enterprise grid": {"", org, OAuthResult{"E1", Installation{BotToken: "xoxb-org", BotUserID: "UB", TeamName: "Acme Org", EnterpriseID: "E1", IsEnterpriseInstall: true}}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			b := newTestBot(t, Config{ClientID: "id", ClientSecret: "shh", EncryptionKey: tt.key})
			b.api.respond("oauth.v2.access", func(url.Values) any { return tt.reply })
			r := httptest.NewRequest(http.MethodGet, "/oauth?code=abc&redirect_uri=https%3A%2F%2Fexample.com%2Foauth", nil)
			got, err := b.adapter.HandleOAuthCallback(ctx, r, "")
			if err != nil || *got != tt.want {
				t.Fatalf("HandleOAuthCallback = %+v, %v; want %+v", got, err, tt.want)
			}
			call := b.api.callsTo("oauth.v2.access")[0]
			if a := call.Args; a.Get("code") != "abc" || a.Get("client_secret") != "shh" || a.Get("redirect_uri") != "https://example.com/oauth" || call.Auth != "" {
				t.Errorf("exchanged %v with authorization %q", a, call.Auth)
			}
			host, err := b.adapter.hostOf()
			if err != nil {
				t.Fatal(err)
			}
			raw, err := host.State().Get(ctx, "slack:installation:"+tt.want.ID)
			if err != nil || strings.Contains(string(raw), tt.want.Installation.BotToken) != (tt.key == "") {
				t.Errorf("stored %s, %v", raw, err)
			}
			if inst, err := b.adapter.Installation(ctx, tt.want.ID, false); err != nil || *inst != tt.want.Installation {
				t.Errorf("Installation = %+v, %v", inst, err)
			}
			if err := b.adapter.DeleteInstallation(ctx, tt.want.ID); err != nil {
				t.Fatal(err)
			}
			if inst, err := b.adapter.Installation(ctx, tt.want.ID, false); err != nil || inst != nil {
				t.Errorf("after DeleteInstallation: %+v, %v", inst, err)
			}
		})
	}
}

// The code cannot be exchanged again, so a token that is not stored is lost.
func TestInstallationSurvivesAFailedStoreCall(t *testing.T) {
	store := failstore.New(1)
	b := newTestBotWith(t, Config{}, func(c *chat.Config) { c.State = store })
	want := Installation{BotToken: "xoxb-new", BotUserID: "UB"}
	if err := b.adapter.SetInstallation(t.Context(), "T1", want); err != nil {
		t.Fatal(err)
	}
	if inst, err := b.adapter.Installation(t.Context(), "T1", false); err != nil || inst == nil || *inst != want || store.Failed() == "" {
		t.Errorf("Installation = %+v, %v after %q failed", inst, err, store.Failed())
	}
}

func TestOAuthFailures(t *testing.T) {
	configured := Config{ClientID: "id", ClientSecret: "shh"}
	for name, tt := range map[string]struct {
		cfg   Config
		query string
		reply any
	}{
		"no client secret": {Config{ClientID: "id"}, "?code=abc", nil},
		"no code":          {configured, "?error=access_denied", nil},
		"code refused":     {configured, "?code=abc", slackError("invalid_code")},
		"no token":         {configured, "?code=abc", map[string]any{"ok": true, "team": map[string]any{"id": "T1"}}},
		"no team":          {configured, "?code=abc", map[string]any{"ok": true, "access_token": "xoxb"}},
	} {
		b := newTestBot(t, tt.cfg)
		b.api.respond("oauth.v2.access", func(url.Values) any { return tt.reply })
		if got, err := b.adapter.HandleOAuthCallback(t.Context(), httptest.NewRequest(http.MethodGet, "/oauth"+tt.query, nil), ""); err == nil {
			t.Errorf("%s: installed %+v", name, got)
		}
	}
}

// An ephemeral message can be changed only through the response URL of an
// interaction with it, which its ID carries.
func TestEphemeralMessageIsChangedThroughItsResponseURL(t *testing.T) {
	hooks := &responseURLs{}
	b := newTestBot(t, Config{HTTPClient: &http.Client{Transport: hooks}})
	b.chat.OnAction("done", func(ctx context.Context, e *chat.ActionEvent) error {
		m, err := e.Thread.Posted(&chat.Message{ID: e.MessageID, ThreadID: e.ThreadID}).Edit(ctx, chat.Markdown("**Done**"))
		if err != nil {
			return err
		}
		return m.Delete(ctx)
	})
	press := `{"type":"block_actions","user":{"id":"U1"},"channel":{"id":"C1"},"team":{"id":"T0"},
		"response_url":"https://hooks.slack.com/actions/T0/1/x",
		"container":{"type":"message","message_ts":"1.5","thread_ts":"1.2","channel_id":"C1","is_ephemeral":true},
		"actions":[{"action_id":"done","type":"button","value":"1"}]}`
	b.mustServe(b.signedForm(url.Values{"payload": {press}}))
	want := []string{
		`https://hooks.slack.com/actions/T0/1/x {"replace_original":true,"text":"*Done*","thread_ts":"1.2"}`,
		`https://hooks.slack.com/actions/T0/1/x {"delete_original":true}`,
	}
	if !slices.Equal(hooks.posts, want) {
		t.Errorf("posted\n%q\nwant\n%q", hooks.posts, want)
	}

	id, ok := encodeEphemeralID("1.5", "https://hooks.slack.com/x", "U1")
	if !ok {
		t.Fatal("no ID for an ephemeral message")
	}
	hooks.status = http.StatusNotFound
	var platformErr *chat.PlatformError
	if err := b.adapter.DeleteMessage(t.Context(), "slack:C1:1.2", id); !errors.As(err, &platformErr) || platformErr.StatusCode != http.StatusNotFound {
		t.Errorf("an expired response URL: %v", err)
	}
	hooks.status, hooks.answer = 0, `{"ok":false,"error":"cant_delete_message"}`
	if err := b.adapter.DeleteMessage(t.Context(), "slack:C1:1.2", id); !errors.As(err, &platformErr) || platformErr.Code != "cant_delete_message" {
		t.Errorf("a refusal with status 200: %v", err)
	}
	for _, hooks.answer = range []string{"ok", `{"ok":true}`, `{}`} {
		if err := b.adapter.DeleteMessage(t.Context(), "slack:C1:1.2", id); err != nil {
			t.Errorf("the answer %s: %v", hooks.answer, err)
		}
	}
}

// A forged message ID must not make the bot post to another host.
func TestResponseURLMustBeSlacks(t *testing.T) {
	hooks := &responseURLs{}
	b := newTestBot(t, Config{HTTPClient: &http.Client{Transport: hooks}})
	for _, u := range []string{
		"https://example.com/x", "http://hooks.slack.com/x", "https://hooks.slack.com:8443/x", "https://a@hooks.slack.com/x",
		"https://hooks.slack.com.example.com/x", "://", "",
	} {
		if _, ok := encodeEphemeralID("1.5", u, "U1"); ok {
			t.Errorf("made an ID with %q", u)
		}
		data, _ := json.Marshal(ephemeralRef{ResponseURL: u, UserID: "U1"})
		id := "ephemeral:1.5:" + base64.StdEncoding.EncodeToString(data)
		if err := b.adapter.DeleteMessage(t.Context(), "slack:C1:1.2", id); err == nil {
			t.Errorf("posted to %q", u)
		}
	}
	for _, id := range []string{"ephemeral:1.5", "ephemeral:1.5:%%%", "ephemeral:1.5:" + base64.StdEncoding.EncodeToString([]byte("nope"))} {
		if _, err := b.adapter.EditMessage(t.Context(), "slack:C1:1.2", id, chat.Text("x")); err == nil {
			t.Errorf("edited %q", id)
		}
	}
	if len(hooks.posts) != 0 {
		t.Errorf("posted %q", hooks.posts)
	}
}

// The bot token goes to Slack's own hosts only.
func TestTokenIsSentToSlacksHostsOnly(t *testing.T) {
	c := New(Config{BotToken: "xoxb-test", APIURL: "https://proxy.example/api/"}).Client()
	for u, want := range map[string]bool{
		"https://files.slack.com/files-pri/T1-F1/a.png": true,
		"https://slack-files-gov.com/x":                 true,
		"https://proxy.example/files/a.png":             true,
		"http://files.slack.com/files-pri/T1-F1/a.png":  false,
		"https://files.slack.com.evil.example/a.png":    false,
		"https://evil.example/files.slack.com":          false,
		"/files-pri/T1-F1/a.png":                        false,
	} {
		if got := c.isAuthURL(u); got != want {
			t.Errorf("isAuthURL(%q) = %t, want %t", u, got, want)
		}
	}
}

func TestOptionsAreLoaded(t *testing.T) {
	option := func(s string) card.Option { return card.Option{Label: s, Value: strings.ToLower(s)} }
	block := func(s string) string {
		return `{"text":{"emoji":true,"text":"` + s + `","type":"plain_text"},"value":"` + strings.ToLower(s) + `"}`
	}
	for name, tt := range map[string]struct {
		groups []chat.OptionGroup
		err    error
		want   string
	}{
		"flat":    {[]chat.OptionGroup{{Options: []card.Option{option("Red"), option("Blue")}}}, nil, `{"options":[` + block("Red") + `,` + block("Blue") + `]}`},
		"grouped": {[]chat.OptionGroup{{Label: "Warm", Options: []card.Option{option("Red")}}}, nil, `{"option_groups":[{"label":{"emoji":true,"text":"Warm","type":"plain_text"},"options":[` + block("Red") + `]}]}`},
		"none":    {nil, nil, `{"options":[]}`},
		"failed":  {nil, errors.New("database is down"), `{"options":[]}`},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			b.chat.OnOptionsLoad("color", func(_ context.Context, e *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
				if e.Query != "r" || e.User.UserID != "U1" {
					t.Errorf("event %+v", e)
				}
				return tt.groups, tt.err
			})
			w := b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"block_suggestion","action_id":"color","value":"r","user":{"id":"U1"},"team":{"id":"T0"}}`}}))
			if got := withoutEmojiFlag(t, w.Body.String()); got != withoutEmojiFlag(t, tt.want) {
				t.Errorf("answered %s, want %s", got, tt.want)
			}
		})
	}
}

func TestDeletedMessage(t *testing.T) {
	for name, tt := range map[string]struct{ event, thread, text string }{
		"reply": {`{"type":"message","subtype":"message_deleted","channel":"C1","channel_type":"channel","deleted_ts":"1.3","event_ts":"1700000000.0",
			"previous_message":{"type":"message","user":"U1","text":"oops","ts":"1.3","thread_ts":"1.2"}}`, "slack:C1:1.2", "oops"},
		"unknown content": {`{"type":"message","subtype":"message_deleted","channel":"C1","deleted_ts":"1.3","event_ts":"1700000000.0"}`, "slack:C1:1.3", ""},
	} {
		b := newTestBot(t, Config{})
		var got []*chat.MessageDeletedEvent
		b.chat.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error { got = append(got, e); return nil })
		b.mustServe(b.signedJSON(eventJSON("Ev1", tt.event)))
		if len(got) != 1 {
			t.Fatalf("%s: %d events", name, len(got))
		}
		e := got[0]
		if e.MessageID != "1.3" || e.ThreadID != tt.thread || e.ChannelID != "slack:C1" || e.DeletedAt.Unix() != 1700000000 {
			t.Errorf("%s: event %+v", name, e)
		}
		if (e.PreviousMessage == nil) != (tt.text == "") || e.PreviousMessage != nil && e.PreviousMessage.Text != tt.text {
			t.Errorf("%s: previous message %+v", name, e.PreviousMessage)
		}
	}
}

func TestAttachmentKinds(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		for _, att := range m.Attachments {
			got = append(got, string(att.Type)+" "+att.Name)
		}
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"app_mention","user":"U1","channel":"C1","ts":"1.1","text":"<@UBOT> look","files":[
		{"name":"a.png","mimetype":"image/png"},{"name":"b.mp4","mimetype":"video/mp4"},{"name":"c.mp3","mimetype":"audio/mpeg"},{"name":"d.pdf","mimetype":"application/pdf"}]}`)))
	if want := []string{"image a.png", "video b.mp4", "audio c.mp3", "file d.pdf"}; !slices.Equal(got, want) {
		t.Errorf("attachments %q, want %q", got, want)
	}
}

// A file Slack refuses is an error, not an empty file.
func TestFileThatCannotBeFetched(t *testing.T) {
	b := newTestBot(t, Config{})
	files := httptest.NewServer(http.NotFoundHandler())
	att := b.adapter.RehydrateAttachment(chat.Attachment{URL: files.URL + "/a.png"})
	_, err := att.Fetch(t.Context())
	if platform, ok := errors.AsType[*chat.PlatformError](err); !ok || platform.StatusCode != http.StatusNotFound {
		t.Errorf("missing file: err = %v, want a PlatformError with status 404", err)
	}
	files.Close()
	if _, err := att.Fetch(t.Context()); err == nil {
		t.Error("no error from a host that is down")
	}
	if att := b.adapter.RehydrateAttachment(chat.Attachment{Name: "a.png"}); att.Fetch != nil {
		t.Error("an attachment without an address has a Fetch")
	}
}

func TestReactionWhoseThreadIsUnknown(t *testing.T) {
	for name, tt := range map[string]struct {
		replies any
		want    string
	}{
		"a reply":       {map[string]any{"ok": true, "messages": []any{map[string]any{"thread_ts": "1.1"}}}, "slack:C1:1.1"},
		"lookup failed": {slackError("missing_scope"), "slack:C1:1.3"},
	} {
		b := newTestBot(t, Config{})
		b.api.respond("conversations.replies", func(url.Values) any { return tt.replies })
		b.api.respond("users.info", func(url.Values) any {
			return map[string]any{"ok": true, "user": map[string]any{"name": "ci", "is_bot": true}}
		})
		var got *chat.ReactionEvent
		b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { got = e; return nil })
		b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"reaction_added","user":"U5","reaction":"+1","item":{"type":"message","channel":"C1","ts":"1.3"}}`)))
		if got == nil || got.ThreadID != tt.want || got.MessageID != "1.3" || got.User.IsBot != chat.Bot {
			t.Errorf("%s: event %+v, want thread %s", name, got, tt.want)
		}
	}
}

func TestReactionByUserWithoutProfile(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("users.info", func(url.Values) any { return slackError("internal_error") })
	var got *chat.ReactionEvent
	b.chat.OnReaction("", func(_ context.Context, e *chat.ReactionEvent) error { got = e; return nil })
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"reaction_added","user":"U5","reaction":"+1","item":{"type":"message","channel":"C1","ts":"1.3"}}`)))
	if got == nil || got.User.UserID != "U5" || got.User.IsBot != chat.BotUnknown {
		t.Errorf("event %+v, want one from U5, who may be a bot", got)
	}
}

func TestInitializeIdentifiesTheBot(t *testing.T) {
	api := newFakeSlack(t)
	a := New(Config{BotToken: "xoxb-test", SigningSecret: testSigningSecret, APIURL: api.srv.URL + "/api/"})
	api.respond("auth.test", func(url.Values) any {
		return map[string]any{"ok": true, "user_id": "UBOT", "bot_id": "B1", "user": "helper"}
	})
	if err := a.Initialize(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if a.BotUserID() != "UBOT" || a.UserName() != "helper" {
		t.Errorf("bot is %q, named %q", a.BotUserID(), a.UserName())
	}
	api.respond("auth.test", func(url.Values) any { return slackError("invalid_auth") })
	for name, a := range map[string]*Adapter{
		"no secret": New(Config{BotToken: "xoxb-test"}),
		"bad key":   New(Config{SigningSecret: "s", EncryptionKey: "short"}),
		"bad token": New(Config{BotToken: "xoxb-bad", SigningSecret: "s", APIURL: api.srv.URL + "/api/"}),
	} {
		if err := a.Initialize(t.Context(), nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestAssistantThreadEvents(t *testing.T) {
	b := newTestBot(t, Config{})
	got := map[string]AssistantContext{}
	chat.On(b.chat, func(_ context.Context, e *AssistantThreadStartedEvent) error {
		got["started "+e.ThreadID+" "+e.UserID] = e.Context
		return nil
	})
	chat.On(b.chat, func(_ context.Context, e *AssistantContextChangedEvent) error {
		got["changed "+e.ThreadID+" "+e.UserID] = e.Context
		return nil
	})
	for i, kind := range []string{"assistant_thread_started", "assistant_thread_context_changed"} {
		b.mustServe(b.signedJSON(eventJSON("Ev"+string(rune('1'+i)), `{"type":"`+kind+`","assistant_thread":{"user_id":"U1","channel_id":"D1","thread_ts":"1.2","context":{"channel_id":"C7","team_id":"T0"}}}`)))
	}
	want := AssistantContext{ChannelID: "C7", TeamID: "T0"}
	if !maps.Equal(got, map[string]AssistantContext{"started slack:D1:1.2 U1": want, "changed slack:D1:1.2 U1": want}) {
		t.Errorf("events %+v", got)
	}
}

func sentID(m *chat.SentMessage, err error) (string, error) {
	if m == nil {
		return "", err
	}
	return m.ID, err
}

// withoutEmojiFlag drops the "emoji" flag of Slack's text objects from a
// JSON document.
func withoutEmojiFlag(t *testing.T, doc string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(doc), &v); err != nil {
		t.Fatalf("%s: %v", doc, err)
	}
	var drop func(v any)
	drop = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			delete(v, "emoji")
			for _, child := range v {
				drop(child)
			}
		case []any:
			for _, child := range v {
				drop(child)
			}
		}
	}
	drop(v)
	return mustJSONString(t, v)
}

// responseURLs is a transport that records what is posted to
// hooks.slack.com and sends the rest on.
type responseURLs struct {
	posts  []string
	status int // of the answers; 200 when zero
	answer string
}

func (h *responseURLs) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() == "127.0.0.1" {
		return http.DefaultTransport.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	h.posts = append(h.posts, r.URL.String()+" "+string(body))
	w := httptest.NewRecorder()
	if h.status != 0 {
		w.WriteHeader(h.status)
	}
	_, _ = w.WriteString(h.answer)
	return w.Result(), nil
}
