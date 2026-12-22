package linear

import (
	"cmp"
	"encoding/json"
	"time"
)

// RawMessage is the Raw of every Linear message, in the TypeScript SDK's
// JSON form.
type RawMessage struct {
	// Kind is "comment" or, in an agent session, "agent_session_comment".
	Kind           string      `json:"kind"`
	Comment        CommentData `json:"comment"`
	OrganizationID string      `json:"organizationId"`
	// AgentSessionID is the agent session of an "agent_session_comment".
	AgentSessionID string `json:"agentSessionId,omitempty"`
	// AgentSessionPromptContext is the context Linear gives the agent with
	// a session's first prompt: the issue, the comment thread and guidance,
	// formatted for a model.
	AgentSessionPromptContext string `json:"agentSessionPromptContext,omitempty"`
}

// Raw message kinds.
const (
	kindComment      = "comment"
	kindSessionEntry = "agent_session_comment"
)

// CommentData is a comment, or an agent activity shown as one.
type CommentData struct {
	ID      string `json:"id"`
	Body    string `json:"body"`
	IssueID string `json:"issueId"`
	// ParentID is the top-level comment a reply belongs to.
	ParentID  string    `json:"parentId,omitempty"`
	User      Actor     `json:"user"`
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt is when the body was last edited, or CreatedAt.
	UpdatedAt time.Time `json:"updatedAt"`
	URL       string    `json:"url,omitempty"`
}

// Actor is the author of a comment.
type Actor struct {
	// Type is "user" or "bot".
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	FullName    string `json:"fullName"`
	Email       string `json:"email,omitempty"`
	AvatarURL   string `json:"avatarUrl,omitempty"`
}

// Comment is a comment as the GraphQL API returns it, with the fields of
// commentFields.
type Comment struct {
	ID        string     `json:"id"`
	Body      string     `json:"body"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	EditedAt  *time.Time `json:"editedAt"`
	URL       string     `json:"url"`
	Issue     *idRef     `json:"issue"`
	Parent    *idRef     `json:"parent"`
	// User wrote the comment. It is nil when an app or an external user did,
	// or when the account was deleted.
	User     *User     `json:"user"`
	BotActor *BotActor `json:"botActor"`
	// ExternalUser wrote the comment in an integration such as Slack.
	ExternalUser *User `json:"externalUser"`
}

// commentFields selects a Comment.
const commentFields = `fragment CommentFields on Comment {
  id body createdAt updatedAt editedAt url
  issue { id } parent { id }
  user { id name displayName email avatarUrl app }
  botActor { id name userDisplayName avatarUrl }
  externalUser { id name displayName email avatarUrl }
}`

func (c *Comment) issueID() string { return c.Issue.id() }

func (c *Comment) parentID() string { return c.Parent.id() }

// User is a Linear user.
type User struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Email       string `json:"email"`
	AvatarURL   string `json:"avatarUrl"`
	// App is whether the user is an app, such as an agent.
	App bool `json:"app"`
}

// userFields selects a User.
const userFields = `fragment UserFields on User { id name displayName email avatarUrl app }`

// BotActor is the app or integration that wrote a comment without a user.
type BotActor struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	UserDisplayName string `json:"userDisplayName"`
	AvatarURL       string `json:"avatarUrl"`
}

// Issue is a Linear issue.
type Issue struct {
	ID         string `json:"id"`
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	URL        string `json:"url"`
}

// AgentActivity is an entry in an agent session, with the fields of
// activityFields.
type AgentActivity struct {
	ID            string          `json:"id"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	SourceComment *Comment        `json:"sourceComment"`
	User          *User           `json:"user"`
	Content       ActivityContent `json:"content"`
}

func (act *AgentActivity) commentID() string {
	if act.SourceComment == nil {
		return ""
	}
	return act.SourceComment.ID
}

// activityFields selects an AgentActivity.
const activityFields = `fragment ActivityFields on AgentActivity {
  id createdAt updatedAt
  sourceComment { ...CommentFields }
  user { ...UserFields }
  content {
    __typename
    ... on AgentActivityPromptContent { body }
    ... on AgentActivityResponseContent { body }
    ... on AgentActivityThoughtContent { body }
    ... on AgentActivityElicitationContent { body }
    ... on AgentActivityErrorContent { body }
    ... on AgentActivityActionContent { action parameter result }
  }
}`

// ActivityContent is what an agent activity says.
type ActivityContent struct {
	// Typename is the GraphQL type, such as "AgentActivityPromptContent".
	Typename  string `json:"__typename"`
	Body      string `json:"body"`
	Action    string `json:"action"`
	Parameter string `json:"parameter"`
	Result    string `json:"result"`
}

