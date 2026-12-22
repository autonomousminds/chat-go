package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"

	chat "github.com/autonomousminds/chat-go"
)

// ServeHTTP handles a request from the browser: a new user message, or an
// action on a card. It identifies the user, runs the handlers and streams
// their replies in the response.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		jsonError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if a.host == nil {
		jsonError(w, http.StatusInternalServerError, "Web adapter not initialized")
		return
	}
	u, err := a.cfg.User(r)
	if err != nil {
		a.host.Logger().ErrorContext(r.Context(), "web: identifying the user failed", "error", err)
	}
	if err != nil || u == nil {
		jsonError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	// The user ID sits between ':' in thread IDs.
	if u.ID == "" || strings.Contains(u.ID, ":") {
		jsonError(w, http.StatusBadRequest, "Invalid user id")
		return
	}
	// A page on another site can post a form or plain text with the user's
	// cookies, but JSON only when the app's CORS policy allows that site.
	if !isJSON(r) && http.NewCrossOriginProtection().Check(r) != nil {
		jsonError(w, http.StatusUnsupportedMediaType, "Cross-origin requests must use Content-Type: application/json")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.cfg.MaxBodyBytes))
	if errors.As(err, new(*http.MaxBytesError)) {
		jsonError(w, http.StatusRequestEntityTooLarge, "Request body too large")
		return
	}
	var body map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &body) != nil {
		jsonError(w, http.StatusBadRequest, "Invalid JSON body")
		return
	}
	var kind string
	if json.Unmarshal(body["type"], &kind) == nil && kind == "action" {
		a.serveAction(w, r, *u, body)
		return
	}
	a.serveMessage(w, r, *u, body)
}

func (a *Adapter) serveMessage(w http.ResponseWriter, r *http.Request, u User, body map[string]json.RawMessage) {
	req, bad := a.protocol.parse(body)
	if bad != nil {
		jsonError(w, http.StatusBadRequest, bad.msg)
		return
	}
	conversationID := newID()
	if req.conversationID != nil {
		conversationID = *req.conversationID
	}
	if conversationID == "" || strings.Contains(conversationID, ":") {
		jsonError(w, http.StatusBadRequest, "Invalid conversation id")
		return
	}
	if len(req.message.Parts) == 0 {
		jsonError(w, http.StatusBadRequest, "No usable content in last user message")
		return
	}
	threadID := a.cfg.ThreadID(u, conversationID)
	m := incoming(req.message, threadID, u)
	// The Chat does not deduplicate: the web never redelivers, so a message
	// sent again is a deliberate regenerate or reload. History keeps the
	// earlier reply and records the message twice.
	a.serveTurn(w, r, u, threadID, &run{conversationID, newID(), orNewID(req.runID)}, func(ctx context.Context) error {
		return a.host.HandleMessage(ctx, a, threadID, m)
	})
}

func (a *Adapter) serveAction(w http.ResponseWriter, r *http.Request, u User, body map[string]json.RawMessage) {
	// Actions must always be JSON, so that another site cannot press a
	// button even through a browser that does not send a request's origin.
	if !isJSON(r) {
		jsonError(w, http.StatusUnsupportedMediaType, "Action requests must use Content-Type: application/json")
		return
	}
	action, bad := parseAction(body)
	if bad != nil {
		jsonError(w, http.StatusBadRequest, bad.msg)
		return
	}
	if strings.Contains(action.ConversationID, ":") {
		jsonError(w, http.StatusBadRequest, "Invalid conversation id")
		return
	}
	threadID := a.cfg.ThreadID(u, action.ConversationID)
	refusal, err := a.verifyAction(r.Context(), threadID, u.ID, action)
	if err != nil {
		a.host.Logger().ErrorContext(r.Context(), "web: checking a card action failed", "error", err)
		jsonError(w, http.StatusInternalServerError, "Internal error")
		return
	}
	if refusal != "" {
		jsonError(w, http.StatusForbidden, refusal)
		return
	}
	name := u.Name
	if name == "" {
		name = u.ID
	}
	e := chat.ActionEvent{
		Adapter:   a,
		ThreadID:  threadID,
		MessageID: action.MessageID,
		ActionID:  action.ActionID,
		Value:     action.Value,
		Values:    action.Values,
		User:      chat.Author{UserID: u.ID, UserName: name, FullName: name, IsBot: chat.NotBot},
		Raw:       action,
	}
	a.serveTurn(w, r, u, threadID, &run{action.ConversationID, newID(), orNewID(action.RunID)}, func(ctx context.Context) error {
		return a.host.HandleAction(ctx, e)
	})
}

// serveTurn streams the response to one request while handle runs the
// handlers. The adapter's methods find the response through ctx.
func (a *Adapter) serveTurn(w http.ResponseWriter, r *http.Request, u User, threadID string, rn *run, handle func(ctx context.Context) error) {
	t := &turn{
		w:         w,
		rc:        http.NewResponseController(w),
		protocol:  a.protocol,
		run:       rn,
		threadID:  threadID,
		userID:    u.ID,
		dataParts: map[string]bool{},
	}
	a.protocol.setHeaders(w.Header())
	w.WriteHeader(http.StatusOK)
	t.send(a.protocol.begin(rn)...)

	// w must not be written to once this returns, even by a panic.
	defer t.close()
	err := handle(context.WithValue(r.Context(), turnKey{}, t))
	t.close()

	var errText string
	switch {
	case errors.Is(err, chat.ErrTurnAborted):
		// Stopping a reply is not a failure: the response ends where it is.
		a.host.Logger().DebugContext(r.Context(), "web: turn aborted", "thread", threadID, "error", err)
		err = nil
	case err == nil:
	case errors.Is(err, errClientLeft), r.Context().Err() != nil && errors.Is(err, context.Canceled):
		// The client has gone, and the handlers stopped with it.
		a.host.Logger().DebugContext(r.Context(), "web: request ended before the reply", "thread", threadID, "error", err)
	default:
		a.host.Logger().ErrorContext(r.Context(), "web: handler failed", "thread", threadID, "error", err)
		errText = a.cfg.ErrorMessage(err)
	}
	t.send(a.protocol.end(rn, errText, err != nil)...)
	if done := a.protocol.done(); done != "" {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.writeLocked(done)
	}
}

