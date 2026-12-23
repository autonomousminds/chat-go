package chat

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Emoji is a reaction or inline emoji, named in the SDK's own vocabulary
// ("thumbs_up") rather than any one platform's. Adapters translate names to
// and from their platform with an EmojiResolver.
//
// Emoji's String method returns a placeholder that adapters replace with the
// platform's form when a message is posted, so emoji can go straight into
// text:
//
//	thread.Post(ctx, chat.Text(fmt.Sprintf("%v Shipped!", chat.EmojiRocket)))
//	// Slack: ":rocket: Shipped!"  Teams: "🚀 Shipped!"
type Emoji string

// String returns the placeholder "{{emoji:name}}".
func (e Emoji) String() string { return "{{emoji:" + string(e) + "}}" }

// Well-known emoji. Every adapter can send and recognise these.
const (
	EmojiThumbsUp     Emoji = "thumbs_up"
	EmojiThumbsDown   Emoji = "thumbs_down"
	EmojiClap         Emoji = "clap"
	EmojiWave         Emoji = "wave"
	EmojiPray         Emoji = "pray"
	EmojiMuscle       Emoji = "muscle"
	EmojiOkHand       Emoji = "ok_hand"
	EmojiPointUp      Emoji = "point_up"
	EmojiPointDown    Emoji = "point_down"
	EmojiPointLeft    Emoji = "point_left"
	EmojiPointRight   Emoji = "point_right"
	EmojiRaisedHands  Emoji = "raised_hands"
	EmojiShrug        Emoji = "shrug"
	EmojiFacepalm     Emoji = "facepalm"
	EmojiHeart        Emoji = "heart"
	EmojiSmile        Emoji = "smile"
	EmojiLaugh        Emoji = "laugh"
	EmojiThinking     Emoji = "thinking"
	EmojiSad          Emoji = "sad"
	EmojiCry          Emoji = "cry"
	EmojiAngry        Emoji = "angry"
	EmojiLoveEyes     Emoji = "love_eyes"
	EmojiCool         Emoji = "cool"
	EmojiWink         Emoji = "wink"
	EmojiSurprised    Emoji = "surprised"
	EmojiWorried      Emoji = "worried"
	EmojiConfused     Emoji = "confused"
	EmojiNeutral      Emoji = "neutral"
	EmojiSleeping     Emoji = "sleeping"
	EmojiSick         Emoji = "sick"
	EmojiMindBlown    Emoji = "mind_blown"
	EmojiRelieved     Emoji = "relieved"
	EmojiGrimace      Emoji = "grimace"
	EmojiRollingEyes  Emoji = "rolling_eyes"
	EmojiHug          Emoji = "hug"
	EmojiZany         Emoji = "zany"
	EmojiCheck        Emoji = "check"
	EmojiX            Emoji = "x"
	EmojiQuestion     Emoji = "question"
	EmojiExclamation  Emoji = "exclamation"
	EmojiWarning      Emoji = "warning"
	EmojiStop         Emoji = "stop"
	EmojiInfo         Emoji = "info"
	EmojiHundred      Emoji = "100"
	EmojiFire         Emoji = "fire"
	EmojiStar         Emoji = "star"
	EmojiSparkles     Emoji = "sparkles"
	EmojiLightning    Emoji = "lightning"
	EmojiBoom         Emoji = "boom"
	EmojiEyes         Emoji = "eyes"
	EmojiGreenCircle  Emoji = "green_circle"
	EmojiYellowCircle Emoji = "yellow_circle"
	EmojiRedCircle    Emoji = "red_circle"
	EmojiBlueCircle   Emoji = "blue_circle"
	EmojiWhiteCircle  Emoji = "white_circle"
	EmojiBlackCircle  Emoji = "black_circle"
	EmojiRocket       Emoji = "rocket"
	EmojiParty        Emoji = "party"
	EmojiConfetti     Emoji = "confetti"
	EmojiBalloon      Emoji = "balloon"
	EmojiGift         Emoji = "gift"
	EmojiTrophy       Emoji = "trophy"
	EmojiMedal        Emoji = "medal"
	EmojiLightbulb    Emoji = "lightbulb"
	EmojiGear         Emoji = "gear"
	EmojiWrench       Emoji = "wrench"
	EmojiHammer       Emoji = "hammer"
	EmojiBug          Emoji = "bug"
	EmojiLink         Emoji = "link"
	EmojiLock         Emoji = "lock"
	EmojiUnlock       Emoji = "unlock"
	EmojiKey          Emoji = "key"
	EmojiPin          Emoji = "pin"
	EmojiMemo         Emoji = "memo"
	EmojiClipboard    Emoji = "clipboard"
	EmojiCalendar     Emoji = "calendar"
	EmojiClock        Emoji = "clock"
	EmojiHourglass    Emoji = "hourglass"
	EmojiBell         Emoji = "bell"
	EmojiMegaphone    Emoji = "megaphone"
	EmojiSpeechBubble Emoji = "speech_bubble"
	EmojiEmail        Emoji = "email"
	EmojiInbox        Emoji = "inbox"
	EmojiOutbox       Emoji = "outbox"
	EmojiPackage      Emoji = "package"
	EmojiFolder       Emoji = "folder"
	EmojiFile         Emoji = "file"
	EmojiChartUp      Emoji = "chart_up"
	EmojiChartDown    Emoji = "chart_down"
	EmojiCoffee       Emoji = "coffee"
	EmojiPizza        Emoji = "pizza"
	EmojiBeer         Emoji = "beer"
	EmojiArrowUp      Emoji = "arrow_up"
	EmojiArrowDown    Emoji = "arrow_down"
	EmojiArrowLeft    Emoji = "arrow_left"
	EmojiArrowRight   Emoji = "arrow_right"
	EmojiRefresh      Emoji = "refresh"
	EmojiSun          Emoji = "sun"
	EmojiCloud        Emoji = "cloud"
	EmojiRain         Emoji = "rain"
	EmojiSnow         Emoji = "snow"
	EmojiRainbow      Emoji = "rainbow"
)

