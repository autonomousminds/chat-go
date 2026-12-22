package slack

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	chat "github.com/autonomousminds/chat-go"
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
