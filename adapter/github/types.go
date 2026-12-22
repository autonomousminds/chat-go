package github

import (
	"encoding/json"
	"time"
)

// User is a GitHub account.
type User struct {
	ID        int64  `json:"id"`
	Login     string `json:"login"`
	Type      string `json:"type,omitempty"` // "User", "Bot" or "Organization"
	AvatarURL string `json:"avatar_url,omitempty"`
	Name      string `json:"name,omitempty"`
	Email     string `json:"email,omitempty"`
}

// Repository is a GitHub repository.
type Repository struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	FullName        string `json:"full_name"`
	Owner           User   `json:"owner"`
	Description     string `json:"description,omitempty"`
	Visibility      string `json:"visibility,omitempty"`
	DefaultBranch   string `json:"default_branch,omitempty"`
	OpenIssuesCount int    `json:"open_issues_count,omitempty"`
}

// repositoryOf is a repository known only by its name, for a RawMessage.
func repositoryOf(owner, repo string) Repository {
	return Repository{Name: repo, FullName: owner + "/" + repo, Owner: User{Login: owner, Type: "User"}}
}

// Issue is a GitHub issue, or a pull request as the issues API returns it.
type Issue struct {
	ID          int64     `json:"id"`
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body,omitempty"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	User        *User     `json:"user"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request,omitempty"`
}

// PullRequest is a GitHub pull request.
type PullRequest struct {
	ID        int64     `json:"id"`
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body,omitempty"`
	State     string    `json:"state"`
	HTMLURL   string    `json:"html_url"`
	User      *User     `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Comment is an issue comment (on an issue or a pull request's
// conversation) or a pull request review comment (on a line of its diff).
// The review fields are empty for an issue comment.
type Comment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      *User     `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// IssueURL is the API URL of an issue comment's issue.
	IssueURL string `json:"issue_url,omitempty"`

	// InReplyToID is the root comment of the review thread a reply is in.
	InReplyToID      int64  `json:"in_reply_to_id,omitempty"`
	PullRequestURL   string `json:"pull_request_url,omitempty"`
	Path             string `json:"path,omitempty"`
	DiffHunk         string `json:"diff_hunk,omitempty"`
	CommitID         string `json:"commit_id,omitempty"`
	OriginalCommitID string `json:"original_commit_id,omitempty"`
	Line             int    `json:"line,omitempty"`
	OriginalLine     int    `json:"original_line,omitempty"`
	StartLine        int    `json:"start_line,omitempty"`
	Side             string `json:"side,omitempty"`
	StartSide        string `json:"start_side,omitempty"`
}

// RawMessage is the Raw of a GitHub message. Its JSON matches the
// TypeScript SDK's.
type RawMessage struct {
	// Type is "issue_comment" or "review_comment".
	Type string `json:"type"`
	// Issue is set for the opening message of an issue thread, whose
	// Comment is then a projection of the issue.
	Issue      *Issue     `json:"issue,omitempty"`
	Comment    Comment    `json:"comment"`
	Repository Repository `json:"repository"`
	// Number is the issue or pull request number.
	Number int `json:"prNumber"`
	// ThreadType is "pr" or "issue" for an issue comment.
	ThreadType string `json:"threadType,omitempty"`
}

// Raw message types.
const (
	rawIssueComment  = "issue_comment"
	rawReviewComment = "review_comment"
)

// Reaction is a reaction to a comment or issue.
type Reaction struct {
	ID      int64  `json:"id"`
	Content string `json:"content"`
	User    *User  `json:"user"`
}

// webhookPayload holds the fields of the webhook events the adapter
// handles: issues, issue_comment and pull_request_review_comment.
type webhookPayload struct {
	Action       string `json:"action"`
	Installation *struct {
		ID json.RawMessage `json:"id"`
	} `json:"installation"`
	Repository  *Repository  `json:"repository"`
	Sender      *User        `json:"sender"`
	Issue       *Issue       `json:"issue"`
	Comment     *Comment     `json:"comment"`
	PullRequest *PullRequest `json:"pull_request"`
}
