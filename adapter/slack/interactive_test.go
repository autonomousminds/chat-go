package slack

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

func TestPickerValuesReachTheHandler(t *testing.T) {
	tests := []struct {
		name, input string
		value       string
		multi       []string
	}{
		{"button", `"value":"yes"`, "yes", nil},
		{"menu", `"selected_option":{"value":"a"}`, "a", nil},
		{"date", `"selected_date":"2026-01-02"`, "2026-01-02", nil},
		{"time", `"selected_time":"09:30"`, "09:30", nil},
		{"date and time", `"selected_date_time":1767312000`, "1767312000", nil},
		{"user", `"selected_user":"U1"`, "U1", nil},
		{"channel", `"selected_channel":"C1"`, "C1", nil},
		{"conversation", `"selected_conversation":"D1"`, "D1", nil},
		{"options", `"selected_options":[{"value":"a"},{"value":"b"}]`, "", []string{"a", "b"}},
		{"users", `"selected_users":["U1","U2"]`, "", []string{"U1", "U2"}},
		{"no channels", `"selected_channels":[]`, "", []string{}},
		{"nothing", `"selected_user":null`, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			var action *chat.ActionEvent
			b.chat.OnAction("pick", func(_ context.Context, e *chat.ActionEvent) error {
				action = e
				return nil
			})
			var submitted *chat.ModalSubmitEvent
			b.chat.OnModalSubmit("form", func(_ context.Context, e *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
				submitted = e
				return chat.ModalResponse{}, nil
			})
			state := `"state":{"values":{"b":{"pick":{` + tt.input + `}}}}`
			b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"block_actions","user":{"id":"U1"},"channel":{"id":"C1"},
				"message":{"ts":"1.1"},"actions":[{"action_id":"pick",` + tt.input + `}],` + state + `}`}}))
			if action == nil {
				t.Fatal("no action")
			}
			if action.Value != tt.value || !reflect.DeepEqual(action.MultiValues["pick"], tt.multi) {
				t.Errorf("action has %q and %q, want %q and %q", action.Value, action.MultiValues["pick"], tt.value, tt.multi)
			}
			b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"view_submission","user":{"id":"U1"},"view":{"id":"V1","callback_id":"form",` + state + `}}`}}))
			if submitted == nil {
				t.Fatal("no submission")
			}
			if submitted.Values["pick"] != tt.value || !reflect.DeepEqual(submitted.MultiValues["pick"], tt.multi) {
				t.Errorf("submission has %q and %q, want %q and %q", submitted.Values["pick"], submitted.MultiValues["pick"], tt.value, tt.multi)
			}
		})
	}
}

// Two inputs of a message with the same action ID can't be told apart, unless
// one of them is empty.
func TestInputsWithTheSameActionID(t *testing.T) {
	tests := []struct {
		name, first, second string
		want                map[string]string
	}{
		{"one is empty", `"value":"yes"`, `"value":null`, map[string]string{"note": "yes"}},
		{"both are empty", `"value":null`, `"value":null`, nil},
		{"both are filled in", `"value":"yes"`, `"value":"no"`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			var action *chat.ActionEvent
			b.chat.OnAction("send", func(_ context.Context, e *chat.ActionEvent) error {
				action = e
				return nil
			})
			b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"block_actions","user":{"id":"U1"},"channel":{"id":"C1"},"message":{"ts":"1.1"},
				"actions":[{"action_id":"send","value":"1"}],"state":{"values":{"b1":{"note":{` + tt.first + `}},"b2":{"note":{` + tt.second + `}}}}}`}}))
			if action == nil {
				t.Fatal("no action")
			}
			if !reflect.DeepEqual(action.Values, tt.want) {
				t.Errorf("Values = %v, want %v", action.Values, tt.want)
			}
		})
	}
}

func TestModalResponses(t *testing.T) {
	next := &card.Modal{CallbackID: "next", Title: "Step 2", PrivateMetadata: "mine", Children: []card.ModalChild{card.Text{Content: "hi"}}}
	tests := []struct {
		name     string
		response chat.ModalResponse
		err      error
		want     string // the answer to Slack; "" closes the modal
	}{
		{"close", chat.ModalResponse{Action: chat.ModalClose}, nil, ""},
		{"clear", chat.ModalResponse{Action: chat.ModalClear}, nil, `{"response_action":"clear"}`},
		{"update", chat.ModalResponse{Action: chat.ModalUpdate, Modal: next}, nil, `{"response_action":"update","view":` + nextView + `}`},
		{"push", chat.ModalResponse{Action: chat.ModalPush, Modal: next}, nil, `{"response_action":"push","view":` + nextView + `}`},
		{"update without a modal", chat.ModalResponse{Action: chat.ModalUpdate}, nil, ""},
		{"a modal Slack cannot show", chat.ModalResponse{Action: chat.ModalPush, Modal: &card.Modal{
			Children: []card.ModalChild{card.Checkboxes{Options: make([]card.Option, 11)}},
		}}, nil, ""},
		{"handler error", chat.ModalResponse{}, errors.New("database is down"), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newTestBot(t, Config{})
			b.chat.OnModalSubmit("form", func(context.Context, *chat.ModalSubmitEvent) (chat.ModalResponse, error) {
				return tt.response, tt.err
			})
			w := b.mustServe(b.signedForm(url.Values{"payload": {`{"type":"view_submission","user":{"id":"U1"},"view":{"id":"V1","callback_id":"form","private_metadata":"{\"c\":\"ctx\"}"}}`}}))
			if got := strings.TrimSpace(w.Body.String()); got != tt.want {
				t.Errorf("response\n got %s\nwant %s", got, tt.want)
			}
		})
	}
}

// nextView keeps the context ID of the modal it follows.
const nextView = `{"blocks":[{"text":{"text":"hi","type":"mrkdwn"},"type":"section"}],"callback_id":"next",` +
	`"close":{"text":"Cancel","type":"plain_text"},"private_metadata":"{\"c\":\"ctx\",\"m\":\"mine\"}",` +
	`"submit":{"text":"Submit","type":"plain_text"},"title":{"text":"Step 2","type":"plain_text"},"type":"modal"}`

// A 200 would tell the user that all is well.
func TestInstallationStoreFailureIsReportedToSlack(t *testing.T) {
	b := newMultiWorkspaceBot(t, brokenInstallations{})
	for name, r := range map[string]*http.Request{
		"interaction":   b.signedForm(url.Values{"payload": {`{"type":"block_actions","team":{"id":"T1"},"user":{"id":"U1"}}`}}),
		"slash command": b.signedForm(url.Values{"command": {"/go"}, "team_id": {"T1"}}),
	} {
		w := httptest.NewRecorder()
		b.adapter.ServeHTTP(w, r)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: status %d, want 500", name, w.Code)
		}
	}
}

type brokenInstallations struct{}

func (brokenInstallations) Installation(context.Context, string, bool) (*Installation, error) {
	return nil, errors.New("database is down")
}
