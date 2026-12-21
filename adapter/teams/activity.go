package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
)

// Activity is a Bot Framework activity as Teams sends it. It is the Raw
// value of the messages and events the adapter delivers.
type Activity struct {
	Type         string               `json:"type"`
	ID           string               `json:"id,omitempty"`
	Name         string               `json:"name,omitempty"`
	Action       string               `json:"action,omitempty"`
	Timestamp    string               `json:"timestamp,omitempty"`
	Locale       string               `json:"locale,omitempty"`
	ServiceURL   string               `json:"serviceUrl,omitempty"`
	ChannelID    string               `json:"channelId,omitempty"`
	From         Account              `json:"from"`
	Recipient    Account              `json:"recipient"`
	Conversation Conversation         `json:"conversation"`
	ReplyToID    string               `json:"replyToId,omitempty"`
	Text         string               `json:"text,omitempty"`
	TextFormat   string               `json:"textFormat,omitempty"`
	Attachments  []ActivityAttachment `json:"attachments,omitempty"`
	Entities     []Entity             `json:"entities,omitempty"`
	ChannelData  json.RawMessage      `json:"channelData,omitempty"`
	Value        json.RawMessage      `json:"value,omitempty"`

	ReactionsAdded   []Reaction `json:"reactionsAdded,omitempty"`
	ReactionsRemoved []Reaction `json:"reactionsRemoved,omitempty"`
	MembersAdded     []Account  `json:"membersAdded,omitempty"`
}

// Account is a user or bot in an activity.
type Account struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	AADObjectID string `json:"aadObjectId,omitempty"`
	Role        string `json:"role,omitempty"`
}

// Conversation is the conversation an activity belongs to.
type Conversation struct {
	ID               string `json:"id"`
	ConversationType string `json:"conversationType,omitempty"`
	TenantID         string `json:"tenantId,omitempty"`
	IsGroup          *bool  `json:"isGroup,omitempty"`
}

// ActivityAttachment is a file or card attached to an activity.
type ActivityAttachment struct {
	ContentType string          `json:"contentType"`
	ContentURL  string          `json:"contentUrl,omitempty"`
	Name        string          `json:"name,omitempty"`
	Content     json.RawMessage `json:"content,omitempty"`
}

// Entity is metadata on an activity, such as a mention.
type Entity struct {
	Type      string   `json:"type"`
	Mentioned *Account `json:"mentioned,omitempty"`
	Text      string   `json:"text,omitempty"`
}

// Reaction is a reaction added to or removed from a message.
type Reaction struct {
	Type string `json:"type"`
}

// channelData is the part of an activity's Teams channel data the adapter
// reads.
type channelData struct {
	EventType string `json:"eventType"`
	Team      *struct {
		ID         string `json:"id"`
		AADGroupID string `json:"aadGroupId"`
	} `json:"team"`
	Channel *struct {
		ID string `json:"id"`
	} `json:"channel"`
	Tenant *struct {
		ID string `json:"id"`
	} `json:"tenant"`
}

func (act *Activity) channelData() channelData {
	var cd channelData
	_ = json.Unmarshal(act.ChannelData, &cd) // absent or odd channel data reads as empty
	return cd
}

// threadID returns the ID of the thread the activity belongs to.
func (act *Activity) threadID() string {
	return ThreadID{
		ConversationID:   act.Conversation.ID,
		ServiceURL:       act.ServiceURL,
		ConversationType: act.conversationType(),
	}.String()
}

// conversationType returns the activity's conversation type, from the
// conversation, or else from whether it is a group and has a team.
func (act *Activity) conversationType() string {
	switch t := act.Conversation.ConversationType; t {
	case Personal, GroupChat, Channel:
		return t
	}
	if g := act.Conversation.IsGroup; g != nil {
		switch {
		case !*g:
			return Personal
		case act.channelData().Team != nil && act.channelData().Team.ID != "":
			return Channel
		default:
			return GroupChat
		}
	}
	return ""
}

// tenantID returns the activity's Entra tenant.
func (act *Activity) tenantID() string {
	if act.Conversation.TenantID != "" {
		return act.Conversation.TenantID
	}
	if t := act.channelData().Tenant; t != nil {
		return t.ID
	}
	return ""
}

// timestamp returns when the activity was sent, or now if it doesn't say.
func (act *Activity) timestamp() time.Time {
	if t, err := time.Parse(time.RFC3339Nano, act.Timestamp); err == nil {
		return t
	}
	return time.Now()
}

// download fetches a file sent with a message. The bot's token goes only
// to Bot Framework hosts; other links, such as SharePoint download URLs,
// carry their own authorization.
func (a *Adapter) download(ctx context.Context, fileURL string) (io.ReadCloser, error) {
	u, err := url.Parse(fileURL)
	if err != nil || u.Scheme != "https" {
		return nil, fmt.Errorf("teams: refusing to download %q", fileURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	if isBotFrameworkHost(u.Hostname()) {
		token, err := a.tokens.token(ctx, a.cloud.BotScope)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "teams", Op: "download", Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "teams", Op: "download", StatusCode: resp.StatusCode}
	}
	return resp.Body, nil
}

func isBotFrameworkHost(host string) bool {
	host = strings.ToLower(host)
	for _, suffix := range []string{".botframework.com", "smba.trafficmanager.net", ".botframework.us", ".botframework.azure.cn"} {
		if host == strings.TrimPrefix(suffix, ".") || strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// attachmentType classifies a file by its MIME type.
func attachmentType(mime string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(mime, "video/"):
		return chat.AttachmentVideo
	case strings.HasPrefix(mime, "audio/"):
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}
