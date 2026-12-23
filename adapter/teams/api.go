package teams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/insist"
	"github.com/autonomousminds/chat-go/internal/oneshot"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// defaultServiceURL is the global Teams Bot Connector endpoint, for
// conversations whose own service URL is not known.
const defaultServiceURL = "https://smba.trafficmanager.net/teams"

// sendActivity posts an activity to the thread's conversation and returns
// the new activity's ID.
func (a *Adapter) sendActivity(ctx context.Context, t ThreadID, activity Object) (string, error) {
	activity["from"] = Object{"id": a.cfg.AppID, "role": "bot"}
	conv := Object{"id": t.ConversationID}
	if t.ConversationType != "" {
		conv["conversationType"] = t.ConversationType
	}
	activity["conversation"] = conv
	var res struct {
		ID string `json:"id"`
	}
	err := a.connector(ctx, "send", http.MethodPost, t.ServiceURL, "/v3/conversations/"+url.PathEscape(t.ConversationID)+"/activities", activity, &res)
	return res.ID, err
}

// updateActivity replaces a sent activity.
func (a *Adapter) updateActivity(ctx context.Context, t ThreadID, activityID string, activity Object) error {
	activity["id"] = activityID
	return a.connector(ctx, "update", http.MethodPut, t.ServiceURL, activityPath(t, activityID), activity, nil)
}

// deleteActivity deletes a sent activity.
func (a *Adapter) deleteActivity(ctx context.Context, t ThreadID, activityID string) error {
	return a.connector(ctx, "delete", http.MethodDelete, t.ServiceURL, activityPath(t, activityID), nil, nil)
}

// setReaction adds or removes the bot's reaction to an activity.
func (a *Adapter) setReaction(ctx context.Context, t ThreadID, activityID, reaction string, add bool) error {
	method, op := http.MethodPut, "addReaction"
	if !add {
		method, op = http.MethodDelete, "removeReaction"
	}
	return a.connector(ctx, op, method, t.ServiceURL, activityPath(t, activityID)+"/reactions/"+url.PathEscape(reaction), nil, nil)
}

// createConversation starts a one-to-one conversation with a user and
// returns its ID.
func (a *Adapter) createConversation(ctx context.Context, serviceURL, userID, tenantID string) (string, error) {
	body := Object{
		"isGroup":     false,
		"bot":         Object{"id": a.cfg.AppID, "name": a.UserName()},
		"members":     []Object{{"id": userID, "name": "", "role": "user"}},
		"tenantId":    tenantID,
		"channelData": Object{"tenant": Object{"id": tenantID}},
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := a.connector(ctx, "openDM", http.MethodPost, serviceURL, "/v3/conversations", body, &res); err != nil {
		return "", err
	}
	if res.ID == "" {
		return "", &chat.PlatformError{Adapter: "teams", Op: "openDM", Err: errors.New("no conversation ID returned")}
	}
	return res.ID, nil
}

// connector calls the Bot Connector API at the conversation's service URL,
// or at Config.APIURL when set. It waits out rate limits, and makes a call that
// is to be repeated again.
func (a *Adapter) connector(ctx context.Context, op, method, serviceURL, path string, body, out any) error {
	call := func() error {
		return retry.Do(ctx, func(ctx context.Context) error {
			return a.connectorOnce(ctx, op, method, serviceURL, path, body, out)
		})
	}
	if oneshot.Is(ctx) {
		return call()
	}
	return insist.Persist(ctx, a.sleep, isToBeRepeated, call)
}

// isToBeRepeated reports whether err is one of the errors, apart from rate
// limits, after which Microsoft tells bots to make the call again, although
// Teams may have done its part before a gateway failed.
//
// See https://learn.microsoft.com/microsoftteams/platform/bots/how-to/rate-limit
func isToBeRepeated(err error) bool {
	pe, ok := errors.AsType[*chat.PlatformError](err)
	return ok && (pe.StatusCode == http.StatusPreconditionFailed || pe.StatusCode == http.StatusBadGateway || pe.StatusCode == http.StatusGatewayTimeout)
}

func (a *Adapter) connectorOnce(ctx context.Context, op, method, serviceURL, path string, body, out any) error {
	base := a.cfg.APIURL
	if base == "" {
		base = serviceURL
	}
	if base == "" {
		base = defaultServiceURL
	}
	token, err := a.tokens.token(ctx, a.cloud.BotScope)
	if err != nil {
		return err
	}
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return &chat.PlatformError{Adapter: "teams", Op: op, Err: err}
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "teams", Op: op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "teams", Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode/100 != 2 {
		return responseError(op, resp, data)
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "teams", Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	return nil
}

// responseError turns a failed Bot Connector response into an error: a
// *chat.RateLimitError for 429, else a *chat.PlatformError with the error
// code and message from the body.
func responseError(op string, resp *http.Response, data []byte) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &body) // the body may not be JSON; the status still tells
	perr := &chat.PlatformError{Adapter: "teams", Op: op, Code: body.Error.Code, StatusCode: resp.StatusCode}
	if body.Error.Message != "" {
		perr.Err = errors.New(body.Error.Message)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &chat.RateLimitError{RetryAfter: retry.After(resp.Header.Get("Retry-After"), time.Now()), Err: perr}
	}
	return perr
}

func activityPath(t ThreadID, activityID string) string {
	return "/v3/conversations/" + url.PathEscape(t.ConversationID) + "/activities/" + url.PathEscape(activityID)
}

// maxResponseSize caps how much of a response is read.
const maxResponseSize = 8 << 20
