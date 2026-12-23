package teams

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/card"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/markdown"
)

// PostMessage posts a message to the thread. Files are sent inline, which
// Teams supports only for PNG, JPEG and GIF images of up to 1 MB and 1024
// pixels a side; any other file gives an error wrapping chat.ErrNotSupported.
// A card is sent as an Adaptive Card.
func (a *Adapter) PostMessage(ctx context.Context, threadID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	activity, err := a.messageActivity(ctx, m)
	if err != nil {
		return nil, err
	}
	id, err := a.sendActivity(ctx, t, activity)
	if err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: id, ThreadID: threadID, Raw: activity}, nil
}

// PostChannelMessage posts a message to a channel as the first message of
// a new thread, or to a chat.
func (a *Adapter) PostChannelMessage(ctx context.Context, channelID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(channelID)
	if err != nil {
		return nil, err
	}
	t.ConversationID = baseConversationID(t.ConversationID)
	activity, err := a.messageActivity(ctx, m)
	if err != nil {
		return nil, err
	}
	id, err := a.sendActivity(ctx, t, activity)
	if err != nil {
		return nil, err
	}
	threadID := channelID
	if id != "" && t.isChannel() {
		thread := t
		thread.ConversationID += ";messageid=" + id
		threadID = thread.String()
	}
	return &chat.SentMessage{ID: id, ThreadID: threadID, Raw: activity}, nil
}

// EditMessage replaces a message the bot posted. An update replaces the
// attachments too, so m must have the files and images the message keeps.
func (a *Adapter) EditMessage(ctx context.Context, threadID, messageID string, m chat.PostableMessage) (*chat.SentMessage, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	activity, err := a.messageActivity(ctx, m)
	if err != nil {
		return nil, err
	}
	if err := a.updateActivity(ctx, t, messageID, activity); err != nil {
		return nil, err
	}
	return &chat.SentMessage{ID: messageID, ThreadID: threadID, Raw: activity}, nil
}

// DeleteMessage deletes a message the bot posted.
func (a *Adapter) DeleteMessage(ctx context.Context, threadID, messageID string) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.deleteActivity(ctx, t, messageID)
}

// AddReaction adds the bot's reaction to a message.
func (a *Adapter) AddReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.setReaction(ctx, t, messageID, a.reactionType(e), true)
}

// RemoveReaction removes the bot's reaction from a message.
func (a *Adapter) RemoveReaction(ctx context.Context, threadID, messageID string, e chat.Emoji) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	return a.setReaction(ctx, t, messageID, a.reactionType(e), false)
}

// StartTyping shows the typing indicator. Teams has no status line.
func (a *Adapter) StartTyping(ctx context.Context, threadID string, _ chat.TypingOptions) error {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return err
	}
	// An indicator that comes late is of no use.
	_, err = a.sendActivity(oneshot.Context(ctx), t, Object{"type": "typing"})
	return err
}

// OpenDM opens a one-to-one chat with a user. Teams needs the user's
// tenant, which the adapter learns when the user writes to the bot; for a
// user who has not, a single-tenant app uses its own tenant, and other apps
// call OpenDMWith.
func (a *Adapter) OpenDM(ctx context.Context, userID string) (string, error) {
	return a.OpenDMWith(ctx, userID, DMOptions{})
}

// DMOptions says where to open a one-to-one chat with a user the bot may
// not have met.
type DMOptions struct {
	// TenantID is the user's Microsoft Entra tenant. Empty means the tenant
	// learnt from the user's messages, else the app's own.
	TenantID string
	// ServiceURL is the Bot Connector service of the user's region. Empty
	// means the one learnt from the user's messages, else the cloud's
	// global endpoint, Cloud.ServiceURL.
	ServiceURL string
}

