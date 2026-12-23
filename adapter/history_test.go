package adapter_test

import (
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/adapter/notion"
	"github.com/autonomousminds/chat-go/adapter/twilio"
	"github.com/autonomousminds/chat-go/adapter/x"
	"github.com/autonomousminds/chat-go/state/memory"
)

// A long history is read to its end and in order, on the platforms that can
// list it in one direction only.
func TestLongHistories(t *testing.T) {
	const page = "11111111-1111-1111-1111-111111111111"
	for name, tt := range map[string]struct {
		thread string
		new    func(*http.Client) chat.Adapter
		list   func(messages int, r *http.Request) any
		id     func(n int) string
	}{
		"notion": {"notion:" + page, func(c *http.Client) chat.Adapter {
			return notion.New(notion.Config{Token: "t", VerificationToken: "v", UserName: "bot", HTTPClient: c, RequestsPerSecond: 1e6})
		}, notionComments, notionID},
		"twilio": {"twilio:%2B15550001:%2B15550002", func(c *http.Client) chat.Adapter {
			return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", PhoneNumber: "+15550001", HTTPClient: c})
		}, twilioMessages, messageID},
		"twilio messaging service": {"twilio:MG1:%2B15550002", func(c *http.Client) chat.Adapter {
			return twilio.New(twilio.Config{AccountSID: "AC1", AuthToken: "s", MessagingServiceSID: "MG1", HTTPClient: c})
		}, twilioMessages, messageID},
		"x": {"x:dm:111", func(c *http.Client) chat.Adapter {
			return x.New(x.Config{ConsumerSecret: "s", AccessToken: "t", UserID: "999", UserName: "bot", HTTPClient: c})
		}, xEvents, messageID},
	} {
		for _, messages := range []int{0, 1, 50, 100, 101, 2345} {
			t.Run(fmt.Sprint(name, " ", messages), func(t *testing.T) {
				a := tt.new(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					body, err := json.Marshal(tt.list(messages, r))
					if err != nil {
						return nil, err
					}
					resp := response(http.StatusOK, "application/json", string(body), nil)
					resp.Request = r
					return resp, nil
				})})
				c, err := chat.New(t.Context(), chat.Config{UserName: "bot", Adapters: []chat.Adapter{a}, State: memory.New()})
				if err != nil {
					t.Fatal(err)
				}
				th, err := c.Thread(tt.thread)
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				for n := range messages {
					want = append(want, tt.id(n))
				}
				if got := allIDs(t, th.AllMessages(t.Context())); !slices.Equal(got, want) {
					t.Errorf("AllMessages: %s, want all %d, oldest first", summary(got), messages)
				}
				slices.Reverse(want)
				if got := allIDs(t, th.Messages(t.Context())); !slices.Equal(got, want) {
					t.Errorf("Messages: %s, want all %d, newest first", summary(got), messages)
				}
			})
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func allIDs(t *testing.T, msgs iter.Seq2[*chat.Message, error]) []string {
	t.Helper()
	var ids []string
	for m, err := range msgs {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	return ids
}

func summary(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return fmt.Sprintf("%d from %s to %s", len(ids), ids[0], ids[len(ids)-1])
}

// messageID is the ID of the nth message of a history, counted from the
// oldest.
func messageID(n int) string { return fmt.Sprintf("SM%06d", n) }

func notionID(n int) string { return fmt.Sprintf("22222222-2222-2222-2222-%012d", n) }

// notionComments answers like Notion: the oldest first, and only forward.
func notionComments(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("page_size"))
	start, _ := strconv.Atoi(q.Get("start_cursor"))
	end := min(start+size, messages)
	results := []any{}
	for n := start; n < end; n++ {
		results = append(results, map[string]any{
			"object": "comment", "id": notionID(n), "discussion_id": "33333333-3333-3333-3333-333333333333",
			"parent":       map[string]any{"type": "page_id", "page_id": q.Get("block_id")},
			"created_time": sentAt(n).Format(time.RFC3339),
			"rich_text":    []any{map[string]any{"type": "text", "plain_text": "hi", "text": map[string]any{"content": "hi"}}},
		})
	}
	list := map[string]any{"object": "list", "results": results, "has_more": end < messages}
	if end < messages {
		list["next_cursor"] = strconv.Itoa(end)
	}
	return list
}

// twilioMessages answers like Twilio: the newest first, one direction of the
// conversation at a time. Every third message is the bot's. The user also
// writes with another Messaging Service.
func twilioMessages(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("PageSize"))
	skip, _ := strconv.Atoi(q.Get("PageToken"))
	list, seen := []any{}, 0
	add := func(sid, direction, service string, n int) bool {
		if seen++; seen <= skip {
			return true
		}
		if len(list) == size {
			return false
		}
		list = append(list, map[string]any{
			"sid": sid, "direction": direction, "messaging_service_sid": service, "body": "hi",
			"from": q.Get("From"), "to": q.Get("To"), "num_media": "0", "date_sent": sentAt(n).Format(time.RFC1123Z),
		})
		return true
	}
	more := false
	for n := messages - 1; n >= 0 && !more; n-- {
		outbound := n%3 == 2
		if outbound != (q.Get("To") == "+15550002") {
			continue
		}
		direction := "inbound"
		if outbound {
			direction = "outbound-api"
		}
		more = !add(messageID(n), direction, "MG1", n)
		if !more && (q.Get("From") == "" || q.Get("To") == "") {
			more = !add("other"+messageID(n), direction, "MG2", n)
		}
	}
	page := map[string]any{"messages": list, "next_page_uri": nil}
	if more {
		q.Set("PageToken", strconv.Itoa(skip+len(list)))
		page["next_page_uri"] = r.URL.Path + "?" + q.Encode()
	}
	return page
}

// xEvents answers like X: the newest first, with tokens for the page before
// and the page after. The newest page has one too: it leads to an empty page.
func xEvents(messages int, r *http.Request) any {
	q := r.URL.Query()
	size, _ := strconv.Atoi(q.Get("max_results"))
	skip, _ := strconv.Atoi(strings.TrimPrefix(q.Get("pagination_token"), "t"))
	events := []any{}
	for i := max(skip, 0); i < min(skip+size, messages); i++ {
		n := messages - 1 - i
		events = append(events, map[string]any{
			"id": messageID(n), "event_type": "MessageCreate", "text": "hi", "sender_id": "111",
			"created_at": sentAt(n).Format(time.RFC3339),
		})
	}
	meta := map[string]any{"result_count": len(events), "previous_token": "t" + strconv.Itoa(skip-size)}
	if skip+size < messages {
		meta["next_token"] = "t" + strconv.Itoa(skip+size)
	}
	if len(events) == 0 {
		return map[string]any{"meta": meta}
	}
	return map[string]any{"data": events, "meta": meta}
}

// sentAt is when the nth message was sent.
func sentAt(n int) time.Time {
	return time.Date(2026, 1, 1, 0, 0, n, 0, time.UTC)
}
