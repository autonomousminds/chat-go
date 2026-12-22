package chat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/once"
)

// A CallbackReceipt is the Chat's record of a button press it sent to the
// button's CallbackURL. It is made from the event the platform signed, not
// from the callback's body, so whoever receives the callback can trust it.
type CallbackReceipt struct {
	ActionID string       `json:"actionId"`
	URL      string       `json:"url"`
	User     CallbackUser `json:"user"`
	ThreadID string       `json:"threadId,omitempty"`
	// MessageID is empty when only the user can see the message.
	MessageID string `json:"messageId,omitempty"`
	// Value is the button's Value.
	Value string `json:"value,omitempty"`
	// Values holds the card's inputs when the button was pressed, keyed by
	// input ID.
	Values map[string]string `json:"values,omitempty"`
	// MultiValues holds the inputs that take several values. The TypeScript
	// SDK leaves them out.
	MultiValues map[string][]string `json:"multiValues,omitempty"`
}

// CallbackUser is who pressed the button or submitted the modal.
type CallbackUser struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// CallbackReceipt returns the receipt with the given ID, which a button's
// callback carries as "receipt". It returns nil when there is no such
// receipt, or when it is for another URL or thread, so a receiver that gets
// one knows that the press is genuine.
//
// Reading a receipt does not use it up, so a receiver can retry. Once the
// press has been acted on, call DeleteCallbackReceipt. Receipts expire
// after a day.
func (c *Chat) CallbackReceipt(ctx context.Context, id, callbackURL, threadID string) (*CallbackReceipt, error) {
	if !receiptID.MatchString(id) {
		return nil, nil
	}
	var r CallbackReceipt
	found, err := getState(ctx, c.state, receiptKey(id), &r)
	if err != nil || !found || r.URL != callbackURL || r.ThreadID != threadID {
		return nil, err
	}
	return &r, nil
}

// DeleteCallbackReceipt deletes a receipt, so that it cannot be used again.
func (c *Chat) DeleteCallbackReceipt(ctx context.Context, id string) error {
	if !receiptID.MatchString(id) {
		return nil
	}
	return c.state.Delete(ctx, receiptKey(id))
}

// The callback of a button works like this. When a card is posted, each
// button with a CallbackURL gets a random token in place of its value, and
// the URL and value are stored under the token. Pressing the button brings
// the token back; it is swapped for what was stored. The first press claims
// the callback and moves that to another key, so a button calls back once and
// later presses still find its value. The state keys and values are the
// TypeScript SDK's, except for pressed buttons, which it forgets.

// storedCallback is what a button's token stands for.
type storedCallback struct {
	ActionID string        `json:"actionId"`
	URL      string        `json:"url"`
	Value    string        `json:"originalValue,omitempty"`
	Scope    callbackScope `json:"scope"`

	token string
}

// callbackScope is where a token is good: a press from anywhere else is not
// of the button it was made for.
type callbackScope struct {
	ID   string `json:"id"`
	Type string `json:"type"` // "thread" or "channel"
}

const (
	callbackTokenPrefix = "__cb:"
	callbackTTL         = 7 * 24 * time.Hour
	receiptTTL          = 24 * time.Hour
	callbackTimeout     = 30 * time.Second
)

var receiptID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func callbackKey(token string) string { return "chat:callback:" + token }
func pressedKey(token string) string  { return "chat:callback-pressed:" + token }
func claimKey(token string) string    { return "chat:callback-claim:" + token }
func receiptKey(id string) string     { return "chat:callback-receipt:" + id }

// withCallbacks returns m with a token in each button that has a
// CallbackURL. keep is how much longer than usual the tokens must last,
// for a message that is delivered later. m's card is not changed.
func (c *Chat) withCallbacks(ctx context.Context, m PostableMessage, scope callbackScope, keep time.Duration) (PostableMessage, error) {
	body, ok := m.Body.(CardBody)
	if !ok || !hasCallbacks(body.Card.Children) {
		return m, nil
	}
	children, err := c.tokenize(ctx, body.Card.Children, scope, callbackTTL+max(keep, 0))
	if err != nil {
		return m, err
	}
	tokenized := *body.Card
	tokenized.Children = children
	body.Card = &tokenized
	m.Body = body
	return m, nil
}

func hasCallbacks(children []card.Child) bool {
	for _, child := range children {
		switch child := child.(type) {
		case card.Section:
			if hasCallbacks(child) {
				return true
			}
		case card.Actions:
			for _, a := range child {
				if b, ok := a.(card.Button); ok && b.CallbackURL != "" {
					return true
				}
			}
		}
	}
	return false
}

func (c *Chat) tokenize(ctx context.Context, children []card.Child, scope callbackScope, ttl time.Duration) ([]card.Child, error) {
	out := make([]card.Child, len(children))
	for i, child := range children {
		switch child := child.(type) {
		case card.Section:
			section, err := c.tokenize(ctx, child, scope, ttl)
			if err != nil {
				return nil, err
			}
			out[i] = card.Section(section)
		case card.Actions:
			actions := make(card.Actions, len(child))
			for j, a := range child {
				b, ok := a.(card.Button)
				if !ok || b.CallbackURL == "" {
					actions[j] = a
					continue
				}
				token := strings.ToLower(rand.Text()[:16])
				stored := storedCallback{ActionID: b.ID, URL: b.CallbackURL, Value: b.Value, Scope: scope}
				if err := c.state.Set(ctx, callbackKey(token), mustJSON(stored), ttl); err != nil {
					return nil, fmt.Errorf("chat: storing the callback of button %q: %w", b.ID, err)
				}
				b.Value, b.CallbackURL = callbackTokenPrefix+token, ""
				actions[j] = b
			}
			out[i] = actions
		default:
			out[i] = child
		}
	}
	return out, nil
}

