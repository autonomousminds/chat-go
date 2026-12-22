package web

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/autonomousminds/chat-go/card"
)

// verifyAction checks an action against the controls of the card it names,
// as the bot sent the card to this user. It returns why the action is
// refused, or "" to allow it. A browser can send any action, so only a
// button or option the user was shown, and only inputs the card has, are
// let through.
func (a *Adapter) verifyAction(ctx context.Context, threadID, userID string, act *ActionRequest) (string, error) {
	raw, err := a.host.State().Get(ctx, controlsKey(threadID, userID, act.MessageID))
	if err != nil {
		return "", fmt.Errorf("web: reading the controls of card %s: %w", act.MessageID, err)
	}
	var stored storedControls
	if raw == nil || json.Unmarshal(raw, &stored) != nil || !stored.valid() {
		return "Unknown or expired card action", nil //nolint:nilerr // an unreadable record allows nothing
	}
	allowed := slices.ContainsFunc(stored.Controls, func(c storedControl) bool {
		if c.ActionID != act.ActionID {
			return false
		}
		if c.Kind == "button" {
			return c.Value == act.Value
		}
		return slices.Contains(c.AllowedValues, act.Value)
	})
	if !allowed {
		return "Action is not allowed for this card", nil
	}
	for key, value := range act.Values {
		if !slices.Contains(stored.InputIDs, key) {
			return `Unexpected input "` + key + `" for this card`, nil
		}
		var options []string
		isSelect := false
		for _, c := range stored.Controls {
			if c.Kind == "select" && c.ActionID == key {
				isSelect = true
				options = append(options, c.AllowedValues...)
			}
		}
		if isSelect && !slices.Contains(options, value) {
			return `Invalid option for input "` + key + `" on this card`, nil
		}
	}
	return "", nil
}

// saveControls records the controls of a card sent to a user, or forgets
// those of a card that has none any more.
func (a *Adapter) saveControls(ctx context.Context, threadID, userID, messageID string, c *card.Card) error {
	key := controlsKey(threadID, userID, messageID)
	stored := storedControls{Controls: []storedControl{}, InputIDs: []string{}}
	stored.collect(c.Children)
	if len(stored.Controls) == 0 {
		if err := a.host.State().Delete(ctx, key); err != nil {
			return fmt.Errorf("web: forgetting the controls of card %s: %w", messageID, err)
		}
		return nil
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if err := a.host.State().Set(ctx, key, data, cardActionsTTL); err != nil {
		return fmt.Errorf("web: saving the controls of card %s: %w", messageID, err)
	}
	return nil
}

// controlsKey is the state key of a card's controls. It names the user as
// well as the thread, since Config.ThreadID may give users a shared thread.
func controlsKey(threadID, userID, messageID string) string {
	return "web:card-actions:" + threadID + ":" + userID + ":" + messageID
}

// storedControls are the controls and inputs of a card, as the TypeScript
// SDK stores them.
type storedControls struct {
	Controls []storedControl `json:"controls"`
	InputIDs []string        `json:"inputIds"`
}

// storedControl is a button, with its value, or a select, with its
// options.
type storedControl struct {
	Kind          string   `json:"kind"` // "button" or "select"
	ActionID      string   `json:"actionId"`
	Value         string   `json:"value,omitempty"`
	AllowedValues []string `json:"allowedValues,omitzero"`
}

func (s *storedControls) collect(children []card.Child) {
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			for _, action := range c {
				switch e := action.(type) {
				case card.Button:
					if !e.Disabled {
						s.Controls = append(s.Controls, storedControl{Kind: "button", ActionID: e.ID, Value: e.Value})
					}
				case card.Select:
					s.addSelect(e.ID, e.Options)
				case card.RadioSelect:
					s.addSelect(e.ID, e.Options)
				}
			}
		case card.TextInput:
			s.addInput(c.ID)
		case card.Section:
			s.collect(c)
		}
	}
}

func (s *storedControls) addSelect(id string, options []card.Option) {
	values := make([]string, len(options))
	for i, o := range options {
		values[i] = o.Value
	}
	s.Controls = append(s.Controls, storedControl{Kind: "select", ActionID: id, AllowedValues: values})
	s.addInput(id)
}

func (s *storedControls) addInput(id string) {
	if !slices.Contains(s.InputIDs, id) {
		s.InputIDs = append(s.InputIDs, id)
	}
}

func (s *storedControls) valid() bool {
	if s.Controls == nil || s.InputIDs == nil {
		return false
	}
	for _, c := range s.Controls {
		if c.Kind != "button" && c.Kind != "select" {
			return false
		}
	}
	return true
}

// cardFor returns a copy of c for the user: buttons visible only to others
// are left out, and so are the fields only the server may see, VisibleTo
// and CallbackURL. A row of actions left empty by that is dropped.
func cardFor(c *card.Card, userID string) *card.Card {
	out := *c
	out.Children = childrenFor(c.Children, userID)
	return &out
}

func childrenFor(children []card.Child, userID string) []card.Child {
	out := make([]card.Child, 0, len(children))
	for _, child := range children {
		switch c := child.(type) {
		case card.Actions:
			kept, dropped := card.Actions{}, false
			for _, action := range c {
				switch e := action.(type) {
				case card.Button:
					if hiddenFrom(e.VisibleTo, userID) {
						dropped = true
						continue
					}
					e.VisibleTo, e.CallbackURL = nil, ""
					action = e
				case card.LinkButton:
					if hiddenFrom(e.VisibleTo, userID) {
						dropped = true
						continue
					}
					e.VisibleTo = nil
					action = e
				}
				kept = append(kept, action)
			}
			if dropped && len(kept) == 0 {
				continue
			}
			out = append(out, kept)
		case card.Section:
			out = append(out, card.Section(childrenFor(c, userID)))
		default:
			out = append(out, child)
		}
	}
	return out
}

func hiddenFrom(visibleTo []string, userID string) bool {
	return len(visibleTo) > 0 && !slices.Contains(visibleTo, userID)
}
