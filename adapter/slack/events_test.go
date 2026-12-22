package slack

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/state/memory"
)

func TestMessageChangedIsAnEditOnlyWhenTheMessageDiffers(t *testing.T) {
	tests := []struct {
		name  string
		event string
		want  bool
	}{
		{"new text", `"message":{"user":"U1","ts":"1.1","text":"b","edited":{"ts":"2.0"}},"previous_message":{"user":"U1","ts":"1.1","text":"a"}`, true},
		{"an app's new blocks under the same text", `"message":{"bot_id":"B2","ts":"1.1","text":"Build","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"Passed"}}]},"previous_message":{"bot_id":"B2","ts":"1.1","text":"Build","blocks":[{"type":"section","text":{"type":"mrkdwn","text":"Running"}}]}`, true},
		{"an app's new attachment under the same text", `"message":{"bot_id":"B2","ts":"1.1","text":"Build","attachments":[{"text":"Passed"}]},"previous_message":{"bot_id":"B2","ts":"1.1","text":"Build","attachments":[{"text":"Running"}]}`, true},
		{"edited again with the same text", `"message":{"user":"U1","ts":"1.1","text":"a","edited":{"ts":"3.0"}},"previous_message":{"user":"U1","ts":"1.1","text":"a","edited":{"ts":"2.0"}}`, true},
		{"hidden edit", `"hidden":true,"message":{"user":"U1","ts":"1.1","text":"b"},"previous_message":{"user":"U1","ts":"1.1","text":"a"}`, true},
		{"no previous message", `"message":{"user":"U1","ts":"1.1","text":"b"}`, true},
		{"link unfurl", `"hidden":true,"message":{"user":"U1","ts":"1.1","text":"a","attachments":[{"from_url":"https://x.com"}]},"previous_message":{"user":"U1","ts":"1.1","text":"a"}`, false},
		{"forwarded message added", `"hidden":true,"message":{"user":"U1","ts":"1.1","text":"a","attachments":[{"is_share":true,"text":"x"}]},"previous_message":{"user":"U1","ts":"1.1","text":"a"}`, false},
		{"language detected", `"message":{"user":"U1","ts":"1.1","text":"a","language":{"locale":"de"}},"previous_message":{"user":"U1","ts":"1.1","text":"a"}`, false},
		{"hidden without a previous message", `"hidden":true,"message":{"user":"U1","ts":"1.1","text":"a","reply_count":1}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			edits := 0
			b.chat.OnMessageUpdated(func(context.Context, *chat.Thread, *chat.Message, *chat.Message) error {
				edits++
				return nil
			})
			b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"message","subtype":"message_changed","channel":"C1","ts":"4.0",`+tt.event+`}`)))
			if got := edits > 0; got != tt.want {
				t.Errorf("delivered as an edit: %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEditCarriesThePreviousMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	var previous *chat.Message
	b.chat.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, _, p *chat.Message) error {
		previous = p
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"message","subtype":"message_changed","channel":"C1","ts":"4.0",
		"message":{"user":"U1","ts":"1.1","text":"new"},"previous_message":{"user":"U1","ts":"1.1","text":"ask <@U2>","client_msg_id":"x"}}`)))
	if previous == nil {
		t.Fatal("no previous message")
	}
	if previous.Text != "ask @alice" || previous.Author.UserName != "alice" {
		t.Errorf("previous = %q by %q, want names in place of IDs", previous.Text, previous.Author.UserName)
	}
	if raw, _ := previous.Raw.(json.RawMessage); !strings.Contains(string(raw), "client_msg_id") {
		t.Errorf("previous Raw = %s, want Slack's message", raw)
	}
}

func TestEventsTheAdapterDoesNotHandleAreAcknowledged(t *testing.T) {
	b := newTestBot(t, Config{})
	for i, event := range []string{
		`{"type":"team_join","user":{"id":"U1"}}`,
		`{"type":"channel_created","channel":{"id":"C1","name":"x"}}`,
		`{"type":"channel_rename","channel":{"id":"C1","name":"y"}}`,
		`{"type":"tokens_revoked","tokens":{"bot":["U1"]}}`,
	} {
		if w := b.serve(b.signedJSON(eventJSON("Ev"+string(rune('a'+i)), event))); w.Code != http.StatusOK {
			t.Errorf("status %d for %s", w.Code, event)
		}
	}
}

func TestNoticesAreNotMessages(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnDirectMessage(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		t.Errorf("a handler got %q", m.Text)
		return nil
	})
	for _, subtype := range []string{"pinned_item", "unpinned_item", "reminder_add", "channel_convert_to_private", "channel_convert_to_public", "channel_posting_permissions"} {
		b.mustServe(b.signedJSON(eventJSON("Ev-"+subtype, `{"type":"message","subtype":"`+subtype+`","channel":"D1","channel_type":"im","user":"U1","text":"<@U1> `+subtype+`","ts":"1700000000.000100"}`)))
	}
}

func TestUserChangeRefreshesTheProfile(t *testing.T) {
	b := newTestBot(t, Config{})
	if _, err := b.adapter.FetchUser(t.Context(), "U1"); err != nil {
		t.Fatal(err)
	}
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"user_change","user":{"id":"U1","name":"bob"}}`)))
	if _, err := b.adapter.FetchUser(t.Context(), "U1"); err != nil {
		t.Fatal(err)
	}
	if n := len(b.api.callsTo("users.info")); n != 2 {
		t.Errorf("users.info called %d times, want again after the change", n)
	}
}

