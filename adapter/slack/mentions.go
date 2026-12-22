package slack

import (
	"maps"
	"regexp"
	"strings"

	"github.com/autonomousminds/chat-go/internal/mention"
)

// mentionsBot reports whether a message addresses the bot, and whether
// that could be decided. Slack fires app_mention even for the bot's ID
// inside code, so the decision reads what the message shows: a mention
// outside code counts, one inside code does not.
//
// An app_mention that does not name the ID the adapter knows is about
// another ID of the bot's, as an Enterprise Grid organisation has, so there
// any mention counts.
func mentionsBot(ev *event, botUserID string) (mentioned, checked bool) {
	if botUserID == "" && ev.Type != "app_mention" {
		return false, false
	}
	found := mentionsIn(ev)
	bot := strings.ToUpper(botUserID)
	switch {
	case found.shown[bot]:
		return true, true
	case ev.Type == "app_mention" && !found.all[bot]:
		return len(found.shown) > 0, true
	}
	return false, true
}

// userMentions holds the users a text or block refers to, by upper-case ID.
type userMentions struct {
	shown map[string]bool // as a mention
	all   map[string]bool // also as text, such as in code
}

func newUserMentions() userMentions {
	return userMentions{shown: map[string]bool{}, all: map[string]bool{}}
}

func (m userMentions) add(other userMentions) {
	maps.Copy(m.shown, other.shown)
	maps.Copy(m.all, other.all)
}

// mentionsIn reads a message with the attachments its author wrote.
func mentionsIn(ev *event) userMentions {
	found := bodyMentions(ev)
	for _, att := range authorAttachments(ev) {
		found.add(attachmentMentions(att))
	}
	return found
}

// bodyMentions reads a message without its attachments. The blocks decide
// for the users they refer to; for the others the text does, unless it only
// repeats a rich_text block.
func bodyMentions(ev *event) userMentions {
	found := newUserMentions()
	richText := false
	for _, b := range ev.Blocks {
		found.addBlock(b, false)
		richText = richText || b["type"] == "rich_text"
	}
	text := newUserMentions()
	text.addMrkdwn(ev.Text)
	for id := range text.shown {
		if richText || found.all[id] {
			delete(text.shown, id)
		}
	}
	found.add(text)
	return found
}

// attachmentMentions reads an attachment: its blocks, if it has any, or else
// its texts.
func attachmentMentions(att Block) userMentions {
	found := newUserMentions()
	if blocks := list(att["blocks"]); len(blocks) > 0 {
		found.addBlock(blocks, false)
		return found
	}
	for _, p := range attachmentParts(att) {
		found.addMrkdwn(p.mrkdwn)
		// Backticks mean nothing in plain text.
		for _, id := range mentionedUsers(p.literal) {
			found.shown[id], found.all[id] = true, true
		}
	}
	return found
}

func (m userMentions) addMrkdwn(text string) {
	for _, id := range mentionedUsers(text) {
		m.all[id] = true
	}
	for _, id := range mentionedUsers(mention.MaskCode(text, " ")) {
		m.shown[id] = true
	}
}

// addBlock reads a block or a list of them, with all they hold. Slack shows
// a mention for a user element, and for a token in a mrkdwn text object.
func (m userMentions) addBlock(v any, inCode bool) {
	if l, ok := v.([]any); ok {
		for _, e := range l {
			m.addBlock(e, inCode)
		}
		return
	}
	b, ok := v.(Block)
	if !ok {
		return
	}
	inCode = inCode || b["type"] == "rich_text_preformatted" || styled(b, "code")
	switch {
	case b["type"] == "user":
		if id := strings.ToUpper(str(b["user_id"])); id != "" {
			m.all[id] = true
			if !inCode {
				m.shown[id] = true
			}
		}
	case b["type"] == "mrkdwn" && !inCode:
		m.addMrkdwn(str(b["text"]))
	default:
		for _, id := range mentionedUsers(str(b["text"])) {
			m.all[id] = true
		}
	}
	for _, field := range []string{"elements", "rows", "fields", "text"} {
		m.addBlock(b[field], inCode)
	}
}

// mentionedUsers returns the users that tokens in text name.
func mentionedUsers(text string) []string {
	var ids []string
	for _, m := range userMention.FindAllStringSubmatch(text, -1) {
		ids = append(ids, strings.ToUpper(m[1]))
	}
	return ids
}

var userMention = regexp.MustCompile(`<@!?([A-Za-z0-9_]+)(?:\|[^<>]*)?>`)
