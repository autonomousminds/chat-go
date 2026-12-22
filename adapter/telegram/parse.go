package telegram

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/markdown"
)

// sentContent is the content of a message the bot sent, which describes it
// better than Telegram's echo of a rich message.
type sentContent struct {
	text      string
	formatted *markdown.Root
}

// parseMessage converts a Telegram message in the thread to a chat.Message.
// content, when not nil, replaces the text Telegram echoes.
func (a *Adapter) parseMessage(raw *Message, threadID string, content *sentContent) *chat.Message {
	plain := messageText(raw)
	entities := messageEntities(raw)

	m := &chat.Message{
		ID:          messageID(strconv.FormatInt(raw.Chat.ID, 10), raw.MessageID),
		ThreadID:    threadID,
		Raw:         raw,
		Author:      a.messageAuthor(raw),
		Attachments: a.attachments(raw),
		IsMention:   a.mentioned(raw, plain),
		// The adapter decides mentions from entities, so the Chat need not
		// look for "@name" in the text.
		MentionChecked: true,
		Metadata: chat.MessageMetadata{
			DateSent: time.Unix(raw.Date, 0),
			Edited:   raw.EditDate != 0,
		},
	}
	if raw.EditDate != 0 {
		m.Metadata.EditedAt = time.Unix(raw.EditDate, 0)
	}
	switch {
	case content != nil:
		m.Text, m.Formatted = content.text, content.formatted
	default:
		m.Text = ApplyEntities(plain, entities)
		m.Formatted = parseFormatted(raw, plain, entities)
	}
	if raw.ReplyToMessage != nil && !repliesToTopic(raw) {
		m.ReplyTo = a.parseMessage(raw.ReplyToMessage, threadID, nil)
	}
	return m
}

// parseFormatted returns the tree of a message whose text is text, formatted
// by entities.
func parseFormatted(raw *Message, text string, entities []MessageEntity) *markdown.Root {
	if raw.RichMessage != nil {
		if md := RichToMarkdown(raw.RichMessage); md != "" {
			return parseIncoming(md)
		}
	}
	if raw.Checklist != nil && raw.Text == "" && raw.Caption == "" {
		return parseChecklist(raw.Checklist)
	}
	return ParseMessage(text, entities)
}

// messageText is a message's text: its text or caption, or a short
// description of content that has none, so a sticker or a shared location
// never arrives as an empty message.
func messageText(raw *Message) string {
	if s := cmp.Or(raw.Text, raw.Caption); s != "" {
		return s
	}
	if raw.Sticker != nil {
		return cmp.Or(raw.Sticker.Emoji, raw.Sticker.SetName, "sticker")
	}
	if s := describeContent(raw); s != "" {
		return s
	}
	if raw.RichMessage != nil {
		return RichToText(raw.RichMessage)
	}
	return ""
}

// messageEntities returns the formatting of messageText's text.
func messageEntities(raw *Message) []MessageEntity {
	switch {
	case raw.Entities != nil:
		return raw.Entities
	case raw.CaptionEntities != nil:
		return raw.CaptionEntities
	case raw.Checklist != nil:
		_, entities := checklistText(raw.Checklist)
		return entities
	}
	return nil
}

// describeContent describes the kinds of message that carry neither text
// nor a file, or may not show it. The details stay on Message.Raw.
func describeContent(raw *Message) string {
	switch {
	// Telegram sets location beside venue, so venue goes first.
	case raw.Venue != nil:
		return "📍 " + raw.Venue.Title + ", " + raw.Venue.Address
	case raw.Location != nil:
		return describeLocation(raw.Location)
	case raw.Contact != nil:
		name := strings.TrimSpace(raw.Contact.FirstName + " " + raw.Contact.LastName)
		return strings.TrimSpace("👤 " + name + " " + raw.Contact.PhoneNumber)
	case raw.Poll != nil:
		return "📊 " + raw.Poll.Question
	case raw.Checklist != nil:
		text, _ := checklistText(raw.Checklist)
		return text
	case raw.PaidMedia != nil:
		return "⭐ Paid media"
	case raw.Dice != nil:
		return raw.Dice.Emoji + " " + strconv.Itoa(raw.Dice.Value)
	case raw.Game != nil:
		return "🎮 " + raw.Game.Title
	case raw.Invoice != nil:
		return "🧾 " + raw.Invoice.Title + " — " + invoiceAmount(raw.Invoice.TotalAmount, raw.Invoice.Currency) + " " + raw.Invoice.Currency
	case raw.Story != nil:
		return "📖 Story"
	}
	return ""
}

