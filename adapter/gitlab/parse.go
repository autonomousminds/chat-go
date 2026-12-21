package gitlab

import (
	"strconv"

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
		IsMention:      mdcard.MentionsUser(formatted, a.UserName(), ""),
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
		FullName: firstNonEmpty(u.Name, u.Username),
		IsBot:    bot,
		IsMe:     a.isSelf(u),
	}
}

// awardNames maps emoji whose Slack name GitLab spells differently to
// GitLab's award name, which awards are stored and reported under.
var awardNames = map[chat.Emoji]string{
	"thumbs_up": "thumbsup", "thumbs_down": "thumbsdown", "facepalm": "face_palm",
	"hug": "hugging", "medal": "first_place", "memo": "pencil", "email": "e-mail",
	"rain": "cloud_rain",
}

// emojiOfAward is awardNames reversed.
var emojiOfAward = func() map[string]chat.Emoji {
	m := make(map[string]chat.Emoji, len(awardNames))
	for e, name := range awardNames {
		m[name] = e
	}
	return m
}()

// awardName is GitLab's name for e. A name the resolver does not know is
// read as a Slack alias first, such as "+1".
func (a *Adapter) awardName(e chat.Emoji) string {
	if a.emoji.Unicode(e) == string(e) {
		e = a.emoji.FromSlack(string(e))
	}
	if name, ok := awardNames[e]; ok {
		return name
	}
	return a.emoji.Slack(e)
}

// fromAward is the emoji of a GitLab award name.
func (a *Adapter) fromAward(name string) chat.Emoji {
	if e, ok := emojiOfAward[name]; ok {
		return e
	}
	return a.emoji.FromSlack(name)
}
