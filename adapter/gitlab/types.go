package gitlab

import (
	"encoding/json"
	"regexp"
	"time"
)

// User is a GitLab user.
type User struct {
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	Name        string `json:"name"`
	AvatarURL   string `json:"avatar_url,omitempty"`
	Email       string `json:"email,omitempty"`
	PublicEmail string `json:"public_email,omitempty"`
	Bot         bool   `json:"bot,omitempty"`
}

// projectBotUser matches the users of project and group access tokens,
// which webhook payloads don't flag as bots.
var projectBotUser = regexp.MustCompile(`^(project|group)_\d+_bot`)

// isBot reports whether u is a bot user or an access token's user.
func (u User) isBot() bool { return u.Bot || projectBotUser.MatchString(u.Username) }

// Note is a comment on a merge request or issue.
type Note struct {
	ID           int64  `json:"id"`
	Body         string `json:"body"`
	Author       User   `json:"author"`
	CreatedAt    Time   `json:"created_at"`
	UpdatedAt    Time   `json:"updated_at"`
	System       bool   `json:"system"`
	Type         string `json:"type,omitempty"` // "DiscussionNote", "DiffNote" or ""
	Internal     bool   `json:"internal,omitempty"`
	Confidential bool   `json:"confidential,omitempty"`
	DiscussionID string `json:"discussion_id,omitempty"`
	NoteableType string `json:"noteable_type,omitempty"`
	NoteableIID  int64  `json:"noteable_iid,omitempty"`
}

// private reports whether a note must not be repeated in public: an
// internal note or a confidential one.
func (n Note) private() bool { return n.Internal || n.Confidential }

// Discussion is a thread of notes.
type Discussion struct {
	ID             string `json:"id"`
	IndividualNote bool   `json:"individual_note"`
	Notes          []Note `json:"notes"`
}

// AwardEmoji is an emoji reaction.
type AwardEmoji struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	User *User  `json:"user"`
}

// Noteable is a merge request or an issue.
type Noteable struct {
	ID          int64  `json:"id"`
	IID         int64  `json:"iid"`
	ProjectID   int64  `json:"project_id"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	State       string `json:"state"`
	WebURL      string `json:"web_url"`
	Author      User   `json:"author"`
	CreatedAt   Time   `json:"created_at"`
	UpdatedAt   Time   `json:"updated_at"`
	References  *struct {
		Short string `json:"short,omitempty"`
		Full  string `json:"full,omitempty"`
	} `json:"references,omitempty"`
}

// Project is a GitLab project.
type Project struct {
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	PathWithNamespace string `json:"path_with_namespace"`
	Description       string `json:"description,omitempty"`
	Visibility        string `json:"visibility,omitempty"`
	DefaultBranch     string `json:"default_branch,omitempty"`
	OpenIssuesCount   int    `json:"open_issues_count,omitempty"`
	WebURL            string `json:"web_url"`
}

// RawMessage is the Raw of a GitLab message. Its JSON matches the
// TypeScript SDK's.
type RawMessage struct {
	Note         Note   `json:"note"`
	ProjectID    int64  `json:"projectId"`
	NoteableType string `json:"noteableType"` // "merge_request" or "issue"
	NoteableIID  int64  `json:"noteableIid"`
	DiscussionID string `json:"discussionId,omitempty"`
}

// webhookPayload holds the fields of the Note Hook and Emoji Hook events.
//
// See https://docs.gitlab.com/user/project/integrations/webhook_events/
type webhookPayload struct {
	ObjectKind string `json:"object_kind"`
	EventType  string `json:"event_type"`
	ProjectID  int64  `json:"project_id"`
	Project    struct {
		ID int64 `json:"id"`
	} `json:"project"`
	User         User          `json:"user"`
	MergeRequest *webhookIssue `json:"merge_request"`
	Issue        *webhookIssue `json:"issue"`
	// ObjectAttributes is the note of a Note Hook; of an Emoji Hook, the
	// award, with the note it was given to in Note.
	ObjectAttributes struct {
		ID           int64  `json:"id"`
		Action       string `json:"action"`
		Note         string `json:"note"`
		CreatedAt    Time   `json:"created_at"`
		UpdatedAt    Time   `json:"updated_at"`
		System       bool   `json:"system"`
		Type         string `json:"type"`
		Internal     bool   `json:"internal"`
		Confidential bool   `json:"confidential"`
		DiscussionID string `json:"discussion_id"`
		NoteableType string `json:"noteable_type"`

		Name          string `json:"name"`
		AwardableType string `json:"awardable_type"`
	} `json:"object_attributes"`
	Note *struct {
		ID           int64  `json:"id"`
		Internal     bool   `json:"internal"`
		Confidential bool   `json:"confidential"`
		DiscussionID string `json:"discussion_id"`
		NoteableType string `json:"noteable_type"`
	} `json:"note"`
}

type webhookIssue struct {
	IID          int64 `json:"iid"`
	Confidential bool  `json:"confidential"`
}

func (p *webhookPayload) projectID() int64 {
	if p.ProjectID != 0 {
		return p.ProjectID
	}
	return p.Project.ID
}

// Time is a GitLab timestamp: RFC 3339, or as some webhook payloads send it,
// "2006-01-02 15:04:05 UTC", with an offset such as "+0100" in place of UTC
// from an instance set to another time zone.
type Time struct{ time.Time }

// UnmarshalJSON implements json.Unmarshaler.
func (t *Time) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if s == "" {
		t.Time = time.Time{}
		return nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05 UTC", "2006-01-02 15:04:05 -0700"} {
		if v, err := time.Parse(layout, s); err == nil {
			t.Time = v
			return nil
		}
	}
	v, err := time.Parse(time.RFC3339, s)
	t.Time = v
	return err
}

// MarshalJSON implements json.Marshaler, in RFC 3339.
func (t Time) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte(`""`), nil
	}
	return t.Time.MarshalJSON()
}