// checklistText writes a checklist as a title and a task list, and returns the
// formatting of its parts at their place in that text.
func checklistText(c *Checklist) (string, []MessageEntity) {
	var b strings.Builder
	var entities []MessageEntity
	units := 0 // written so far, in UTF-16
	write := func(s string, formats []MessageEntity) {
		for _, e := range formats {
			e.Offset += units
			entities = append(entities, e)
		}
		b.WriteString(s)
		units += len(utf16.Encode([]rune(s)))
	}
	write("☑️ ", nil)
	write(c.Title, c.TitleEntities)
	write("\n", nil)
	for _, task := range c.Tasks {
		box := "\n- [ ] "
		if task.CompletionDate != 0 {
			box = "\n- [x] "
		}
		write(box, nil)
		write(task.Text, task.TextEntities)
	}
	return b.String(), entities
}

func describeLocation(l *Location) string {
	return "📍 " + formatFloat(l.Latitude) + ", " + formatFloat(l.Longitude)
}

func formatFloat(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// invoiceAmount formats an amount given in the currency's smallest unit.
// Telegram's currency list has these at exponent 0 and 3, the rest at 2;
// XTR (Telegram Stars) counts whole Stars.
//
// See https://core.telegram.org/bots/payments/currencies.json
func invoiceAmount(amount int64, currency string) string {
	exponent := 2
	switch currency {
	case "CLP", "ISK", "JPY", "KRW", "PYG", "UGX", "VND", "XTR":
		exponent = 0
	case "BHD", "IQD", "JOD":
		exponent = 3
	}
	return strconv.FormatFloat(float64(amount)/math.Pow10(exponent), 'f', exponent, 64)
}

// messageAuthor returns who sent a message.
func (a *Adapter) messageAuthor(raw *Message) chat.Author {
	switch {
	case raw.SenderBusinessBot != nil:
		// An outgoing business message names the owner in from; the bot that
		// sent it is sender_business_bot.
		return a.author(raw.SenderBusinessBot)
	case raw.From != nil:
		return a.author(raw.From)
	case raw.SenderChat != nil:
		return chatAuthor(raw.SenderChat)
	}
	name := cmp.Or(chatName(&raw.Chat), strconv.FormatInt(raw.Chat.ID, 10))
	return chat.Author{UserID: strconv.FormatInt(raw.Chat.ID, 10), UserName: name, FullName: name, IsBot: chat.BotUnknown}
}

// author converts a Telegram user.
func (a *Adapter) author(u *User) chat.Author {
	id := strconv.FormatInt(u.ID, 10)
	isBot := chat.NotBot
	if u.IsBot {
		isBot = chat.Bot
	}
	full := strings.TrimSpace(u.FirstName + " " + u.LastName)
	return chat.Author{
		UserID:   id,
		UserName: cmp.Or(u.Username, u.FirstName, id),
		FullName: cmp.Or(full, u.Username, id),
		IsBot:    isBot,
		IsMe:     id == a.BotUserID(),
	}
}

// chatAuthor is the author of a message or reaction sent on behalf of a
// chat, such as a channel or an anonymous group admin.
func chatAuthor(c *Chat) chat.Author {
	name := cmp.Or(chatName(c), strconv.FormatInt(c.ID, 10))
	return chat.Author{UserID: "chat:" + strconv.FormatInt(c.ID, 10), UserName: name, FullName: name, IsBot: chat.BotUnknown}
}

// chatName is a chat's title, or a private chat's person's name.
func chatName(c *Chat) string {
	return cmp.Or(c.Title, strings.TrimSpace(c.FirstName+" "+c.LastName), c.Username)
}

// mentioned reports whether a message addresses the bot: an @mention of its
// username, a text mention of its user, a command addressed to it, and, with
// Config.MentionOnReply, a reply to one of its messages.
func (a *Adapter) mentioned(raw *Message, text string) bool {
	botID := a.BotUserID()
	if a.cfg.MentionOnReply && botID != "" && raw.ReplyToMessage != nil && raw.ReplyToMessage.From != nil &&
		strconv.FormatInt(raw.ReplyToMessage.From.ID, 10) == botID &&
		!repliesToTopic(raw) &&
		// The bot replying to itself does not address it.
		!(raw.From != nil && strconv.FormatInt(raw.From.ID, 10) == botID) {
		return true
	}
	if text == "" {
		return false
	}
	handle := "@" + strings.ToLower(a.UserName())
	for _, e := range messageEntities(raw) {
		switch e.Type {
		case "mention":
			if strings.ToLower(entityText(text, e)) == handle {
				return true
			}
		case "text_mention":
			if e.User != nil && botID != "" && strconv.FormatInt(e.User.ID, 10) == botID {
				return true
			}
		case "bot_command":
			if strings.HasSuffix(strings.ToLower(entityText(text, e)), handle) {
				return true
			}
		}
	}
	return a.mentionPattern().MatchString(text)
}

// repliesToTopic reports whether raw is a reply only in that it is in a forum
// topic: Telegram has every message there reply to the notice that the topic
// was created.
func repliesToTopic(raw *Message) bool {
	return raw.IsTopicMessage && raw.ReplyToMessage != nil && raw.ReplyToMessage.MessageID == raw.MessageThreadID
}

// mentionPattern matches "@username" not followed by a word character or
// hyphen. Go's regexp has no lookahead, so the pattern consumes the next
// character instead.
func (a *Adapter) mentionPattern() *regexp.Regexp {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mention == nil || a.mentionFor != a.userName {
		a.mention = regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(a.userName) + `(?:$|[^\w-])`)
		a.mentionFor = a.userName
	}
	return a.mention
}