// OpenDMWith opens a one-to-one chat with a user, by the user's Teams ID
// ("29:…") or Microsoft Entra object ID, in the tenant and region opts
// names. It needs no earlier message from the user, provided the app is
// installed for them.
func (a *Adapter) OpenDMWith(ctx context.Context, userID string, opts DMOptions) (string, error) {
	host, err := a.hostOf()
	if err != nil {
		return "", err
	}
	serviceURL, tenantID := opts.ServiceURL, opts.TenantID
	if serviceURL == "" {
		if serviceURL, err = stateString(ctx, host.State(), serviceURLKey(userID)); err != nil {
			return "", err
		}
	}
	if tenantID == "" {
		if tenantID, err = stateString(ctx, host.State(), tenantKey(userID)); err != nil {
			return "", err
		}
	}
	tenantID = cmp.Or(tenantID, a.cfg.AppTenantID)
	if tenantID == "" {
		return "", fmt.Errorf("teams: opening a DM with %s: the user's tenant is unknown; pass it in DMOptions", userID)
	}
	serviceURL = cmp.Or(serviceURL, a.cloud.ServiceURL, a.cfg.APIURL)
	if serviceURL == "" {
		return "", fmt.Errorf("teams: opening a DM with %s: the service URL is unknown; pass it in DMOptions", userID)
	}
	id, err := a.createConversation(ctx, serviceURL, userID, tenantID)
	if err != nil {
		return "", err
	}
	return ThreadID{ConversationID: id, ServiceURL: serviceURL, ConversationType: Personal}.String(), nil
}

// FetchMessages is not supported yet: Teams keeps message history in
// Microsoft Graph.
func (a *Adapter) FetchMessages(context.Context, string, chat.FetchOptions) (*chat.MessagePage, error) {
	return nil, chat.NotSupported("teams", "fetching messages")
}

// FetchThread describes a thread from its ID.
func (a *Adapter) FetchThread(_ context.Context, threadID string) (*chat.ThreadInfo, error) {
	t, err := DecodeThreadID(threadID)
	if err != nil {
		return nil, err
	}
	channelID, err := a.ChannelID(threadID)
	if err != nil {
		return nil, err
	}
	return &chat.ThreadInfo{
		ID:        threadID,
		ChannelID: channelID,
		IsDM:      t.isPersonal(),
		Metadata:  map[string]any{"conversationId": t.ConversationID, "serviceUrl": t.ServiceURL},
	}, nil
}

// messageActivity builds the message activity for m, with its files inline.
func (a *Adapter) messageActivity(ctx context.Context, m chat.PostableMessage) (Object, error) {
	activity := Object{"type": "message"}
	var attachments []Object
	switch b := m.Body.(type) {
	case chat.NativeBody:
		ac, ok := b.Message.(Object)
		if !ok {
			return nil, fmt.Errorf("teams: a Native message is %T, not a teams.Object Adaptive Card: %w", b.Message, chat.ErrNotSupported)
		}
		attachments = append(attachments, Object{"contentType": adaptiveCardType, "content": ac})
		setIf(activity, "summary", b.FallbackText)
	case chat.CardBody:
		ac, err := CardToAdaptiveCard(b.Card, a.emoji)
		if err != nil {
			return nil, err
		}
		attachments = append(attachments, Object{"contentType": adaptiveCardType, "content": ac})
		setIf(activity, "summary", cmp.Or(b.FallbackText, cardSummary(b.Card, a.emoji)))
	default:
		activity["text"] = a.renderText(m)
		activity["textFormat"] = "markdown"
	}
	existing, err := outboundAttachments(ctx, m.Attachments)
	if err != nil {
		return nil, err
	}
	attachments = append(attachments, existing...)
	files, err := fileAttachments(m.Files)
	if err != nil {
		return nil, err
	}
	attachments = append(attachments, files...)
	if len(attachments) > 0 {
		activity["attachments"] = attachments
	}
	if m.AIGenerated {
		activity["entities"] = []Object{aiGeneratedEntity()}
	}
	if m.FeedbackButtons {
		activity["channelData"] = Object{"feedbackLoop": Object{"type": "default"}}
	}
	return activity, nil
}

// renderText renders a text message in Teams' Markdown.
func (a *Adapter) renderText(m chat.PostableMessage) string {
	var text string
	switch b := m.Body.(type) {
	case chat.MarkdownBody:
		text = renderMarkdown(markdown.Parse(string(b)))
	case chat.ASTBody:
		text = renderMarkdown(b.Root)
	case chat.TextBody:
		text = string(b)
	case chat.CardBody, chat.NativeBody: // not text
	}
	return unicodeEmoji(text, a.emoji)
}