// isPrompt reports whether a user wrote the activity.
func (c ActivityContent) isPrompt() bool { return c.Typename == "AgentActivityPromptContent" }

// text is the activity as one comment body.
func (c ActivityContent) text() string {
	if c.Typename != "AgentActivityActionContent" {
		return c.Body
	}
	text := cmp.Or(trim(c.Action), "Action")
	if p := trim(c.Parameter); p != "" {
		text += ": " + p
	}
	if r := trim(c.Result); r != "" {
		text += "\n" + r
	}
	return text
}

// activityContent is the content of an activity the bot creates.
type activityContent map[string]string

// bodyContent is the content of a thought, response or error activity.
func bodyContent(typ, body string) activityContent {
	return activityContent{"type": typ, "body": body}
}

// actionContent is the content of an action activity.
func actionContent(action, result string) activityContent {
	c := activityContent{"type": "action", "action": action, "parameter": ""}
	if result != "" {
		c["result"] = result
	}
	return c
}

// pageInfo is a GraphQL connection's paging state.
type pageInfo struct {
	HasNextPage     bool   `json:"hasNextPage"`
	HasPreviousPage bool   `json:"hasPreviousPage"`
	EndCursor       string `json:"endCursor"`
}

type idRef struct {
	ID string `json:"id"`
}

func (r *idRef) id() string {
	if r == nil {
		return ""
	}
	return r.ID
}

// webhookEnvelope holds the fields every webhook has.
type webhookEnvelope struct {
	Type           string `json:"type"`
	Action         string `json:"action"`
	OrganizationID string `json:"organizationId"`
	// WebhookTimestamp is when Linear sent the webhook, in Unix
	// milliseconds.
	WebhookTimestamp int64 `json:"webhookTimestamp"`
}

// commentEvent is a Comment webhook.
type commentEvent struct {
	Action         string    `json:"action"`
	CreatedAt      time.Time `json:"createdAt"`
	OrganizationID string    `json:"organizationId"`
	URL            string    `json:"url"`
	Data           struct {
		ID        string       `json:"id"`
		Body      *string      `json:"body"`
		IssueID   string       `json:"issueId"`
		ParentID  string       `json:"parentId"`
		UserID    string       `json:"userId"`
		User      *webhookUser `json:"user"`
		CreatedAt time.Time    `json:"createdAt"`
		UpdatedAt time.Time    `json:"updatedAt"`
		EditedAt  *time.Time   `json:"editedAt"`
	} `json:"data"`
	// UpdatedFrom holds the previous values of the fields an update
	// changed. A field set to null was null before.
	UpdatedFrom map[string]json.RawMessage `json:"updatedFrom"`
}

// webhookUser is a user as webhooks describe one.
type webhookUser struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Email     string `json:"email"`
	AvatarURL string `json:"avatarUrl"`
	// URL is the user's profile, which ends in their display name.
	URL string `json:"url"`
}

// sessionEvent is an AgentSessionEvent webhook.
type sessionEvent struct {
	Action         string    `json:"action"`
	CreatedAt      time.Time `json:"createdAt"`
	OrganizationID string    `json:"organizationId"`
	PromptContext  string    `json:"promptContext"`
	AgentSession   struct {
		ID        string `json:"id"`
		AppUserID string `json:"appUserId"`
		IssueID   string `json:"issueId"`
		Issue     *idRef `json:"issue"`
		Comment   *struct {
			ID   string `json:"id"`
			Body string `json:"body"`
		} `json:"comment"`
		Creator *webhookUser `json:"creator"`
		URL     string       `json:"url"`
	} `json:"agentSession"`
	AgentActivity *struct {
		ID              string `json:"id"`
		SourceCommentID string `json:"sourceCommentId"`
		// Signal is "stop" when the user asks the agent to stop.
		Signal    string    `json:"signal"`
		CreatedAt time.Time `json:"createdAt"`
		Content   struct {
			Body string `json:"body"`
		} `json:"content"`
		User webhookUser `json:"user"`
	} `json:"agentActivity"`
}

// reactionEvent is a Reaction webhook.
type reactionEvent struct {
	Action string `json:"action"`
	Data   struct {
		ID        string       `json:"id"`
		Emoji     string       `json:"emoji"`
		CommentID string       `json:"commentId"`
		UserID    string       `json:"userId"`
		User      *webhookUser `json:"user"`
		// ExternalUserID is set in place of UserID when the reaction came
		// from an integration such as Slack.
		ExternalUserID string `json:"externalUserId"`
	} `json:"data"`
}
