package gitlab

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/mdcard"
	"github.com/autonomousminds/chat-go/markdown"
)

// ParseRaw rebuilds a message from its RawMessage.
func (a *Adapter) ParseRaw(raw *RawMessage) *chat.Message {
	return a.message(raw, strconv.FormatInt(raw.Note.ID, 10))
}

// message makes the message of a note, with the given ID.
func (a *Adapter) message(raw *RawMessage, id string) *chat.Message {
	t := ThreadID{ProjectID: raw.ProjectID, MergeRequest: raw.NoteableType == "merge_request", IID: raw.NoteableIID, DiscussionID: raw.DiscussionID}
	formatted := markdown.Parse(raw.Note.Body)
	return &chat.Message{
		ID:        id,
		ThreadID:  t.String(),
		Text:      markdown.PlainText(formatted),
		Formatted: formatted,
		Raw:       raw,
		Author:    a.author(raw.Note.Author),
		// GitLab moves updated_at when a discussion is resolved or a reply
		// turns a comment into a thread, and the API has no edit time, so
		// edits cannot be told.
		Metadata:       chat.MessageMetadata{DateSent: raw.Note.CreatedAt.Time},
		IsMention:      mdcard.MentionsUser(formatted, a.UserName()),
		MentionChecked: true,
	}
}

// rawOf is the RawMessage of a note in thread t.
func rawOf(n Note, t ThreadID) *RawMessage {
	return &RawMessage{Note: n, ProjectID: t.ProjectID, NoteableType: t.noteableType(), NoteableIID: t.IID, DiscussionID: t.DiscussionID}
}

func (a *Adapter) author(u User) chat.Author {
	bot := chat.NotBot
	if u.isBot() {
		bot = chat.Bot
	}
	return chat.Author{
		UserID:   strconv.FormatInt(u.ID, 10),
		UserName: u.Username,
		FullName: cmp.Or(u.Name, u.Username),
		IsBot:    bot,
		IsMe:     a.isSelf(u),
	}
}

// awardNames maps emoji whose Slack name GitLab spells differently to
// GitLab's award name, which awards are stored and reported under.
var awardNames = map[chat.Emoji]string{
	"thumbs_up": "thumbsup", "thumbs_down": "thumbsdown", "facepalm": "face_palm",
	"hug": "hugging", "medal": "first_place", "memo": "pencil", "email": "e-mail",
	"rain": "cloud_rain", "thinking": "thinking", "green_circle": "green_circle", "yellow_circle": "yellow_circle",
}

// emojiOfAward is awardNames reversed.
var emojiOfAward = func() map[string]chat.Emoji {
	m := make(map[string]chat.Emoji, len(awardNames))
	for e, name := range awardNames {
		m[name] = e
	}
	return m
}()

// awardName is GitLab's name for e, which may also be a character, such as
// "👍", or a Slack alias, such as "+1".
func (a *Adapter) awardName(e chat.Emoji) string {
	if name, ok := awardOfCharacter[strings.TrimSuffix(string(e), "\uFE0F")]; ok {
		known := a.emoji.FromUnicode(string(e))
		unknown := a.emoji.Slack(known) == string(e)
		// Else Config.Emoji has given the character another meaning.
		if unknown || known != e && known == wellKnown.FromUnicode(string(e)) && a.emoji.Slack(known) == wellKnown.Slack(known) {
			return name
		}
	}
	if name, ok := awardNames[e]; ok {
		return name
	}
	// Config.Emoji holds Slack's names, such as "+1".
	name := strings.Trim(a.emoji.Slack(e), ":")
	return cmp.Or(awardNames[wellKnown.FromSlack(name)], name)
}

// awardOfCharacter is GitLab's name of the characters whose well-known emoji
// is awarded as another character: 🥳 and 🎉 are both "party".
var awardOfCharacter = map[string]string{
	"👆": "point_up_2", "😊": "blush", "😂": "joy", "🥳": "partying_face", "📅": "date",
	"⏳": "hourglass_flowing_sand", "📢": "loudspeaker", "✔": "heavy_check_mark", "✖": "heavy_multiplication_x",
}

var wellKnown = chat.NewEmojiResolver(nil)

// skinTone ends the award name of an emoji with a skin tone.
var skinTone = regexp.MustCompile(`_tone[1-5]$`)

// fromAward is the emoji of a GitLab award name. A skin tone is dropped, so
// that a handler for thumbs up sees every thumb.
func (a *Adapter) fromAward(name string) chat.Emoji {
	if base := skinTone.ReplaceAllString(name, ""); base != name {
		if e := a.fromAward(base); a.emoji.Unicode(e) != string(e) {
			return e
		}
	}
	if e, ok := emojiOfAward[name]; ok {
		return e
	}
	return a.emoji.FromSlack(name)
}