func TestAppUninstalledNeedsNoInstallation(t *testing.T) {
	tests := []struct {
		name, body, id, tenant string
	}{
		{"workspace", `{"type":"event_callback","team_id":"T9","event_id":"Ev1","event":{"type":"app_uninstalled"}}`, "T9", ""},
		{"organisation", `{"type":"event_callback","team_id":"T9","enterprise_id":"E1","event_id":"Ev1","event":{"type":"app_uninstalled"},
			"authorizations":[{"enterprise_id":"E1","is_enterprise_install":true}]}`, "E1", "E1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newMultiWorkspaceBot(t, installations{})
			var got *chat.InstallationEvent
			chat.On(b.chat, func(_ context.Context, e *chat.InstallationEvent) error {
				got = e
				return nil
			})
			b.mustServe(b.signedJSON(tt.body))
			if got == nil {
				t.Fatal("no InstallationEvent")
			}
			if got.Action != chat.Uninstalled || got.ID != "Ev1" || got.ConversationID != tt.id || got.TenantID != tt.tenant {
				t.Errorf("event = %+v", got)
			}
		})
	}
}

func TestMemberJoinedChannel(t *testing.T) {
	b := newTestBot(t, Config{})
	var got *chat.MemberJoinedChannelEvent
	chat.On(b.chat, func(_ context.Context, e *chat.MemberJoinedChannelEvent) error {
		got = e
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"member_joined_channel","user":"UBOT","channel":"C1","channel_type":"C","inviter":"U1"}`)))
	if got == nil || got.ChannelID != "slack:C1" || got.UserID != "UBOT" || got.InviterID != "U1" {
		t.Errorf("event = %+v", got)
	}
}

func TestAppContextChanged(t *testing.T) {
	b := newTestBot(t, Config{AgentView: true})
	var got *AppContextChangedEvent
	chat.On(b.chat, func(_ context.Context, e *AppContextChangedEvent) error {
		got = e
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"app_context_changed","user":"U1","channel":"D1","context":{"entities":[
		{"type":"slack#/types/channel_id","value":"C1","team_id":"T0"},
		{"type":"slack#/types/canvas_id","value":"F1"},
		{"type":"slack#/types/list_id","value":"F2"},
		{"type":"slack#/types/message_context","value":{"message_ts":"1.1","channel_id":"C2"}},
		{"type":"slack#/types/message_context","value":null},
		{"type":"slack#/types/new","value":7}]}}`)))
	if got == nil {
		t.Fatal("no AppContextChangedEvent")
	}
	want := []AppContextEntity{
		{Kind: "channel", ChannelID: "C1", TeamID: "T0"},
		{Kind: "canvas", CanvasID: "F1"},
		{Kind: "list", ListID: "F2"},
		{Kind: "message", MessageTS: "1.1", ChannelID: "C2"},
		{Kind: "unknown", Type: "slack#/types/message_context", Value: json.RawMessage("null")},
		{Kind: "unknown", Type: "slack#/types/new", Value: json.RawMessage("7")},
	}
	if !reflect.DeepEqual(got.Entities, want) {
		t.Errorf("entities = %+v\nwant %+v", got.Entities, want)
	}
}

