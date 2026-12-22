package twilio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/autonomousminds/chat-go/internal/retry"
)

// Content templates are account resources that the Content API never
// deduplicates, so the adapter names each after a hash of its body, looks
// for one with that name before creating it, and remembers the SIDs it has
// seen.
const (
	contentCacheSize = 200
	contentPageSize  = 50
	contentMaxPages  = 20
)

// contentSID returns the SID of a template with c's body, creating the
// template when the account has none.
func (a *Adapter) contentSID(ctx context.Context, c *Content) (string, error) {
	hash, err := contentHash(c)
	if err != nil {
		return "", err
	}
	if sid, ok := a.contents.get(hash); ok {
		return sid, nil
	}
	name := "chat_sdk_" + primaryType(c) + "_" + hash[:16]
	if sid, err := a.findContent(ctx, name); err != nil || sid != "" {
		if sid != "" {
			a.contents.put(hash, sid)
		}
		return sid, err
	}
	named := *c
	named.FriendlyName = name
	sid, err := a.createContent(ctx, &named)
	if err != nil {
		// Another process may have created it since the lookup.
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusConflict || duplicateName(apiErr.Message)) {
			if found, findErr := a.findContent(ctx, name); findErr == nil && found != "" {
				a.contents.put(hash, found)
				return found, nil
			}
		}
		return "", err
	}
	a.contents.put(hash, sid)
	return sid, nil
}

func (a *Adapter) createContent(ctx context.Context, c *Content) (string, error) {
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var res struct {
		SID string `json:"sid"`
	}
	err = retry.Do(ctx, func(ctx context.Context) error {
		return a.do(ctx, "create content", http.MethodPost, a.contentURL("/v1/Content"), bytes.NewReader(body), "application/json", &res)
	})
	if err == nil && res.SID == "" {
		err = errors.New("twilio: create content: the API returned no SID")
	}
	return res.SID, err
}

// findContent pages through the account's templates for one named name. It
// returns "" when there is none in the first pages.
func (a *Adapter) findContent(ctx context.Context, name string) (string, error) {
	next := a.contentURL("/v1/Content") + "?PageSize=" + url.QueryEscape(itoa(contentPageSize))
	for range contentMaxPages {
		var page struct {
			Contents []struct {
				SID          string `json:"sid"`
				FriendlyName string `json:"friendly_name"`
			} `json:"contents"`
			Meta struct {
				NextPageURL string `json:"next_page_url"`
			} `json:"meta"`
		}
		err := retry.Do(ctx, func(ctx context.Context) error {
			return a.do(ctx, "list content", http.MethodGet, next, nil, "", &page)
		})
		if err != nil {
			return "", err
		}
		for _, c := range page.Contents {
			if c.FriendlyName == name {
				return c.SID, nil
			}
		}
		if page.Meta.NextPageURL == "" || !sameOrigin(page.Meta.NextPageURL, a.contentURL("")) {
			return "", nil
		}
		next = page.Meta.NextPageURL
	}
	return "", nil
}

func (a *Adapter) contentURL(path string) string {
	return baseURL(a.cfg.ContentAPIURL, "https://content.twilio.com") + path
}

// contentHash hashes a template's language, types and variables, encoded
// as the TypeScript SDK's JSON.stringify does, so both SDKs agree on names.
func contentHash(c *Content) (string, error) {
	key := struct {
		Language  string            `json:"language"`
		Types     map[string]any    `json:"types"`
		Variables map[string]string `json:"variables"`
	}{c.Language, c.Types, c.Variables}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(key); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	return hex.EncodeToString(sum[:]), nil
}

// primaryType returns the rich type of a template without its "twilio/"
// prefix, such as "quick-reply".
func primaryType(c *Content) string {
	kinds := make([]string, 0, len(c.Types))
	for k := range c.Types {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		if k != "twilio/text" && strings.HasPrefix(k, "twilio/") {
			return strings.TrimPrefix(k, "twilio/")
		}
	}
	return "text"
}

func duplicateName(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "friendly") && strings.Contains(msg, "exist")
}

// contentCache remembers the newest template SIDs by body hash.
type contentCache struct {
	mu    sync.Mutex
	sids  map[string]string
	order []string // oldest first
}

func newContentCache() *contentCache { return &contentCache{sids: map[string]string{}} }

func (c *contentCache) get(hash string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sid, ok := c.sids[hash]
	return sid, ok
}

func (c *contentCache) put(hash, sid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.sids[hash]; !ok {
		c.order = append(c.order, hash)
	}
	c.sids[hash] = sid
	if len(c.order) > contentCacheSize {
		delete(c.sids, c.order[0])
		c.order = c.order[1:]
	}
}

// forget drops a template that no longer exists.
func (c *contentCache) forget(sid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order = slices.DeleteFunc(c.order, func(hash string) bool {
		if c.sids[hash] != sid {
			return false
		}
		delete(c.sids, hash)
		return true
	})
}
