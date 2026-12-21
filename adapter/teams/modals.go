package teams

import (
	"log/slog"
	"maps"
	"slices"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
)

// ModalToAdaptiveCard converts a modal to the Adaptive Card of a Teams
// dialog (task module). The submit button carries contextID and the modal's
// callback ID, which come back with the submission.
func ModalToAdaptiveCard(m *card.Modal, contextID string, emoji *chat.EmojiResolver) Object {
	if emoji == nil {
		emoji = chat.NewEmojiResolver(nil)
	}
	body := []Object{}
	for _, child := range m.Children {
		if o := modalChild(child, emoji); o != nil {
			body = append(body, o)
		}
	}
	return Object{
		"type":    "AdaptiveCard",
		"$schema": adaptiveCardSchema,
		"version": adaptiveCardVersion,
		"body":    body,
		"actions": []Object{{
			"type":  "Action.Submit",
			"title": firstNonEmpty(m.SubmitLabel, "Submit"),
			"style": "positive",
			"data":  Object{dialogContextKey: contextID, dialogCallbackKey: m.CallbackID},
		}},
	}
}

// Keys of a dialog's submit data that are not inputs.
const (
	dialogContextKey  = "__contextId"
	dialogCallbackKey = "__callbackId"
)

func modalChild(child card.ModalChild, emoji *chat.EmojiResolver) Object {
	text := func(s string) string { return unicodeEmoji(s, emoji) }
	switch c := child.(type) {
	case card.TextInput:
		return textInput(c, emoji)
	case card.DateInput:
		o := Object{"type": "Input.Date", "id": c.ID, "label": text(c.Label), "isRequired": !c.Optional}
		setIf(o, "placeholder", c.Placeholder)
		setIf(o, "value", c.InitialValue)
		return o
	case card.NumberInput:
		// Input.Number always takes decimals; only Slack enforces Decimal.
		o := Object{"type": "Input.Number", "id": c.ID, "label": text(c.Label), "isRequired": !c.Optional}
		setIf(o, "placeholder", c.Placeholder)
		if c.InitialValue != nil {
			o["value"] = *c.InitialValue
		}
		if c.Min != nil {
			o["min"] = *c.Min
		}
		if c.Max != nil {
			o["max"] = *c.Max
		}
		return o
	case card.Select:
		r := cardRenderer{emoji: emoji}
		return r.choiceSet(c.ID, c.Label, c.Placeholder, c.Options, c.InitialOption, c.Optional, "compact")
	case card.RadioSelect:
		r := cardRenderer{emoji: emoji}
		return r.choiceSet(c.ID, c.Label, "", c.Options, c.InitialOption, c.Optional, "expanded")
	case card.ExternalSelect:
		choices := []Object{}
		o := Object{
			"type":         "Input.ChoiceSet",
			"id":           c.ID,
			"label":        text(c.Label),
			"style":        "filtered",
			"isRequired":   !c.Optional,
			"choices.data": Object{"type": "Data.Query", "dataset": c.ID},
		}
		if c.InitialOption != nil {
			choices = append(choices, Object{"title": text(c.InitialOption.Label), "value": c.InitialOption.Value})
			o["value"] = c.InitialOption.Value
		}
		o["choices"] = choices
		setIf(o, "placeholder", c.Placeholder)
		return o
	case card.Text:
		return textBlock(c, emoji)
	case card.Fields:
		facts := make([]Object, len(c))
		for i, f := range c {
			facts[i] = Object{"title": text(f.Label), "value": text(f.Value)}
		}
		return Object{"type": "FactSet", "facts": facts}
	}
	return nil
}

// dialogSubmit is a dialog's submission: its routing keys and input values.
type dialogSubmit struct {
	contextID, callbackID string
	values                map[string]string
}

// parseDialogSubmit reads the data of a dialog's Action.Submit.
func parseDialogSubmit(data map[string]any) dialogSubmit {
	s := dialogSubmit{values: map[string]string{}}
	s.contextID, _ = data[dialogContextKey].(string)
	s.callbackID, _ = data[dialogCallbackKey].(string)
	for k, v := range data {
		if k == dialogContextKey || k == dialogCallbackKey || k == "msteams" {
			continue
		}
		if str, ok := submitValue(v); ok {
			s.values[k] = str
		}
	}
	return s
}

// taskModuleResponse converts a modal submit handler's response to the
// body of a task/submit invoke response. Nil closes the dialog.
func taskModuleResponse(r chat.ModalResponse, contextID string, emoji *chat.EmojiResolver, log *slog.Logger) Object {
	switch r.Action {
	case chat.ModalUpdate:
		return continueResponse(r.Modal.Title, ModalToAdaptiveCard(r.Modal, contextID, emoji))
	case chat.ModalPush:
		log.Warn("teams: dialogs can't be stacked; updating the dialog instead of pushing one", "callback", r.Modal.CallbackID)
		return continueResponse(r.Modal.Title, ModalToAdaptiveCard(r.Modal, contextID, emoji))
	case chat.ModalErrors:
		// Teams can't mark an input as invalid, so the errors replace the
		// form.
		body := []Object{{"type": "TextBlock", "text": "Please fix the following errors:", "weight": "Bolder", "wrap": true}}
		for _, field := range slices.Sorted(maps.Keys(r.Errors)) {
			body = append(body, Object{"type": "TextBlock", "text": "**" + field + "**: " + r.Errors[field], "wrap": true, "color": "Attention"})
		}
		return continueResponse("Validation Error", Object{
			"type":    "AdaptiveCard",
			"$schema": adaptiveCardSchema,
			"version": adaptiveCardVersion,
			"body":    body,
		})
	}
	return nil
}

// continueResponse shows a card in the dialog.
func continueResponse(title string, ac Object) Object {
	return Object{"task": Object{
		"type": "continue",
		"value": Object{
			"title": title,
			"card":  Object{"contentType": adaptiveCardType, "content": ac},
		},
	}}
}