func TestAppHomeOpened(t *testing.T) {
	tests := []struct {
		tab       string
		agentView bool
		want      int
	}{
		{"home", false, 1},
		{"messages", false, 0},
		{"messages", true, 1},
	}
	for _, tt := range tests {
		b := newTestBot(t, Config{AgentView: tt.agentView})
		opened := 0
		chat.On(b.chat, func(context.Context, *AppHomeOpenedEvent) error {
			opened++
			return nil
		})
		b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"app_home_opened","user":"U1","channel":"D1","tab":"`+tt.tab+`"}`)))
		if opened != tt.want {
			t.Errorf("tab %s, agent view %v: %d events, want %d", tt.tab, tt.agentView, opened, tt.want)
		}
	}
}

func TestForwardedFilesAreAttachments(t *testing.T) {
	ev := parseEvent(t, `{"text":"look","ts":"1.1","files":[{"id":"F1","name":"own.png"}],"attachments":[
		{"is_share":true,"text":"x","files":[{"id":"F1","name":"own.png"},{"id":"F2","name":"plan.pdf","mimetype":"application/pdf","url_private":"https://files.slack.com/F2"}]},
		{"is_msg_unfurl":true,"files":[{"id":"F3","name":"linked.png"}]}]}`)
	m := New(Config{}).messageFromEvent(t.Context(), ev, "slack:C1:1.1", nil, func(s string) string { return s })
	var names []string
	for _, a := range m.Attachments {
		names = append(names, a.Name)
	}
	if want := []string{"own.png", "plan.pdf"}; !slices.Equal(names, want) || m.Attachments[1].Fetch == nil {
		t.Errorf("attachments = %q, want %q", names, want)
	}
}

func TestAppIsNamedByItsProfile(t *testing.T) {
	ev := parseEvent(t, `{"text":"hi","ts":"1.1","bot_id":"B2","bot_profile":{"id":"B2","name":"Jira"}}`)
	m := New(Config{}).messageFromEvent(t.Context(), ev, "slack:C1:1.1", nil, func(s string) string { return s })
	if m.Author.UserName != "Jira" || m.Author.FullName != "Jira" {
		t.Errorf("author = %+v, want Jira", m.Author)
	}
}

func TestAttachmentsAreFetchedAgainAfterSerialisation(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"T1": {BotToken: "xoxb-t1"}, "E1": {BotToken: "xoxb-e1"}})
	fileURL := b.api.srv.URL + "/api/files/F1"
	tests := []struct {
		name string
		meta map[string]string
	}{
		{"workspace", map[string]string{"url": fileURL, "teamId": "T1"}},
		{"organisation", map[string]string{"url": fileURL, "teamId": "T7", "enterpriseId": "E1", "isEnterpriseInstall": "true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			att := b.adapter.RehydrateAttachment(chat.Attachment{FetchMetadata: tt.meta})
			if att.Fetch == nil {
				t.Fatal("no Fetch")
			}
			r, err := att.Fetch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if data, _ := io.ReadAll(r); len(data) == 0 {
				t.Error("no data")
			}
		})
	}
	att := b.adapter.RehydrateAttachment(chat.Attachment{FetchMetadata: map[string]string{"url": fileURL, "teamId": "T9"}})
	if _, err := att.Fetch(t.Context()); err == nil {
		t.Error("fetched a file of a workspace without an installation")
	}
}

func TestOrgWideAttachmentsNameTheirInstallation(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"E1": {BotToken: "xoxb-e1", BotUserID: "UBOT"}})
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	b.mustServe(b.signedJSON(`{"type":"event_callback","team_id":"T1","enterprise_id":"E1","is_enterprise_install":true,"event_id":"Ev1",
		"event":{"type":"app_mention","user":"U1","channel":"C1","ts":"1.1","text":"<@UBOT> see","files":[{"id":"F1","url_private":"https://files.slack.com/F1"}]}}`))
	if got == nil || len(got.Attachments) != 1 {
		t.Fatalf("message = %+v", got)
	}
	want := map[string]string{"url": "https://files.slack.com/F1", "teamId": "T1", "enterpriseId": "E1", "isEnterpriseInstall": "true"}
	if meta := got.Attachments[0].FetchMetadata; !reflect.DeepEqual(meta, want) {
		t.Errorf("FetchMetadata = %v, want %v", meta, want)
	}
}

func TestModalFromAnotherWorkspaceUsesTheInstalledOne(t *testing.T) {
	tests := []struct {
		name, installed, want string
	}{
		{"installed workspace", "T1", "T1"},
		{"not installed there", "T8", "T2"},
		{"not a workspace", "E1", "T2"},
		{"absent", "", "T2"},
	}
	for _, typ := range []string{"view_submission", "view_closed"} {
		for _, tt := range tests {
			t.Run(typ+"/"+tt.name, func(t *testing.T) {
				b := newMultiWorkspaceBot(t, installations{"T1": {BotToken: "xoxb-t1"}, "T2": {BotToken: "xoxb-t2"}, "E1": {BotToken: "xoxb-e1"}})
				var team string
				b.chat.OnModalSubmit("form", func(ctx context.Context, _ *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
					team, _ = TeamFrom(ctx)
					return chat.ModalResponse{}, nil
				})
				b.chat.OnModalClose("form", func(ctx context.Context, _ *chat.ModalCloseEvent) error {
					team, _ = TeamFrom(ctx)
					return nil
				})
				b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"` + typ + `","user":{"id":"U1"},"team":{"id":"T2"},
					"view":{"id":"V1","callback_id":"form","app_installed_team_id":"` + tt.installed + `"}}`}}))
				if team != tt.want {
					t.Errorf("handled for workspace %q, want %q", team, tt.want)
				}
			})
		}
	}
}

