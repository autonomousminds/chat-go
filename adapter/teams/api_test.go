package teams

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

func TestCallsToTeams(t *testing.T) {
	const chatID = "19:chat@thread.v2"
	tests := []struct {
		name   string
		call   func(ctx context.Context, a *Adapter, threadID string) error
		method string
		path   string
	}{
		{
			name: "delete",
			call: func(ctx context.Context, a *Adapter, threadID string) error {
				return a.DeleteMessage(ctx, threadID, "7")
			},
			method: http.MethodDelete, path: "/v3/conversations/" + chatID + "/activities/7",
		},
		{
			name: "add reaction",
			call: func(ctx context.Context, a *Adapter, threadID string) error {
				return a.AddReaction(ctx, threadID, "7", chat.EmojiThumbsUp)
			},
			method: http.MethodPut, path: "/v3/conversations/" + chatID + "/activities/7/reactions/like",
		},
		{
			name: "remove reaction",
			call: func(ctx context.Context, a *Adapter, threadID string) error {
				return a.RemoveReaction(ctx, threadID, "7", chat.EmojiHeart)
			},
			method: http.MethodDelete, path: "/v3/conversations/" + chatID + "/activities/7/reactions/heart",
		},
		{
			name: "edit",
			call: func(ctx context.Context, a *Adapter, threadID string) error {
				_, err := a.EditMessage(ctx, threadID, "7", chat.Text("new"))
				return err
			},
			method: http.MethodPut, path: "/v3/conversations/" + chatID + "/activities/7",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			threadID := ThreadID{ConversationID: chatID, ServiceURL: b.api.srv.URL, ConversationType: GroupChat}.String()
			if err := tt.call(t.Context(), b.adapter, threadID); err != nil {
				t.Fatal(err)
			}
			if calls := b.api.callsTo(tt.method, tt.path); len(calls) != 1 || calls[0].Auth != "Bearer bot-token" {
				t.Errorf("calls = %+v", b.api.all())
			}
			if err := tt.call(t.Context(), b.adapter, "slack:C1:1"); err == nil {
				t.Error("a Slack thread ID was accepted")
			}
			b.api.fail = func(w http.ResponseWriter, _ connectorCall) bool {
				http.Error(w, `{"error":{"code":"Forbidden","message":"not in the roster"}}`, http.StatusForbidden)
				return true
			}
			if perr, ok := errors.AsType[*chat.PlatformError](tt.call(t.Context(), b.adapter, threadID)); !ok || perr.StatusCode != http.StatusForbidden {
				t.Errorf("a refused call returned %v", perr)
			}
		})
	}
}

// A post to a channel starts a thread, which the returned thread ID names.
func TestReactionsUseTeamsNames(t *testing.T) {
	a := New(Config{})
	for e, want := range map[chat.Emoji]string{
		chat.EmojiThumbsDown:  "no",
		chat.EmojiPray:        "praying",
		chat.EmojiRaisedHands: "handsinair",
		chat.EmojiHundred:     "1f4af_hundredpointssymbol",
		chat.EmojiLightbulb:   "idea",
		chat.EmojiHeart:       "heart",
		chat.EmojiWarning:     "26a0_warningsign",
		chat.EmojiWorried:     "worry",
		chat.EmojiMemo:        "1f4dd_memo",
		chat.EmojiFire:        "fire",
		"✅":                   "2705_whiteheavycheckmark",
		"white_check_mark":    "2705_whiteheavycheckmark",
		":+1:":                "like",
		"❤":                   "heart",
		"1f525_fire":          "1f525_fire",
	} {
		if got := a.reactionType(e); got != want {
			t.Errorf("%s is sent as %q, want %q", e, got, want)
		}
	}
}

func TestPostChannelMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	for _, tt := range []struct{ conversation, kind, thread string }{
		{"19:general@thread.tacv2;messageid=5", Channel, "19:general@thread.tacv2;messageid=act-1"},
		{"19:chat@thread.v2", GroupChat, "19:chat@thread.v2"},
	} {
		id := ThreadID{ConversationID: tt.conversation, ServiceURL: b.api.srv.URL, ConversationType: tt.kind}.String()
		sent, err := b.adapter.PostChannelMessage(t.Context(), id, chat.Text("hello"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeThreadID(sent.ThreadID)
		if err != nil || got.ConversationID != tt.thread {
			t.Errorf("posting to %s made thread %+v, %v; want %s", tt.conversation, got, err, tt.thread)
		}
		path := "/v3/conversations/" + baseConversationID(tt.conversation) + "/activities"
		if len(b.api.callsTo(http.MethodPost, path)) != 1 {
			t.Errorf("no post to %s: %+v", path, b.api.all())
		}
	}
}

func TestBotIsAddedToAChannel(t *testing.T) {
	b := newTestBot(t, Config{})
	var joined []*chat.MemberJoinedChannelEvent
	chat.On(b.chat, func(_ context.Context, e *chat.MemberJoinedChannelEvent) error {
		joined = append(joined, e)
		return nil
	})
	update := func(conversationType, member string) map[string]any {
		act := messageActivity("")
		act["type"] = "conversationUpdate"
		act["conversation"] = map[string]any{"id": "19:general@thread.tacv2", "conversationType": conversationType}
		act["membersAdded"] = []any{map[string]any{"id": member}}
		return b.activity(act)
	}
	b.mustServe(update(Channel, "29:bob"))
	b.mustServe(update(Personal, "28:"+testAppID))
	if len(joined) != 0 {
		t.Errorf("someone else joining, or a personal chat, gave %+v", joined)
	}
	b.mustServe(update(Channel, "28:"+testAppID))
	if len(joined) != 1 || joined[0].InviterID != "29:alice" || joined[0].UserID != b.adapter.BotUserID() {
		t.Fatalf("events = %+v", joined)
	}
	if got, err := DecodeThreadID(joined[0].ChannelID); err != nil || got.ConversationID != "19:general@thread.tacv2" {
		t.Errorf("channel = %+v, %v", got, err)
	}
}

func TestInstallation(t *testing.T) {
	b := newTestBot(t, Config{})
	var events []*chat.InstallationEvent
	chat.On(b.chat, func(_ context.Context, e *chat.InstallationEvent) error {
		events = append(events, e)
		return nil
	})
	for _, action := range []string{"add", "remove", "something-new"} {
		act := messageActivity("")
		act["type"], act["action"], act["locale"] = "installationUpdate", action, "de-DE"
		act["conversation"] = map[string]any{"id": "a:1", "isGroup": false}
		act["channelData"] = map[string]any{"tenant": map[string]any{"id": "tenant-2"}}
		b.mustServe(b.activity(act))
		act["recipient"] = map[string]any{"id": "29:alice"} // not the bot
		b.mustServe(b.activity(act))
	}
	if len(events) != 2 || events[0].Action != chat.Installed || events[1].Action != chat.Uninstalled {
		t.Fatalf("events = %+v", events)
	}
	e := events[0]
	if e.TenantID != "tenant-2" || e.UserID != "29:alice" || e.Locale != "de-DE" || !b.adapter.IsDM(e.ChannelID) {
		t.Errorf("event = %+v", e)
	}
}

func TestTokenAudience(t *testing.T) {
	v := &tokenVerifier{appID: "app-1"}
	for aud, want := range map[string]bool{
		"app-1": true, "api://app-1": true, "api://botid-app-1": true,
		"app-2": false, "api://app-2": false, "api://botid-": false, "": false,
	} {
		if got := v.isAudience(aud); got != want {
			t.Errorf("isAudience(%q) = %t, want %t", aud, got, want)
		}
	}
}

func TestEditedMessage(t *testing.T) {
	b := newTestBot(t, Config{})
	var got []*chat.Message
	b.chat.OnMessageUpdated(func(_ context.Context, _ *chat.Thread, m, _ *chat.Message) error {
		got = append(got, m)
		return nil
	})
	for _, event := range []string{"editMessage", "undeleteMessage"} {
		act := messageActivity("corrected")
		act["type"] = "messageUpdate"
		act["channelData"] = map[string]any{"eventType": event}
		b.mustServe(b.activity(act))
	}
	if len(got) != 1 || got[0].Text != "corrected" || !got[0].Metadata.Edited {
		t.Errorf("updates = %+v", got)
	}
}

func TestConversationTypeWithoutTheField(t *testing.T) {
	yes, no := true, false
	team := json.RawMessage(`{"team":{"id":"19:team"}}`)
	for _, tt := range []struct {
		isGroup *bool
		data    json.RawMessage
		want    string
	}{
		{nil, team, ""},
		{&no, team, Personal},
		{&yes, team, Channel},
		{&yes, nil, GroupChat},
	} {
		act := Activity{ChannelData: tt.data}
		act.Conversation.IsGroup = tt.isGroup
		if got := act.conversationType(); got != tt.want {
			t.Errorf("isGroup %v with %s = %q, want %q", tt.isGroup, tt.data, got, tt.want)
		}
	}
}

func TestModalInputs(t *testing.T) {
	five, low, high := 5.0, 1.0, 10.0
	options := []card.Option{{Label: "Low", Value: "l"}, {Label: "High", Value: "h"}}
	tests := []struct {
		child card.ModalChild
		want  Object // the properties to check
	}{
		{card.DateInput{ID: "d", Label: "Due", Placeholder: "Pick", InitialValue: "2026-12-24"}, Object{"type": "Input.Date", "id": "d", "label": "Due", "placeholder": "Pick", "value": "2026-12-24", "isRequired": true}},
		{card.NumberInput{ID: "n", Label: "Count", InitialValue: &five, Min: &low, Max: &high, Optional: true}, Object{"type": "Input.Number", "id": "n", "value": 5, "min": 1, "max": 10, "isRequired": false}},
		{card.Select{ID: "s", Label: "Risk", Options: options, InitialOption: "h"}, Object{"type": "Input.ChoiceSet", "style": "compact", "value": "h"}},
		{card.RadioSelect{ID: "r", Label: "Risk", Options: options}, Object{"type": "Input.ChoiceSet", "style": "expanded"}},
		{card.ExternalSelect{ID: "x", Label: "Person", Placeholder: "Find", InitialOption: &options[0]}, Object{"type": "Input.ChoiceSet", "style": "filtered", "value": "l", "placeholder": "Find", "choices.data": Object{"type": "Data.Query", "dataset": "x"}}},
		{card.Text{Content: "Careful"}, Object{"type": "TextBlock", "text": "Careful"}},
		{card.Fields{{Label: "Owner", Value: "Alice"}}, Object{"type": "FactSet", "facts": []Object{{"title": "Owner", "value": "Alice"}}}},
	}
	for _, tt := range tests {
		m := &card.Modal{CallbackID: "cb", SubmitLabel: "Go", Children: []card.ModalChild{tt.child}}
		var got struct {
			Body    []map[string]json.RawMessage
			Actions []struct{ Title string }
		}
		if err := json.Unmarshal([]byte(mustJSON(t, ModalToAdaptiveCard(m, "ctx", nil))), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Body) != 1 || got.Actions[0].Title != "Go" {
			t.Errorf("%T became %+v", tt.child, got)
			continue
		}
		for k, want := range tt.want {
			if string(got.Body[0][k]) != mustJSON(t, want) {
				t.Errorf("%T: %s = %s, want %s", tt.child, k, got.Body[0][k], mustJSON(t, want))
			}
		}
	}
}

// Teams has no stacked dialogs, so a pushed modal replaces the open one.
func TestPushedModalReplacesTheDialog(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnModalSubmit("first", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
		return chat.ModalResponse{Action: chat.ModalPush, Modal: &card.Modal{CallbackID: "second", Title: "Step two"}}, nil
	})
	w := b.mustServe(b.activity(invokeActivity("task/submit", map[string]any{"data": map[string]any{dialogCallbackKey: "first"}})))
	if body := w.Body.String(); !strings.Contains(body, `"title":"Step two"`) || !strings.Contains(body, `"type":"continue"`) {
		t.Errorf("response = %s", body)
	}
}