// takeCallback swaps the token in e.Value for the button's own value. It
// returns the callback to make, or nil when e has no valid token or the
// button was pressed before.
func (c *Chat) takeCallback(ctx context.Context, e *ActionEvent) (*storedCallback, error) {
	token, ok := strings.CutPrefix(e.Value, callbackTokenPrefix)
	if !ok {
		return nil, nil
	}
	var stored storedCallback
	pressed := false
	found, err := insistState(ctx, c, callbackKey(token), &stored)
	if err == nil && !found {
		pressed = true
		found, err = insistState(ctx, c, pressedKey(token), &stored)
	}
	if err != nil || !found {
		return nil, err
	}
	from := e.ThreadID
	if stored.Scope.Type == "channel" && from != "" {
		if from, err = e.Adapter.ChannelID(from); err != nil {
			return nil, err
		}
	}
	if stored.ActionID != e.ActionID || stored.Scope.ID != from {
		return nil, nil
	}
	e.Value, stored.token = stored.Value, token
	if pressed {
		return nil, nil
	}
	// Of two presses at the same time only one gets to write this.
	first, err := once.Record(ctx, c.state, claimKey(token), callbackTTL, c.reporting(ctx))
	if err != nil || !first {
		return nil, err
	}
	// The press is claimed, so it calls back whatever becomes of this. Until
	// the value is under its new key, it stays under the old one.
	err = insistOn(ctx, c, func() error { return c.state.Set(ctx, pressedKey(token), mustJSON(stored), callbackTTL) })
	if err == nil {
		err = c.state.Delete(ctx, callbackKey(token))
	}
	if err != nil {
		c.reportError(ctx, fmt.Errorf("chat: moving the callback of button %q: %w", stored.ActionID, err))
	}
	return &stored, nil
}

// callBack sends a button press to the button's CallbackURL.
func (c *Chat) callBack(ctx context.Context, e ActionEvent, cb *storedCallback) error {
	receipt := CallbackReceipt{
		ActionID: cb.ActionID, URL: cb.URL, User: CallbackUser{ID: e.User.UserID, Name: e.User.UserName},
		ThreadID: e.ThreadID, MessageID: e.MessageID, Value: cb.Value, Values: e.Values, MultiValues: e.MultiValues,
	}
	if e.Ephemeral {
		// Its ID is no use to others and may hold what it takes to change the
		// message, as on Slack.
		receipt.MessageID = ""
	}
	id := newReceiptID()
	if err := insistOn(ctx, c, func() error { return c.state.Set(ctx, receiptKey(id), mustJSON(receipt), receiptTTL) }); err != nil {
		// Without a receipt the receiver cannot check the press. Put the
		// token back so that the user can press again, also when Shutdown has
		// cancelled ctx.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callbackTimeout)
		defer cancel()
		return errors.Join(fmt.Errorf("chat: storing the callback receipt of button %q: %w", cb.ActionID, err),
			c.state.Set(ctx, callbackKey(cb.token), mustJSON(cb), callbackTTL),
			c.state.Delete(ctx, pressedKey(cb.token)),
			c.state.Delete(ctx, claimKey(cb.token)))
	}
	return c.postCallback(ctx, cb.URL, struct {
		Type string `json:"type"`
		CallbackReceipt
		URL     string `json:"url,omitempty"` // hides the receipt's: the receiver knows it
		Receipt string `json:"receipt"`
	}{Type: "action", CallbackReceipt: receipt, Receipt: id})
}

// callBackModal sends a modal's submission to the modal's CallbackURL.
func (c *Chat) callBackModal(ctx context.Context, e ModalSubmitEvent, callbackURL string) error {
	return c.postCallback(ctx, callbackURL, struct {
		Type        string              `json:"type"`
		CallbackID  string              `json:"callbackId"`
		Values      map[string]string   `json:"values"`
		MultiValues map[string][]string `json:"multiValues,omitempty"`
		User        CallbackUser        `json:"user"`
	}{"modal_submit", e.CallbackID, e.Values, e.MultiValues, CallbackUser{ID: e.User.UserID, Name: e.User.UserName}})
}

func (c *Chat) postCallback(ctx context.Context, callbackURL string, payload any) error {
	// A callback URL may hold a secret, so errors name its host only.
	fail := func(err error) error {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		host := "an invalid URL"
		if u, perr := url.Parse(callbackURL); perr == nil && u.Host != "" {
			host = u.Host
		}
		return fmt.Errorf("chat: calling back %s: %w", host, err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, callbackURL, bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := c.cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512)) // only decorates the error
		return fail(fmt.Errorf("HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(detail)))
	}
	return nil
}

// newReceiptID returns a random UUID, the form the TypeScript SDK expects.
func newReceiptID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
