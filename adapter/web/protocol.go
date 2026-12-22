package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// A protocol maps a request body and the reply's stream events onto one
// wire protocol, so the server needs no client SDK.
type protocol interface {
	// parse reads the conversation ID and the newest user message from a
	// request body, or returns the reason the body is refused.
	parse(body map[string]json.RawMessage) (request, *requestError)
	// setHeaders sets the response's headers.
	setHeaders(h http.Header)
	// begin, encode and end return the payloads sent at the start of a
	// response, for one event, and at its end; errText is set when the
	// handlers failed.
	begin(r *run) []any
	encode(e event) []any
	end(r *run, errText string, failed bool) []any
	// done is the raw frame sent after the last payload, if any.
	done() string
}

var protocols = map[Protocol]protocol{AISDK: aiSDK{}, AGUI: agUI{}}

// request is what a protocol reads from a request body.
type request struct {
	// conversationID is the client's conversation ID; nil when absent.
	conversationID *string
	// runID is the client's run ID, or "".
	runID   string
	message *Message
}

// requestError is a request refused with 400 Bad Request.
type requestError struct{ msg string }

func badRequest(msg string) *requestError { return &requestError{msg} }

// run holds the IDs shared by every frame of one response.
type run struct {
	conversationID string
	// messageID is the ID of the assistant message the response builds on
	// the client.
	messageID string
	runID     string
}