func TestSSLCheckIsAnswered(t *testing.T) {
	b := newTestBot(t, Config{})
	b.mustServe(b.signedForm(url.Values{"ssl_check": {"1"}, "token": {"x"}}))
}

func TestSignInPageIsNotAFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, strings.Replace("http://"+r.Host, "127.0.0.1", "localhost", 1)+"/login", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<html></html>")
	}))
	defer srv.Close()
	b := newTestBot(t, Config{})
	tests := []struct {
		name, path, mimeType string
		ok                   bool
	}{
		{"instead of an image", "/page", "image/png", false},
		{"an HTML file", "/page", "text/html", true},
		{"instead of an HTML file", "/moved", "text/html", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			att := b.adapter.RehydrateAttachment(chat.Attachment{URL: srv.URL + tt.path, MIMEType: tt.mimeType})
			r, err := att.Fetch(t.Context())
			if (err == nil) != tt.ok {
				t.Errorf("Fetch: err = %v, want ok %v", err, tt.ok)
			}
			if err == nil {
				r.Close()
			}
		})
	}
}

func TestSharedChannelFilesBelongToTheAppsWorkspace(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"T0": {BotToken: "xoxb-t0", BotUserID: "UBOT"}})
	var got *chat.Message
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		got = m
		return nil
	})
	b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"app_mention","user":"U9","team":"T9","channel":"C1","ts":"1.1",
		"text":"<@UBOT> see","files":[{"id":"F1","url_private":"https://files.slack.com/F1"}]}`)))
	if got == nil || len(got.Attachments) != 1 {
		t.Fatalf("message = %+v", got)
	}
	if team := got.Attachments[0].FetchMetadata["teamId"]; team != "T0" {
		t.Errorf("teamId = %q, want the app's T0", team)
	}
}

func TestCallsNameTheEventsWorkspace(t *testing.T) {
	b := newMultiWorkspaceBot(t, installations{"E1": {BotToken: "xoxb-e1", BotUserID: "UBOT"}})
	b.chat.OnMention(func(ctx context.Context, th *chat.Thread, _ *chat.Message) error {
		if _, err := th.Post(ctx, chat.Text("here")); err != nil {
			return err
		}
		_, err := b.adapter.PostMessage(ctx, "slack:C2:", chat.Text("elsewhere"))
		return err
	})
	b.mustServe(b.signedJSON(`{"type":"event_callback","team_id":"T1","enterprise_id":"E1","is_enterprise_install":true,"context_team_id":"T5","event_id":"Ev1",
		"event":{"type":"app_mention","user":"U1","channel":"C1","ts":"1.1","text":"<@UBOT> hi"}}`))
	posts := b.api.callsTo("chat.postMessage")
	if len(posts) != 2 {
		t.Fatalf("%d posts, want 2", len(posts))
	}
	for i, want := range []string{"T5", ""} {
		if got := posts[i].Args.Get("client_context_team_id"); got != want {
			t.Errorf("post %d: client_context_team_id = %q, want %q", i, got, want)
		}
		if got := posts[i].Args.Get("team_id"); got != "T1" {
			t.Errorf("post %d: team_id = %q, want T1", i, got)
		}
	}
}

func TestReactionIsDeliveredOnce(t *testing.T) {
	b := newTestBot(t, Config{})
	n := 0
	b.chat.OnReaction("", func(context.Context, *chat.ReactionEvent) error { n++; return nil })
	// Without a retry number, as when a proxy repeats the request.
	for range 2 {
		b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"reaction_added","user":"U1","reaction":"wave","item":{"type":"message","channel":"C1","ts":"1.1"}}`)))
	}
	if n != 1 {
		t.Errorf("handled %d times, want once", n)
	}
}