func TestSearchAnswersWithOptions(t *testing.T) {
	b := newTestBot(t, Config{})
	b.chat.OnOptionsLoad("person", func(_ context.Context, e *chat.OptionsLoadEvent) ([]chat.OptionGroup, error) {
		if e.Query != "al" || e.User.UserID != "29:alice" {
			t.Errorf("event = %+v", e)
		}
		return []chat.OptionGroup{
			{Options: []card.Option{{Label: "Alice", Value: "1"}, {Label: "Alan", Value: "2"}}},
			{Options: []card.Option{{Label: "Alice again", Value: "1"}, {Label: "Albert", Value: "3"}}},
		}, nil
	})
	search := func(dataset string, top int) []string {
		w := b.mustServe(b.activity(invokeActivity("application/search", map[string]any{
			"dataset": dataset, "queryText": "al", "queryOptions": map[string]any{"top": top},
		})))
		var res struct {
			Value struct{ Results []struct{ Value string } }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		values := []string{}
		for _, r := range res.Value.Results {
			values = append(values, r.Value)
		}
		return values
	}
	if got := search("person", 25); !slices.Equal(got, []string{"1", "2", "3"}) {
		t.Errorf("options = %v", got)
	}
	if got := search("person", 2); !slices.Equal(got, []string{"1", "2"}) {
		t.Errorf("the top two options = %v", got)
	}
	if got := search("", 25); len(got) != 0 {
		t.Errorf("options of no select = %v", got)
	}
}

func TestThreadInfo(t *testing.T) {
	b := newTestBot(t, Config{})
	id := ThreadID{ConversationID: "19:general@thread.tacv2;messageid=5", ServiceURL: b.api.srv.URL, ConversationType: Channel}
	info, err := b.adapter.FetchThread(t.Context(), id.String())
	if err != nil {
		t.Fatal(err)
	}
	id.ConversationID = "19:general@thread.tacv2"
	if info.ChannelID != id.String() || info.IsDM {
		t.Errorf("info = %+v", info)
	}
	if _, err := b.adapter.FetchMessages(t.Context(), id.String(), chat.FetchOptions{}); !errors.Is(err, chat.ErrNotSupported) {
		t.Errorf("FetchMessages = %v", err)
	}
}

func TestWebhookRefusals(t *testing.T) {
	refused := errors.New("wrong tenant")
	b := newTestBot(t, Config{VerifyRequest: func(r *http.Request, _ []byte) error {
		if r.Header.Get("X-Gateway") == "" {
			return refused
		}
		return nil
	}})
	for _, tt := range []struct {
		name, method, body, gateway string
		want                        int
	}{
		{"wrong method", http.MethodGet, "", "yes", http.StatusMethodNotAllowed},
		{"not JSON", http.MethodPost, "{", "yes", http.StatusBadRequest},
		{"too large", http.MethodPost, strings.Repeat(" ", maxRequestSize+1), "yes", http.StatusRequestEntityTooLarge},
		{"refused by VerifyRequest", http.MethodPost, "{}", "", http.StatusUnauthorized},
		{"accepted by VerifyRequest", http.MethodPost, "{}", "yes", http.StatusOK},
	} {
		r := httptest.NewRequest(tt.method, "/api/messages", strings.NewReader(tt.body))
		r.Header.Set("X-Gateway", tt.gateway)
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, r)
		if w.Code != tt.want {
			t.Errorf("%s: status %d, want %d", tt.name, w.Code, tt.want)
		}
	}
}