// entityText returns the text an entity covers; offsets count UTF-16 code
// units.
func entityText(text string, e MessageEntity) string {
	units := utf16.Encode([]rune(text))
	start := min(max(e.Offset, 0), len(units))
	end := min(max(e.Offset+e.Length, start), len(units))
	return string(utf16.Decode(units[start:end]))
}

// attachments lists a message's files.
func (a *Adapter) attachments(raw *Message) []chat.Attachment {
	var out []chat.Attachment
	if n := len(raw.Photo); n > 0 {
		p := raw.Photo[n-1] // the largest size
		out = append(out, a.attachment(chat.AttachmentImage, p.File, "", "image/jpeg", p.Width, p.Height))
	}
	if v := raw.Video; v != nil {
		out = append(out, a.attachment(chat.AttachmentVideo, v.File, v.FileName, v.MIMEType, v.Width, v.Height))
	}
	if raw.PaidMedia != nil {
		for _, m := range raw.PaidMedia.Media {
			if live := m.LivePhoto; live != nil {
				// Its still image, as for a live photo that is free.
				m.Photo = live.Photo
				if len(live.Photo) == 0 {
					m.Video = &live.Media
				}
			}
			if n := len(m.Photo); n > 0 {
				p := m.Photo[n-1]
				out = append(out, a.attachment(chat.AttachmentImage, p.File, "", "image/jpeg", p.Width, p.Height))
			}
			if v := m.Video; v != nil {
				out = append(out, a.attachment(chat.AttachmentVideo, v.File, v.FileName, v.MIMEType, v.Width, v.Height))
			}
		}
	}
	if v := raw.Audio; v != nil {
		out = append(out, a.attachment(chat.AttachmentAudio, v.File, v.FileName, v.MIMEType, 0, 0))
	}
	if v := raw.Voice; v != nil {
		out = append(out, a.attachment(chat.AttachmentAudio, v.File, "", v.MIMEType, 0, 0))
	}
	// An animation also comes as a document, for old clients; it is the
	// same file.
	if v := raw.Document; v != nil && raw.Animation == nil {
		out = append(out, a.attachment(chat.AttachmentFile, v.File, v.FileName, v.MIMEType, 0, 0))
	}
	if v := raw.VideoNote; v != nil {
		out = append(out, a.attachment(chat.AttachmentVideo, v.File, "", "", v.Length, v.Length))
	}
	// An animation is Telegram's GIF: an MP4 without sound.
	if v := raw.Animation; v != nil {
		out = append(out, a.attachment(chat.AttachmentVideo, v.File, v.FileName, v.MIMEType, v.Width, v.Height))
	}
	if s := raw.Sticker; s != nil {
		// A still sticker is WebP; a video sticker WebM and an animated one
		// Lottie (TGS), neither of which is an image.
		kind, mimeType := chat.AttachmentImage, "image/webp"
		switch {
		case s.IsVideo:
			kind, mimeType = chat.AttachmentVideo, "video/webm"
		case s.IsAnimated:
			kind, mimeType = chat.AttachmentFile, "application/x-tgsticker"
		}
		out = append(out, a.attachment(kind, s.File, "", mimeType, s.Width, s.Height))
	}
	if raw.RichMessage != nil {
		for _, f := range richMedia(raw.RichMessage.Blocks, nil) {
			out = append(out, a.attachment(f.kind, f.file, f.name, f.mimeType, f.width, f.height))
		}
	}
	return out
}