// aiGeneratedEntity is the message entity that labels a message as AI
// generated.
func aiGeneratedEntity() Object {
	return Object{
		"type":           "https://schema.org/Message",
		"@type":          "Message",
		"@context":       "https://schema.org",
		"@id":            "",
		"additionalType": []string{"AIGeneratedContent"},
	}
}

// reactionType returns the Teams reaction for an emoji: Teams' own ID where
// it is known to differ from the emoji's name, else the name. The emoji may also
// be a character, such as "✅", or a Slack shortcode.
func (a *Adapter) reactionType(e chat.Emoji) string {
	if r, ok := teamsReactions[e]; ok {
		return r
	}
	name := a.emoji.FromSlack(string(a.emoji.FromUnicode(string(e))))
	return cmp.Or(teamsReactions[name], string(name))
}

// teamsReactions are the Teams IDs of emoji that Teams calls otherwise.
//
// See https://learn.microsoft.com/microsoftteams/platform/agents-in-teams/teams-reactions-reference
// and, for objects and symbols, the list of Teams' emoji at
// https://gist.github.com/Woyken/00ce4c6f3d6ca5e9e28a0ce95236464f
var teamsReactions = map[chat.Emoji]string{
	chat.EmojiArrowDown:    "2b07_downwardsblackarrow",
	chat.EmojiArrowLeft:    "2b05_leftwardsblackarrow",
	chat.EmojiArrowRight:   "27a1_blackrightwardsarrow",
	chat.EmojiArrowUp:      "2b06_upwardsblackarrow",
	chat.EmojiBalloon:      "1f388_balloon",
	chat.EmojiBlackCircle:  "26ab_mediumblackcircle",
	chat.EmojiBlueCircle:   "1f535_largebluecircle",
	chat.EmojiBoom:         "1f4a5_collisionsymbol",
	chat.EmojiCalendar:     "1f4c5_calendar",
	chat.EmojiChartDown:    "1f4c9_chartwithdownwardstrend",
	chat.EmojiChartUp:      "1f4c8_chartwithupwardstrend",
	chat.EmojiCheck:        "2705_whiteheavycheckmark",
	chat.EmojiClipboard:    "1f4cb_clipboard",
	chat.EmojiClock:        "1f550_oneoclock",
	chat.EmojiCloud:        "2601_cloud",
	chat.EmojiConfetti:     "1f38a_confettiball",
	chat.EmojiCry:          "loudlycrying",
	chat.EmojiEmail:        "1f4e7_email",
	chat.EmojiExclamation:  "2757_heavyexclamationmarksymbol",
	chat.EmojiEyes:         "1f440_eyes",
	chat.EmojiFile:         "1f4c4_pagefacingup",
	chat.EmojiFolder:       "1f4c1_filefolder",
	chat.EmojiGear:         "2699_gear",
	chat.EmojiGreenCircle:  "1f7e2_greencircle",
	chat.EmojiGrimace:      "1f62c_grimacingface",
	chat.EmojiHammer:       "1f528_hammer",
	chat.EmojiHourglass:    "231b_hourglassdone",
	chat.EmojiHug:          "1f917_huggingface",
	chat.EmojiHundred:      "1f4af_hundredpointssymbol",
	chat.EmojiInbox:        "1f4e5_inboxtray",
	chat.EmojiInfo:         "2139_informationsource",
	chat.EmojiKey:          "1f511_key",
	chat.EmojiLightbulb:    "idea",
	chat.EmojiLightning:    "26a1_highvoltagesign",
	chat.EmojiLink:         "1f517_linksymbol",
	chat.EmojiLock:         "1f512_locked",
	chat.EmojiLoveEyes:     "hearteyes",
	chat.EmojiMedal:        "goldmedal",
	chat.EmojiMegaphone:    "1f4e2_publicaddressloudspeaker",
	chat.EmojiMemo:         "1f4dd_memo",
	chat.EmojiMindBlown:    "1f92f_explodinghead",
	chat.EmojiNeutral:      "speechless",
	chat.EmojiOkHand:       "ok",
	chat.EmojiOutbox:       "1f4e4_outboxtray",
	chat.EmojiPackage:      "1f4e6_package",
	chat.EmojiPin:          "1f4cc_pushpin",
	chat.EmojiPizza:        "pizzaslice",
	chat.EmojiPointDown:    "pointdownindex",
	chat.EmojiPointLeft:    "pointleftindex",
	chat.EmojiPointRight:   "pointrightindex",
	chat.EmojiPointUp:      "1f446_backhandindexpointingup",
	chat.EmojiPray:         "praying",
	chat.EmojiQuestion:     "2753_blackquestionmarkornament",
	chat.EmojiRaisedHands:  "handsinair",
	chat.EmojiRedCircle:    "1f534_largeredcircle",
	chat.EmojiRefresh:      "1f504_refresh",
	chat.EmojiRocket:       "launch",
	chat.EmojiRollingEyes:  "dull",
	chat.EmojiSick:         "1f922_nauseatedface",
	chat.EmojiSleeping:     "sleepingface",
	chat.EmojiSnow:         "snowflake",
	chat.EmojiSparkles:     "2728_sparkles",
	chat.EmojiSpeechBubble: "speechbubble",
	chat.EmojiStop:         "stopsign",
	chat.EmojiSun:          "2600_sunwithrays",
	chat.EmojiThinking:     "think",
	chat.EmojiThumbsDown:   "no",
	chat.EmojiThumbsUp:     "like",
	chat.EmojiUnlock:       "1f513_unlocked",
	chat.EmojiWarning:      "26a0_warningsign",
	chat.EmojiWave:         "1f44b_wavinghand",
	chat.EmojiWhiteCircle:  "26aa_mediumwhitecircle",
	chat.EmojiWorried:      "worry",
	chat.EmojiWrench:       "1f527_wrench",
	chat.EmojiX:            "274c_crossmark",
	chat.EmojiYellowCircle: "1f7e1_yellowcircle",
	chat.EmojiZany:         "1f92a_zanyface",
}