func TestMentionByAnotherIDIsDeliveredOnce(t *testing.T) {
	event := func(typ string) string {
		return eventJSON("Ev-"+typ, `{"type":"`+typ+`","user":"U1","channel":"C1","ts":"1.1","text":"<@WBOT> hi"}`)
	}
	for _, order := range [][]string{{"message", "app_mention"}, {"app_mention", "message"}, {"app_mention", "app_mention"}} {
		b := newTestBot(t, Config{})
		mentions := 0
		b.chat.OnMention(func(context.Context, *chat.Thread, *chat.Message) error {
			mentions++
			return nil
		})
		for _, typ := range order {
			b.mustServe(b.signedJSON(event(typ)))
		}
		if mentions != 1 {
			t.Errorf("%v: %d mentions, want 1", order, mentions)
		}
	}
}

// Once an app_mention has told whose ID it is, a message event with it is a
// mention too, so that it does not go to the handlers for ordinary messages.
func TestMentionByAKnownOtherIDHasOneTurn(t *testing.T) {
	for _, order := range [][]string{{"message", "app_mention"}, {"app_mention", "message"}} {
		b := newTestBot(t, Config{})
		b.api.respond("users.info", func(args url.Values) any {
			return map[string]any{"ok": true, "user": map[string]any{"name": "x", "is_bot": args.Get("user") == "WBOT"}}
		})
		var turns []string
		b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			turns = append(turns, "mention "+m.ID)
			return nil
		})
		b.chat.OnMessage(regexp.MustCompile("status"), func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
			turns = append(turns, "message "+m.ID)
			return nil
		})
		send := func(typ, ts, text string) {
			b.mustServe(b.signedJSON(eventJSON("Ev-"+typ+ts, `{"type":"`+typ+`","user":"U1","channel":"C1","ts":"`+ts+`","text":"`+text+`"}`)))
		}
		send("app_mention", "1.1", "<@WBOT> hi")
		for _, typ := range order {
			send(typ, "2.1", "<@WBOT> status")
		}
		// Somebody else's ID beside the bot's is not taken for the bot's.
		send("app_mention", "3.1", "<@WBOT> ask <@U2>")
		send("message", "4.1", "<@U2> status")
		if want := []string{"mention 1.1", "mention 2.1", "mention 3.1", "message 4.1"}; !slices.Equal(turns, want) {
			t.Errorf("%v: turns %v, want %v", order, turns, want)
		}
	}
}

