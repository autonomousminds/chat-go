package notion

import (
	"encoding/json"
	"time"
)

// RawMessage is the Raw of every Notion message, in the TypeScript SDK's
// JSON form.
type RawMessage struct {
	Comment Comment `json:"comment"`
	// Event is the webhook event that delivered the comment, if any.
	Event  *WebhookEvent `json:"event,omitempty"`
	PageID string        `json:"pageId"`
}

// Comment is a Notion comment.
//
// See https://developers.notion.com/reference/comment-object.
type Comment struct {
	Object         string        `json:"object,omitempty"`
	ID             string        `json:"id"`
	Parent         Parent        `json:"parent"`
	DiscussionID   string        `json:"discussion_id"`
	CreatedTime    time.Time     `json:"created_time"`
	LastEditedTime time.Time     `json:"last_edited_time"`
	CreatedBy      CommentAuthor `json:"created_by"`
	RichText       []RichText    `json:"rich_text"`
	DisplayName    *struct {
		Type         string `json:"type"`
		ResolvedName string `json:"resolved_name,omitempty"`
	} `json:"display_name,omitempty"`
	Attachments []CommentAttachment `json:"attachments,omitempty"`
}

// Parent is what a comment or block is on: a page or a block.
type Parent struct {
	// Type is "page_id" or "block_id" (or, for a block, "workspace" and
	// others).
	Type    string `json:"type"`
	PageID  string `json:"page_id,omitempty"`
	BlockID string `json:"block_id,omitempty"`
}

// CommentAuthor is who wrote a comment.
type CommentAuthor struct {
	Object string `json:"object,omitempty"`
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	// Type is "person" or "bot", when Notion says.
	Type string `json:"type,omitempty"`
}

// CommentAttachment is a file attached to a comment.
type CommentAttachment struct {
	// Category is "image", "audio", "video" or "productivity".
	Category string `json:"category"`
	File     struct {
		URL        string `json:"url"`
		ExpiryTime string `json:"expiry_time"`
	} `json:"file"`
}

// RichText is a span of Notion rich text.
type RichText struct {
	// Type is "text", "mention" or "equation".
	Type        string      `json:"type"`
	PlainText   string      `json:"plain_text"`
	Href        string      `json:"href,omitempty"`
	Annotations Annotations `json:"annotations"`
	Text        *struct {
		Content string `json:"content"`
		Link    *struct {
			URL string `json:"url"`
		} `json:"link,omitempty"`
	} `json:"text,omitempty"`
	Equation *struct {
		Expression string `json:"expression"`
	} `json:"equation,omitempty"`
	// Mention is the mentioned user, page, date and so on.
	Mention json.RawMessage `json:"mention,omitempty"`
}

// Annotations are the styles of a RichText span.
type Annotations struct {
	Bold          bool   `json:"bold"`
	Italic        bool   `json:"italic"`
	Strikethrough bool   `json:"strikethrough"`
	Underline     bool   `json:"underline"`
	Code          bool   `json:"code"`
	Color         string `json:"color,omitempty"`
}

// WebhookEvent is a Notion webhook event.
//
// See https://developers.notion.com/reference/webhooks-events-delivery.
type WebhookEvent struct {
	ID             string `json:"id"`
	Type           string `json:"type"`
	Timestamp      string `json:"timestamp,omitempty"`
	WorkspaceID    string `json:"workspace_id,omitempty"`
	WorkspaceName  string `json:"workspace_name,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	IntegrationID  string `json:"integration_id,omitempty"`
	AttemptNumber  int    `json:"attempt_number,omitempty"`
	Entity         struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"entity"`
	Authors []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"authors,omitempty"`
	Data *struct {
		PageID string `json:"page_id,omitempty"`
		Parent *struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"parent,omitempty"`
	} `json:"data,omitempty"`
}

// byBot reports whether the event names userID as a bot or an agent. The
// creator of a comment is given by ID only, so the event is the one place
// that says. e may be nil.
func (e *WebhookEvent) byBot(userID string) bool {
	if e == nil || userID == "" {
		return false
	}
	for _, author := range e.Authors {
		if author.ID == userID {
			return author.Type == "bot" || author.Type == "agent"
		}
	}
	return false
}

// commentList is a page of GET /comments.
type commentList struct {
	Results    []Comment `json:"results"`
	HasMore    bool      `json:"has_more"`
	NextCursor string    `json:"next_cursor"`
}

// block is the part of a block object the adapter reads.
type block struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Parent Parent `json:"parent"`
}

// fileUpload is a Notion file upload.
type fileUpload struct {
	ID string `json:"id"`
	// Status is "pending", "uploaded", "expired" or "failed".
	Status string `json:"status"`
}
