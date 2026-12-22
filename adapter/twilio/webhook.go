package twilio

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/callback"
)

// maxRequestSize caps the size of a webhook body.
const maxRequestSize = 1 << 20

// ServeHTTP receives Twilio's messaging webhooks. It checks each request's
// X-Twilio-Signature, hands messages and button taps to the Chat, and
// answers with empty TwiML, so Twilio sends nothing itself.
//
// The Raw of a delivered message or action is the webhook's url.Values.
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	host, err := a.hostOf()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestSize))
	if err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return
	}
	ctx := r.Context()
	params, err := a.verify(r, body)
	if err != nil {
		host.Logger().WarnContext(ctx, "twilio: rejected webhook", "error", err)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	if err := a.dispatch(ctx, host, params); err != nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, "<Response></Response>") // the status is sent; a failed write has no one to tell
}

// Signature returns the X-Twilio-Signature of a request to webhookURL with
// the given form parameters (nil for a GET): the base64 HMAC-SHA1, keyed
// with the auth token, of the URL followed by each parameter's name and
// value in sorted order.
//
// See https://www.twilio.com/docs/usage/security#validating-requests
func Signature(authToken, webhookURL string, params url.Values) string {
	mac := hmac.New(sha1.New, []byte(authToken))
	_, _ = io.WriteString(mac, webhookURL) // a Hash never returns an error
	for _, name := range slices.Sorted(maps.Keys(params)) {
		values := slices.Clone(params[name])
		slices.Sort(values)
		for _, v := range slices.Compact(values) {
			_, _ = io.WriteString(mac, name+v)
		}
	}
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// verify checks the request's signature and returns its parameters.
func (a *Adapter) verify(r *http.Request, body []byte) (url.Values, error) {
	var params url.Values
	if r.Method == http.MethodGet {
		params = r.URL.Query()
	} else {
		var err error
		if params, err = url.ParseQuery(string(body)); err != nil {
			return nil, err
		}
	}
	if a.cfg.VerifyRequest != nil {
		if err := a.cfg.VerifyRequest(r, body); err != nil {
			return nil, errors.Join(chat.ErrUnauthorized, err)
		}
		return params, nil
	}
	signature := r.Header.Get("X-Twilio-Signature")
	if signature == "" {
		return nil, chat.ErrUnauthorized
	}
	signed := params
	if r.Method == http.MethodGet {
		signed = nil // a GET's parameters are in the signed URL
	}
	// Twilio signs some URLs with the port and others without it, so, as its
	// own SDKs do, either form is accepted.
	u := a.webhookURL(r)
	for _, candidate := range []string{u, togglePort(u)} {
		if hmac.Equal([]byte(Signature(a.cfg.AuthToken, candidate, signed)), []byte(signature)) {
			return params, nil
		}
	}
	return nil, chat.ErrUnauthorized
}

// webhookURL is the URL Twilio signed: Config.WebhookURL, or the request's
// own URL. A GET carries its parameters in the query, which Twilio signs
// too, so the request's query, as sent, replaces the configured one.
func (a *Adapter) webhookURL(r *http.Request) string {
	if a.cfg.WebhookURL != "" {
		if r.Method != http.MethodGet || r.URL.RawQuery == "" {
			return a.cfg.WebhookURL
		}
		base, _, _ := strings.Cut(a.cfg.WebhookURL, "?")
		return base + "?" + r.URL.RawQuery
	}
	scheme := "http"
	// Behind several proxies the header lists the client's scheme first.
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(proto), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + r.URL.RequestURI()
}

// togglePort returns u without its port, or with its scheme's default port
// when it has none. The rest of u is kept as it is, since it is signed.
func togglePort(u string) string {
	scheme, rest, ok := strings.Cut(u, "://")
	if !ok {
		return u
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	host, path := rest[:end], rest[end:]
	// A colon before "@" is in the credentials, and one before "]" in an IPv6
	// address.
	if i := strings.LastIndexByte(host, ':'); i > strings.LastIndexAny(host, "@]") {
		return scheme + "://" + host[:i] + path
	}
	port := ":80"
	if scheme == "https" {
		port = ":443"
	}
	return scheme + "://" + host + port + path
}

// dispatch hands a webhook to the Chat: a delivery status is only logged, a
// button tap becomes an action, and a message with text, media or a
// location becomes a message.
func (a *Adapter) dispatch(ctx context.Context, host chat.Host, p url.Values) error {
	from, to := p.Get("From"), p.Get("To")
	sid := cmp.Or(p.Get("MessageSid"), p.Get("SmsMessageSid"))
	// Inbound messages carry SmsStatus=received: the status's value, not its
	// presence, tells a delivery status from a message.
	if status := cmp.Or(p.Get("MessageStatus"), p.Get("SmsStatus")); status != "" && status != "received" && status != "receiving" {
		host.Logger().DebugContext(ctx, "twilio: status callback", "messageSid", sid, "status", status, "eventType", p.Get("EventType"))
		return nil
	}
	if from == "" || to == "" {
		host.Logger().DebugContext(ctx, "twilio: ignoring webhook without addresses", "messageSid", sid)
		return nil
	}
	t := ThreadID{
		Sender:    a.inboundSender(to, p.Get("MessagingServiceSid"), channelMetadataType(p.Get("ChannelMetadata"))),
		Recipient: from,
	}
	threadID := t.String()
	author := chat.Author{
		UserID:   from,
		UserName: from,
		FullName: cmp.Or(p.Get("ProfileName"), from), // WhatsApp sends the user's name
		IsBot:    chat.NotBot,
	}
	body := p.Get("Body")

	// Only taps of buttons this SDK made become actions, and taps without
	// a body; other quick replies arrive as messages, as before RCS.
	if payload := p.Get("ButtonPayload"); payload != "" && (callback.IsChat(payload) || body == "") {
		actionID, value, ok := callback.Decode(payload, "twilio_callback")
		if !ok {
			value = p.Get("ButtonText")
		}
		return host.ProcessAction(ctx, chat.ActionEvent{
			Adapter:    a,
			ThreadID:   threadID,
			MessageID:  cmp.Or(sid, "action:"+strconv.FormatInt(a.now().UnixMilli(), 10)),
			ActionID:   actionID,
			Value:      value,
			User:       author,
			Raw:        p,
			DeliveryID: sid,
		})
	}

	attachments := a.webhookAttachments(p)
	if body == "" && len(attachments) == 0 {
		host.Logger().DebugContext(ctx, "twilio: ignoring webhook without content", "messageSid", sid)
		return nil
	}
	return host.ProcessMessage(ctx, a, threadID, &chat.Message{
		ID:          cmp.Or(sid, "twilio:"+strconv.FormatInt(a.now().UnixMilli(), 10)),
		ThreadID:    threadID,
		Text:        plainBody(t, body),
		Formatted:   parseBody(t, body),
		Raw:         p,
		Author:      author,
		Metadata:    chat.MessageMetadata{DateSent: a.now().UTC()},
		Attachments: attachments,
	})
}

// webhookAttachments returns a message's media, downloaded on demand, and a
// shared location as a "geo:" URL with its details in FetchMetadata.
func (a *Adapter) webhookAttachments(p url.Values) []chat.Attachment {
	var out []chat.Attachment
	n, _ := strconv.Atoi(p.Get("NumMedia"))
	for i := range min(n, 10) { // Twilio sends at most 10
		idx := strconv.Itoa(i)
		if u := p.Get("MediaUrl" + idx); u != "" {
			out = append(out, a.mediaAttachment(media{URL: u, ContentType: p.Get("MediaContentType" + idx)}))
		}
	}
	if lat, lng := p.Get("Latitude"), p.Get("Longitude"); lat != "" && lng != "" {
		meta := map[string]string{"latitude": lat, "longitude": lng}
		if v := p.Get("Address"); v != "" {
			meta["address"] = v
		}
		if v := p.Get("Label"); v != "" {
			meta["label"] = v
		}
		out = append(out, chat.Attachment{Type: chat.AttachmentFile, URL: "geo:" + lat + "," + lng, FetchMetadata: meta})
	}
	return out
}

// media is a media file of a message.
type media struct {
	URL, ContentType string
}

func (a *Adapter) mediaAttachment(m media) chat.Attachment {
	return a.RehydrateAttachment(chat.Attachment{
		Type:          attachmentType(m.ContentType),
		URL:           m.URL,
		MIMEType:      m.ContentType,
		FetchMetadata: map[string]string{"twilioMediaUrl": m.URL},
	})
}

// RehydrateAttachment restores the download of a Twilio media attachment
// after the message was serialised. Other attachments, such as locations,
// are returned as they are.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	u := cmp.Or(att.FetchMetadata["twilioMediaUrl"], att.URL)
	if parsed, err := url.Parse(u); err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return att
	}
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) { return a.download(ctx, u) }
	return att
}

func attachmentType(contentType string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(contentType, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(contentType, "video/"):
		return chat.AttachmentVideo
	case strings.HasPrefix(contentType, "audio/"):
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

// channelMetadataType reads the type from a webhook's ChannelMetadata JSON.
func channelMetadataType(raw string) string {
	var meta struct {
		Type string `json:"type"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &meta) != nil {
		return ""
	}
	return meta.Type
}