// otherReactions are further Teams IDs of the same emoji.
var otherReactions = map[string]chat.Emoji{
	"clappinghands": chat.EmojiClap,
	"cry":           chat.EmojiSad, // the face with one tear
	"cwl":           chat.EmojiLaugh,
	"hi":            chat.EmojiWave,
	"smileeyes":     chat.EmojiSmile,
	"yes":           chat.EmojiThumbsUp,
}

// reactionEmoji returns the emoji of a Teams reaction, the reverse of
// reactionType. Most of Teams' reaction IDs are the emoji's code points and
// a name, such as "1f525_fire", with "-tone3" after it for a skin tone.
func (a *Adapter) reactionEmoji(reaction string) chat.Emoji {
	reaction, _, _ = strings.Cut(reaction, "-tone")
	for e, r := range teamsReactions {
		if r == reaction {
			return e
		}
	}
	if e, ok := otherReactions[reaction]; ok {
		return e
	}
	var char strings.Builder
	parts := strings.Split(reaction, "_")
	for _, p := range parts[:len(parts)-1] {
		code, err := strconv.ParseUint(p, 16, 32)
		if err != nil || len(p) < 4 || code > unicode.MaxRune {
			break
		}
		char.WriteRune(rune(code))
	}
	if char.Len() > 0 {
		// The ID leaves out the selector that asks for a colored emoji.
		for _, s := range []string{char.String(), char.String() + "\ufe0f"} {
			if e := a.emoji.FromUnicode(s); string(e) != s {
				return e
			}
		}
	}
	return a.emoji.FromTeams(reaction)
}

// OpenModal opens a dialog for a dialog button press. triggerID is the
// press the dialog answers; the dialog must open within
// Config.DialogOpenTimeout of it.
func (a *Adapter) OpenModal(_ context.Context, triggerID string, m *card.Modal, contextID string) (string, error) {
	v, ok := a.dialogs.LoadAndDelete(triggerID)
	if !ok {
		return "", errors.New("teams: a dialog can only open once, in answer to a dialog button and before it times out")
	}
	v.(chan openedDialog) <- openedDialog{modal: m, contextID: contextID}
	return contextID, nil
}

// openedDialog is a dialog a handler opened for a dialog button.
type openedDialog struct {
	modal     *card.Modal
	contextID string
}