// EmojiFormats is how one emoji is written on each platform family. The first
// entry of each list is used when sending; all are recognised when receiving.
type EmojiFormats struct {
	// Slack lists Slack shortcodes without colons, such as "+1".
	Slack []string
	// Unicode lists Unicode forms, used by Google Chat, Teams, Discord,
	// WhatsApp and most other platforms.
	Unicode []string
}

// An EmojiResolver translates emoji between the SDK's names and each
// platform's. The zero value is not usable; call NewEmojiResolver.
//
// An EmojiResolver is immutable and safe for concurrent use.
type EmojiResolver struct {
	formats     map[Emoji]EmojiFormats
	fromSlack   map[string]Emoji
	fromUnicode map[string]Emoji
	fromBare    map[string]Emoji // fromUnicode, by withoutSelector
	// slackOf and unicodeOf translate the forms in sameEmoji that custom
	// entries leave alone; unicodeOf also has the custom names, as written.
	// The characters are without a selector.
	slackOf   map[string]string
	unicodeOf map[string]string
}

// NewEmojiResolver returns a resolver for the well-known emoji plus custom,
// whose entries add to or replace the well-known ones. A form that several
// entries have stands for a custom one, and of those for the last by name.
func NewEmojiResolver(custom map[Emoji]EmojiFormats) *EmojiResolver {
	r := &EmojiResolver{
		formats:     make(map[Emoji]EmojiFormats, len(wellKnownEmoji)+len(custom)),
		fromSlack:   make(map[string]Emoji),
		fromUnicode: make(map[string]Emoji),
		fromBare:    make(map[string]Emoji),
		slackOf:     make(map[string]string),
		unicodeOf:   make(map[string]string),
	}
	for _, e := range sameEmoji {
		r.slackOf[withoutSelector(e.unicode)] = e.slack
		r.unicodeOf[e.slack] = e.unicode
	}
	for _, e := range wellKnownEmoji {
		if _, replaced := custom[e.name]; !replaced {
			r.add(e.name, EmojiFormats{Slack: e.slack, Unicode: e.unicode})
		}
	}
	for name, f := range custom {
		delete(r.unicodeOf, string(name))
		if len(f.Unicode) > 0 {
			r.unicodeOf[string(name)] = f.Unicode[0]
		}
	}
	for _, name := range slices.Sorted(maps.Keys(custom)) {
		r.add(name, custom[name])
		for _, s := range custom[name].Slack {
			delete(r.unicodeOf, strings.ToLower(s))
		}
		for _, u := range custom[name].Unicode {
			delete(r.slackOf, withoutSelector(u))
		}
	}
	return r
}