func TestEditsAndDeletionsKeepTheThreadOfTheMessage(t *testing.T) {
	const message = `"type":"message","user":"U1","ts":"1.1"`
	tests := []struct {
		name       string
		agentView  bool
		subscribed bool
		want       string
	}{
		{"direct message", false, false, "slack:D1:"},
		{"agent session", true, false, "slack:D1:1.1"},
		{"subscribed conversation", true, true, "slack:D1:"},
	}
	for _, tt := range tests {
		// Slack names the message as its own thread once it has replies.
		for _, thread := range []string{"", `,"thread_ts":"1.1"`} {
			b := newTestBot(t, Config{AgentView: tt.agentView})
			if tt.subscribed {
				if err := b.adapter.host.State().Subscribe(t.Context(), "slack:D1:"); err != nil {
					t.Fatal(err)
				}
			}
			var edited, deleted string
			b.chat.OnMessageUpdated(func(_ context.Context, th *chat.Thread, _, _ *chat.Message) error {
				edited = th.ID()
				return nil
			})
			b.chat.OnMessageDeleted(func(_ context.Context, e *chat.MessageDeletedEvent) error {
				deleted = e.ThreadID
				return nil
			})
			b.mustServe(b.signedJSON(eventJSON("Ev1", `{"type":"message","subtype":"message_changed","channel":"D1","channel_type":"im","ts":"2.1",
				"message":{`+message+thread+`,"text":"b"},"previous_message":{`+message+thread+`,"text":"a"}}`)))
			b.mustServe(b.signedJSON(eventJSON("Ev2", `{"type":"message","subtype":"message_deleted","channel":"D1","channel_type":"im","ts":"3.1",
				"deleted_ts":"1.1","previous_message":{`+message+thread+`,"text":"b"}}`)))
			if edited != tt.want || deleted != tt.want {
				t.Errorf("%s%s: edited in %q, deleted in %q, want %q", tt.name, thread, edited, deleted, tt.want)
			}
		}
	}
}

func TestNameWithAngleBracketsIsRead(t *testing.T) {
	b := newTestBot(t, Config{})
	b.api.respond("users.info", func(url.Values) any {
		return map[string]any{"ok": true, "user": map[string]any{"profile": map[string]any{"display_name": "Tom <3"}}}
	})
	var text string
	b.chat.OnMention(func(_ context.Context, _ *chat.Thread, m *chat.Message) error {
		text = m.Text
		return nil
	})
	b.mustServe(b.signedJSON(mentionEvent("Ev1", "<@UBOT> ask <@U2>")))
	if !strings.HasSuffix(text, "ask @Tom <3") {
		t.Errorf("text = %q", text)
	}
}

// eventJSON wraps an event in an Events API request from workspace T0.
func eventJSON(eventID, event string) string {
	return `{"type":"event_callback","team_id":"T0","event_id":"` + eventID + `","event":` + event + `}`
}

// newMultiWorkspaceBot is newTestBot for an app that finds its token in
// store.
func newMultiWorkspaceBot(t *testing.T, store InstallationStore) *testBot {
	t.Helper()
	api := newFakeSlack(t)
	a := New(Config{SigningSecret: testSigningSecret, APIURL: api.srv.URL + "/api/", Installations: store})
	c, err := chat.New(t.Context(), chat.Config{
		UserName: "bot",
		Adapters: []chat.Adapter{a},
		State:    memory.New(),
		Go:       func(task func()) { task() },
		Logger:   slog.New(slog.DiscardHandler),
		OnError:  func(_ context.Context, err error) { t.Errorf("chat error: %v", err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
	return &testBot{t: t, chat: c, adapter: a, api: api}
}