// ActionRequest is the body of a request from the browser for an action on
// a card: the Raw of the chat.ActionEvent.
type ActionRequest struct {
	// ConversationID is the client's conversation ID: id in the AI SDK,
	// threadId in AG-UI.
	ConversationID string `json:"conversationId"`
	// MessageID is the ID of the data-card part the user acted on.
	MessageID string `json:"messageId"`
	// ActionID is the ID of the button pressed or the select changed.
	ActionID string `json:"actionId"`
	// Value is the button's value or the option chosen.
	Value string `json:"value,omitempty"`
	// Values holds the card's inputs, by ID.
	Values map[string]string `json:"values,omitempty"`
	// RunID is the client's run ID, in AG-UI.
	RunID string `json:"runId,omitempty"`
}

func parseAction(body map[string]json.RawMessage) (*ActionRequest, *requestError) {
	var a ActionRequest
	for _, f := range []struct {
		name     string
		dst      *string
		required bool
	}{
		{"conversationId", &a.ConversationID, true},
		{"messageId", &a.MessageID, true},
		{"actionId", &a.ActionID, true},
		{"value", &a.Value, false},
		{"runId", &a.RunID, false},
	} {
		raw, ok := body[f.name]
		if !ok && !f.required {
			continue
		}
		if !isString(raw) || json.Unmarshal(raw, f.dst) != nil {
			return nil, actionFieldError(f.name, f.required)
		}
		if f.required && *f.dst == "" {
			return nil, actionFieldError(f.name, true)
		}
	}
	if raw, ok := body["values"]; ok {
		var values map[string]json.RawMessage
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return nil, badRequest(`Action request field "values" must be an object of string values`)
		}
		a.Values = make(map[string]string, len(values))
		for k, v := range values {
			var s string
			if !isString(v) || json.Unmarshal(v, &s) != nil {
				return nil, badRequest(`Action request field "values" must be an object of string values`)
			}
			a.Values[k] = s
		}
	}
	return &a, nil
}

func actionFieldError(name string, required bool) *requestError {
	if required {
		return badRequest(`Action request field "` + name + `" must be a non-empty string`)
	}
	return badRequest(`Action request field "` + name + `" must be a string`)
}

// turnKey is the context key of the turn being served.
type turnKey struct{}

// turn is one request being served: the response the adapter's methods
// write to while the handlers run.
type turn struct {
	w        http.ResponseWriter
	rc       *http.ResponseController
	protocol protocol
	run      *run
	threadID string
	userID   string

	// cardMu is held while a card's controls are saved and the card is
	// written, so that the controls saved last are those of the card shown.
	// It is locked before mu.
	cardMu sync.Mutex

	mu sync.Mutex // guards the fields below and writes to w
	// closed reports that the handlers have returned.
	closed bool
	// closeOpen ends the text or reasoning part being streamed, before
	// another part starts; nil when none is open.
	closeOpen func()
	// dataParts holds the "{type}:{id}" of the data parts written: the client
	// merges every stream of a response into one message, so a part from
	// an earlier stream is still replaced in place.
	dataParts map[string]bool
	// gone reports that a write failed: the client has left.
	gone bool
}

// turnFor returns the open turn ctx serves, for threadID.
func turnFor(ctx context.Context, threadID string) (*turn, error) {
	t, _ := ctx.Value(turnKey{}).(*turn)
	if t == nil {
		return nil, ErrNoRequest
	}
	if t.threadID != threadID {
		return nil, &OtherThreadError{Request: t.threadID, Target: threadID}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrNoRequest
	}
	return t, nil
}

// close ends the open part, which a stream still running in a goroutine of
// its own may have left, and refuses later events.
func (t *turn) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endOpenPart()
	t.closed = true
}

// emit writes events, and returns an error when the client may not have got
// them; t.mu must be held.
func (t *turn) emit(events ...event) error {
	if t.closed {
		return ErrNoRequest
	}
	for _, e := range events {
		t.sendLocked(t.protocol.encode(e)...)
	}
	if t.gone {
		return errClientLeft
	}
	return nil
}

func (t *turn) send(payloads ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sendLocked(payloads...)
}

func (t *turn) sendLocked(payloads ...any) {
	for _, p := range payloads {
		data, err := json.Marshal(p)
		if err != nil {
			panic("web: encoding a stream event: " + err.Error()) // events are built from types that always encode
		}
		t.writeLocked("data: " + string(data) + "\n\n")
	}
}

// writeLocked writes a frame and flushes it. Once the client has left,
// frames are dropped: the request's context is cancelled, and the handlers
// stop with it.
func (t *turn) writeLocked(frame string) {
	if t.gone {
		return
	}
	if _, err := io.WriteString(t.w, frame); err != nil {
		t.gone = true
		return
	}
	if err := t.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		t.gone = true
	}
}

// isJSON reports whether r says that its body is JSON.
func isJSON(r *http.Request) bool {
	t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return t == "application/json"
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