// add makes f the formats of name, before others that have the same forms.
func (r *EmojiResolver) add(name Emoji, f EmojiFormats) {
	r.formats[name] = f
	for _, s := range f.Slack {
		r.fromSlack[strings.ToLower(s)] = name
	}
	for _, u := range f.Unicode {
		r.fromUnicode[u] = name
		r.fromBare[withoutSelector(u)] = name
	}
}

// FromSlack returns the emoji for a Slack shortcode, with or without colons.
// A skin tone, as in "+1::skin-tone-3", is dropped unless the shortcode is
// mapped with it. A shortcode with no mapping is its own Emoji, without the
// colons and the skin tone.
func (r *EmojiResolver) FromSlack(code string) Emoji {
	name := strings.ToLower(strings.Trim(code, ":"))
	if e, ok := r.fromSlack[name]; ok {
		return e
	}
	name, _, _ = strings.Cut(name, "::skin-tone-")
	if e, ok := r.fromSlack[name]; ok {
		return e
	}
	return Emoji(toneless(strings.Trim(code, ":")))
}

// FromUnicode returns the emoji for a Unicode character. A skin tone is
// dropped unless the character is mapped with it, and the selector that asks
// for a coloured emoji (U+FE0F) may be missing. A character with no mapping
// is its own Emoji, without the skin tone.
func (r *EmojiResolver) FromUnicode(char string) Emoji {
	if e, ok := r.fromUnicode[char]; ok {
		return e
	}
	bare := withoutSelector(char)
	for _, form := range []string{bare, withoutTone(bare)} {
		if e, ok := r.fromBare[form]; ok {
			return e
		}
	}
	return Emoji(toneless(char))
}

// FromTeams returns the emoji for a Microsoft Teams reaction type such as
// "like".
func (r *EmojiResolver) FromTeams(reaction string) Emoji {
	switch reaction {
	case "like":
		return EmojiThumbsUp
	case "heart", "laugh", "surprised", "sad", "angry":
		return Emoji(reaction)
	}
	return Emoji(reaction)
}

// Slack returns e's Slack shortcode, without colons. A name that has no mapping
// as written is looked up in lower case, and e may also be a Unicode character,
// such as "👍"; an emoji with no mapping is returned as it is.
func (r *EmojiResolver) Slack(e Emoji) string {
	f, ok := r.lookup(e)
	if !ok {
		if s, ok := r.slackOf[withoutSelector(string(e))]; ok {
			return s
		}
		f = r.formats[r.FromUnicode(string(e))]
	}
	if len(f.Slack) > 0 {
		return f.Slack[0]
	}
	return string(e)
}

// Unicode returns e as a Unicode character. A name that has no mapping as
// written is looked up in lower case, and e may also be a Slack shortcode, such
// as "white_check_mark" or ":+1:"; an emoji with no mapping is returned as it is.
func (r *EmojiResolver) Unicode(e Emoji) string {
	f, ok := r.lookup(e)
	if !ok {
		name := strings.Trim(string(e), ":")
		for _, name := range []string{name, strings.ToLower(name)} {
			if u, ok := r.unicodeOf[name]; ok {
				return u
			}
		}
		f = r.formats[r.FromSlack(string(e))]
	}
	if len(f.Unicode) > 0 {
		return f.Unicode[0]
	}
	return string(e)
}