// event is a protocol-neutral stream event: a text or reasoning part
// starting, growing or ending, or a data part ("data-card", "data-task",
// "data-plan").
type event struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Delta string          `json:"delta,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// aiSDK is the AI SDK's UI message stream protocol, read by useChat:
// https://ai-sdk.dev/docs/ai-sdk-ui/stream-protocol
type aiSDK struct{}

func (aiSDK) parse(body map[string]json.RawMessage) (request, *requestError) {
	req, last, err := readBody(body, "id")
	if err != nil {
		return request{}, err
	}
	if !isArray(last["parts"]) && last["content"] != nil {
		return request{}, mismatch(AGUI)
	}
	req.message = &Message{ID: messageID(last), Role: "user", Metadata: last["metadata"]}
	for _, p := range partsOf(last["parts"]) {
		if p.Type == "text" || p.Type == "file" || strings.HasPrefix(p.Type, "data-") {
			req.message.Parts = append(req.message.Parts, p)
		}
	}
	return req, nil
}

func (aiSDK) setHeaders(h http.Header) {
	setSSEHeaders(h)
	h.Set("X-Vercel-Ai-Ui-Message-Stream", "v1")
}

func (aiSDK) begin(r *run) []any {
	return []any{
		map[string]string{"type": "start", "messageId": r.messageID},
		map[string]string{"type": "start-step"},
	}
}

// encode sends the event as it is: the neutral events are the protocol's
// own chunks.
func (aiSDK) encode(e event) []any { return []any{e} }

func (aiSDK) end(_ *run, errText string, failed bool) []any {
	out := []any{map[string]string{"type": "finish-step"}, map[string]string{"type": "finish"}}
	if failed {
		out = append(out, map[string]string{"type": "error", "errorText": errText})
	}
	return out
}

func (aiSDK) done() string { return "data: [DONE]\n\n" }

// agUI is the AG-UI protocol, read by TanStack AI, CopilotKit and other
// AG-UI clients: https://docs.ag-ui.com/concepts/events
type agUI struct{}

// agUIMedia are the AG-UI content parts kept besides text.
var agUIMedia = []string{"image", "audio", "video", "document", "binary"}

func (agUI) parse(body map[string]json.RawMessage) (request, *requestError) {
	req, last, err := readBody(body, "threadId")
	if err != nil {
		return request{}, err
	}
	if last["content"] == nil && isArray(last["parts"]) {
		return request{}, mismatch(AISDK)
	}
	_ = json.Unmarshal(body["runId"], &req.runID) // a run ID that is not a string is left out
	req.message = &Message{ID: messageID(last), Role: "user"}
	var text string
	if json.Unmarshal(last["content"], &text) == nil {
		if text != "" {
			req.message.Parts = []Part{{Type: "text", Text: text}}
		}
		return req, nil
	}
	for _, p := range partsOf(last["content"]) {
		switch {
		case p.Type == "text":
			req.message.Parts = append(req.message.Parts, Part{Type: "text", Text: p.Text})
		case slices.Contains(agUIMedia, p.Type):
			req.message.Parts = append(req.message.Parts, p)
		}
	}
	return req, nil
}

func (agUI) setHeaders(h http.Header) { setSSEHeaders(h) }

func (agUI) begin(r *run) []any {
	return []any{map[string]string{"type": "RUN_STARTED", "threadId": r.conversationID, "runId": r.runID}}
}

func (agUI) encode(e event) []any {
	type msg = map[string]string
	switch e.Type {
	case "text-start":
		return []any{msg{"type": "TEXT_MESSAGE_START", "messageId": e.ID, "role": "assistant"}}
	case "text-delta":
		return []any{msg{"type": "TEXT_MESSAGE_CONTENT", "messageId": e.ID, "delta": e.Delta}}
	case "text-end":
		return []any{msg{"type": "TEXT_MESSAGE_END", "messageId": e.ID}}
	case "reasoning-start":
		return []any{
			msg{"type": "REASONING_START", "messageId": e.ID},
			msg{"type": "REASONING_MESSAGE_START", "messageId": e.ID, "role": "reasoning"},
		}
	case "reasoning-delta":
		return []any{msg{"type": "REASONING_MESSAGE_CONTENT", "messageId": e.ID, "delta": e.Delta}}
	case "reasoning-end":
		return []any{
			msg{"type": "REASONING_MESSAGE_END", "messageId": e.ID},
			msg{"type": "REASONING_END", "messageId": e.ID},
		}
	// AG-UI has no message part for cards, tasks and plans, so they travel
	// as CUSTOM events. A card carries its ID beside it, so that a client
	// can replace an edited card and send the ID back with an action; a
	// task carries its own.
	case "data-card":
		return []any{custom{"CUSTOM", "card", map[string]any{"id": e.ID, "card": e.Data}}}
	case "data-task":
		return []any{custom{"CUSTOM", "task", e.Data}}
	case "data-plan":
		return []any{custom{"CUSTOM", "plan", e.Data}}
	}
	return nil
}

type custom struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value any    `json:"value"`
}

// end sends RUN_ERROR in place of RUN_FINISHED: either ends a run.
func (agUI) end(r *run, errText string, failed bool) []any {
	if failed {
		return []any{map[string]string{"type": "RUN_ERROR", "message": errText}}
	}
	return []any{map[string]string{"type": "RUN_FINISHED", "threadId": r.conversationID, "runId": r.runID}}
}

func (agUI) done() string { return "" }

func setSSEHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Stop nginx buffering the response, so deltas reach the browser as
	// they are written.
	h.Set("X-Accel-Buffering", "no")
}

// readBody checks what every protocol's body shares: a non-empty messages
// array ending in a user message, and an optional string conversation ID
// under idField. Only a new user turn is handled: a body ending in an
// assistant or tool message, such as a client-side tool result, is refused
// rather than replaying an earlier user message to the handlers.
func readBody(body map[string]json.RawMessage, idField string) (request, map[string]json.RawMessage, *requestError) {
	var messages []json.RawMessage
	if json.Unmarshal(body["messages"], &messages) != nil || len(messages) == 0 {
		return request{}, nil, badRequest("Request body must include a messages array")
	}
	var req request
	if raw, ok := body[idField]; ok {
		var id string
		if !isString(raw) || json.Unmarshal(raw, &id) != nil {
			return request{}, nil, badRequest(`Request body field "` + idField + `" must be a string`)
		}
		req.conversationID = &id
	}
	var last map[string]json.RawMessage
	var role string
	if json.Unmarshal(messages[len(messages)-1], &last) != nil || json.Unmarshal(last["role"], &role) != nil || role != "user" {
		return request{}, nil, badRequest("The last entry in messages must be a user message")
	}
	return req, last, nil
}

func mismatch(expected Protocol) *requestError {
	return badRequest(`Request body is shaped for the "` + string(expected) + `" protocol. Set the web adapter's Config.Protocol to "` + string(expected) + `" or send a matching client request.`)
}

// messageID returns the message's own ID, or a new one.
func messageID(m map[string]json.RawMessage) string {
	var id string
	if json.Unmarshal(m["id"], &id) == nil && id != "" {
		return id
	}
	return newID()
}

// partsOf returns the parts in raw that are objects with a string type,
// less text parts whose text is not a string.
func partsOf(raw json.RawMessage) []Part {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var parts []Part
	for _, item := range items {
		var p Part
		if json.Unmarshal(item, &p) != nil {
			continue
		}
		var fields map[string]json.RawMessage
		if p.Type == "text" && (json.Unmarshal(item, &fields) != nil || !isString(fields["text"])) {
			continue
		}
		parts = append(parts, p)
	}
	return parts
}

func isArray(raw json.RawMessage) bool {
	var items []json.RawMessage
	return raw != nil && json.Unmarshal(raw, &items) == nil && items != nil
}

// isString reports whether raw, the value of a field, is a JSON string.
func isString(raw json.RawMessage) bool { return len(raw) > 0 && raw[0] == '"' }