func (a *Adapter) attachment(kind chat.AttachmentType, f File, name, mimeType string, width, height int) chat.Attachment {
	meta := map[string]string{"fileId": f.FileID}
	if f.FileUniqueID != "" {
		meta["fileUniqueId"] = f.FileUniqueID
	}
	att := chat.Attachment{
		Type:          kind,
		Name:          name,
		MIMEType:      mimeType,
		Size:          f.FileSize,
		Width:         width,
		Height:        height,
		FetchMetadata: meta,
	}
	return a.RehydrateAttachment(att)
}

// RehydrateAttachment implements chat.AttachmentRehydrater: it restores
// the download of a Telegram file from its file ID.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	id := att.FetchMetadata["fileId"]
	if id == "" {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.DownloadFile(ctx, id) }
	return att
}

// maxDownload is the most the adapter downloads. Telegram's own limit for bots
// is 20 MB: getFile refuses larger files.
const maxDownload = 25 << 20

// DownloadFile downloads a file by its file ID. Files over the 20 MB that
// Telegram lets bots download return ErrFileTooLarge.
//
// See https://core.telegram.org/bots/api#getfile
func (a *Adapter) DownloadFile(ctx context.Context, fileID string) (io.ReadCloser, error) {
	var f File
	if err := a.call(ctx, "getFile", map[string]any{"file_id": fileID}, &f); fileTooBig(err) {
		return nil, fmt.Errorf("%w: file %s: %w", ErrFileTooLarge, fileID, err)
	} else if err != nil {
		return nil, err
	}
	if f.FilePath == "" {
		return nil, fmt.Errorf("telegram: file %s has no download path", fileID)
	}
	if f.FileSize > maxDownload {
		return nil, fmt.Errorf("%w: file %s", ErrFileTooLarge, fileID)
	}
	token, err := a.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.api+"/file/bot"+token+"/"+f.FilePath, nil)
	if err != nil {
		return nil, fmt.Errorf("telegram: downloading file %s: %w", fileID, unwrapURLError(err))
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "telegram", Op: "download file " + fileID, Err: unwrapURLError(err)}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "telegram", Op: "download file " + fileID, StatusCode: resp.StatusCode}
	}
	if resp.ContentLength > maxDownload {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: file %s", ErrFileTooLarge, fileID)
	}
	return &limitedBody{r: io.LimitReader(resp.Body, maxDownload+1), c: resp.Body, id: fileID}, nil
}

// limitedBody fails a download that runs past maxDownload.
type limitedBody struct {
	r    io.Reader
	c    io.Closer
	id   string
	read int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.read += int64(n)
	if b.read > maxDownload {
		return n, fmt.Errorf("%w: file %s", ErrFileTooLarge, b.id)
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.c.Close() }