func (r *EmojiResolver) lookup(e Emoji) (EmojiFormats, bool) {
	f, ok := r.formats[e]
	if !ok {
		f, ok = r.formats[Emoji(strings.ToLower(string(e)))]
	}
	return f, ok
}

// Matches reports whether raw, in Slack or Unicode form, is the emoji e.
func (r *EmojiResolver) Matches(raw string, e Emoji) bool {
	f, ok := r.formats[e]
	if !ok {
		return raw == string(e) || toneless(strings.Trim(raw, ":")) == string(e)
	}
	cleaned := strings.ToLower(strings.Trim(raw, ":"))
	for _, s := range f.Slack {
		if s = strings.ToLower(s); s == cleaned || s == toneless(cleaned) {
			return true
		}
	}
	bare := withoutSelector(raw)
	for _, u := range f.Unicode {
		if u = withoutSelector(u); u == bare || u == withoutTone(bare) {
			return true
		}
	}
	return false
}

// ReplaceEmojiPlaceholders replaces every "{{emoji:name}}" placeholder in text
// with render(name), the name as it is written. Adapters call it with their resolver's Slack or Unicode
// method, or a function of their own.
func ReplaceEmojiPlaceholders(text string, render func(Emoji) string) string {
	return emojiPlaceholder.ReplaceAllStringFunc(text, func(m string) string {
		return render(Emoji(m[len("{{emoji:") : len(m)-2]))
	})
}

// emojiPlaceholder matches what Emoji.String returns, also for an emoji that
// goes by the platform's own name, such as "party-parrot".
var emojiPlaceholder = regexp.MustCompile(`(?i)\{\{emoji:[^{}\s]+\}\}`)

// withoutSelector returns an emoji without U+FE0F, which asks for its coloured
// form and which platforms leave out as they like.
func withoutSelector(char string) string { return strings.ReplaceAll(char, "\uFE0F", "") }

// toneless returns an emoji in Slack or Unicode form without its skin tone. A
// skin tone by itself stays as it is.
func toneless(raw string) string {
	name, _, _ := strings.Cut(raw, "::skin-tone-")
	return cmp.Or(withoutTone(name), raw)
}

func withoutTone(char string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0x1F3FB && r <= 0x1F3FF {
			return -1
		}
		return r
	}, char)
}

// sameEmoji pairs the Slack shortcodes and characters that are the same emoji,
// but not the first form of the well-known one that they stand for: 🥳 is a
// "party", which is sent as 🎉.
var sameEmoji = [...]struct{ slack, unicode string }{
	{"blush", "😊"},
	{"date", "📅"},
	{"heavy_check_mark", "✔️"},
	{"heavy_multiplication_x", "✖️"},
	{"hourglass_flowing_sand", "⏳"},
	{"joy", "😂"},
	{"laughing", "😆"},
	{"loudspeaker", "📢"},
	{"partying_face", "🥳"},
	{"point_up_2", "👆"},
	{"slightly_smiling_face", "🙂"},
	{"white_frowning_face", "☹️"},
}

var wellKnownEmoji = [...]struct {
	name    Emoji
	slack   []string
	unicode []string
}{
	// Reactions & Gestures
	{EmojiThumbsUp, []string{"+1", "thumbsup"}, []string{"👍"}},
	{EmojiThumbsDown, []string{"-1", "thumbsdown"}, []string{"👎"}},
	{EmojiClap, []string{"clap"}, []string{"👏"}},
	{EmojiWave, []string{"wave"}, []string{"👋"}},
	{EmojiPray, []string{"pray"}, []string{"🙏"}},
	{EmojiMuscle, []string{"muscle"}, []string{"💪"}},
	{EmojiOkHand, []string{"ok_hand"}, []string{"👌"}},
	{EmojiPointUp, []string{"point_up"}, []string{"👆"}},
	{EmojiPointDown, []string{"point_down"}, []string{"👇"}},
	{EmojiPointLeft, []string{"point_left"}, []string{"👈"}},
	{EmojiPointRight, []string{"point_right"}, []string{"👉"}},
	{EmojiRaisedHands, []string{"raised_hands"}, []string{"🙌"}},
	{EmojiShrug, []string{"shrug"}, []string{"🤷"}},
	{EmojiFacepalm, []string{"facepalm"}, []string{"🤦"}},
	// Emotions & Faces
	{EmojiHeart, []string{"heart"}, []string{"❤️", "❤"}},
	{EmojiSmile, []string{"smile", "slightly_smiling_face"}, []string{"😊"}},
	{EmojiLaugh, []string{"laughing", "satisfied", "joy"}, []string{"😂", "😆"}},
	{EmojiThinking, []string{"thinking_face"}, []string{"🤔"}},
	{EmojiSad, []string{"cry", "sad", "white_frowning_face"}, []string{"😢"}},
	{EmojiCry, []string{"sob"}, []string{"😭"}},
	{EmojiAngry, []string{"angry"}, []string{"😠"}},
	{EmojiLoveEyes, []string{"heart_eyes"}, []string{"😍"}},
	{EmojiCool, []string{"sunglasses"}, []string{"😎"}},
	{EmojiWink, []string{"wink"}, []string{"😉"}},
	{EmojiSurprised, []string{"open_mouth"}, []string{"😮"}},
	{EmojiWorried, []string{"worried"}, []string{"😟"}},
	{EmojiConfused, []string{"confused"}, []string{"😕"}},
	{EmojiNeutral, []string{"neutral_face"}, []string{"😐"}},
	{EmojiSleeping, []string{"sleeping"}, []string{"😴"}},
	{EmojiSick, []string{"nauseated_face"}, []string{"🤢"}},
	{EmojiMindBlown, []string{"exploding_head"}, []string{"🤯"}},
	{EmojiRelieved, []string{"relieved"}, []string{"😌"}},
	{EmojiGrimace, []string{"grimacing"}, []string{"😬"}},
	{EmojiRollingEyes, []string{"rolling_eyes"}, []string{"🙄"}},
	{EmojiHug, []string{"hugging_face"}, []string{"🤗"}},
	{EmojiZany, []string{"zany_face"}, []string{"🤪"}},
	// Status & Symbols
	{EmojiCheck, []string{"white_check_mark", "heavy_check_mark"}, []string{"✅", "✔️"}},
	{EmojiX, []string{"x", "heavy_multiplication_x"}, []string{"❌", "✖️"}},
	{EmojiQuestion, []string{"question"}, []string{"❓", "?"}},
	{EmojiExclamation, []string{"exclamation"}, []string{"❗"}},
	{EmojiWarning, []string{"warning"}, []string{"⚠️"}},
	{EmojiStop, []string{"octagonal_sign"}, []string{"🛑"}},
	{EmojiInfo, []string{"information_source"}, []string{"ℹ️"}},
	{EmojiHundred, []string{"100"}, []string{"💯"}},
	{EmojiFire, []string{"fire"}, []string{"🔥"}},
	{EmojiStar, []string{"star"}, []string{"⭐"}},
	{EmojiSparkles, []string{"sparkles"}, []string{"✨"}},
	{EmojiLightning, []string{"zap"}, []string{"⚡"}},
	{EmojiBoom, []string{"boom"}, []string{"💥"}},
	{EmojiEyes, []string{"eyes"}, []string{"👀"}},
	// Status Indicators (colored circles)
	{EmojiGreenCircle, []string{"large_green_circle"}, []string{"🟢"}},
	{EmojiYellowCircle, []string{"large_yellow_circle"}, []string{"🟡"}},
	{EmojiRedCircle, []string{"red_circle"}, []string{"🔴"}},
	{EmojiBlueCircle, []string{"large_blue_circle"}, []string{"🔵"}},
	{EmojiWhiteCircle, []string{"white_circle"}, []string{"⚪"}},
	{EmojiBlackCircle, []string{"black_circle"}, []string{"⚫"}},
	// Objects & Tools
	{EmojiRocket, []string{"rocket"}, []string{"🚀"}},
	{EmojiParty, []string{"tada", "partying_face"}, []string{"🎉", "🥳"}},
	{EmojiConfetti, []string{"confetti_ball"}, []string{"🎊"}},
	{EmojiBalloon, []string{"balloon"}, []string{"🎈"}},
	{EmojiGift, []string{"gift"}, []string{"🎁"}},
	{EmojiTrophy, []string{"trophy"}, []string{"🏆"}},
	{EmojiMedal, []string{"first_place_medal"}, []string{"🥇"}},
	{EmojiLightbulb, []string{"bulb"}, []string{"💡"}},
	{EmojiGear, []string{"gear"}, []string{"⚙️"}},
	{EmojiWrench, []string{"wrench"}, []string{"🔧"}},
	{EmojiHammer, []string{"hammer"}, []string{"🔨"}},
	{EmojiBug, []string{"bug"}, []string{"🐛"}},
	{EmojiLink, []string{"link"}, []string{"🔗"}},
	{EmojiLock, []string{"lock"}, []string{"🔒"}},
	{EmojiUnlock, []string{"unlock"}, []string{"🔓"}},
	{EmojiKey, []string{"key"}, []string{"🔑"}},
	{EmojiPin, []string{"pushpin"}, []string{"📌"}},
	{EmojiMemo, []string{"memo"}, []string{"📝"}},
	{EmojiClipboard, []string{"clipboard"}, []string{"📋"}},
	{EmojiCalendar, []string{"calendar"}, []string{"📅"}},
	{EmojiClock, []string{"clock1"}, []string{"🕐"}},
	{EmojiHourglass, []string{"hourglass"}, []string{"⏳"}},
	{EmojiBell, []string{"bell"}, []string{"🔔"}},
	{EmojiMegaphone, []string{"mega"}, []string{"📢"}},
	{EmojiSpeechBubble, []string{"speech_balloon"}, []string{"💬"}},
	{EmojiEmail, []string{"email"}, []string{"📧"}},
	{EmojiInbox, []string{"inbox_tray"}, []string{"📥"}},
	{EmojiOutbox, []string{"outbox_tray"}, []string{"📤"}},
	{EmojiPackage, []string{"package"}, []string{"📦"}},
	{EmojiFolder, []string{"file_folder"}, []string{"📁"}},
	{EmojiFile, []string{"page_facing_up"}, []string{"📄"}},
	{EmojiChartUp, []string{"chart_with_upwards_trend"}, []string{"📈"}},
	{EmojiChartDown, []string{"chart_with_downwards_trend"}, []string{"📉"}},
	{EmojiCoffee, []string{"coffee"}, []string{"☕"}},
	{EmojiPizza, []string{"pizza"}, []string{"🍕"}},
	{EmojiBeer, []string{"beer"}, []string{"🍺"}},
	// Arrows & Directions
	{EmojiArrowUp, []string{"arrow_up"}, []string{"⬆️"}},
	{EmojiArrowDown, []string{"arrow_down"}, []string{"⬇️"}},
	{EmojiArrowLeft, []string{"arrow_left"}, []string{"⬅️"}},
	{EmojiArrowRight, []string{"arrow_right"}, []string{"➡️"}},
	{EmojiRefresh, []string{"arrows_counterclockwise"}, []string{"🔄"}},
	// Nature & Weather
	{EmojiSun, []string{"sunny"}, []string{"☀️"}},
	{EmojiCloud, []string{"cloud"}, []string{"☁️"}},
	{EmojiRain, []string{"rain_cloud"}, []string{"🌧️"}},
	{EmojiSnow, []string{"snowflake"}, []string{"❄️"}},
	{EmojiRainbow, []string{"rainbow"}, []string{"🌈"}},
}
