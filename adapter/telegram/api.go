package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"time"

	chat "github.com/autonomousminds/chat-go"
	"github.com/autonomousminds/chat-go/internal/retry"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 16 << 20

// call invokes a Bot API method with a JSON body and decodes its result
// into out, when out is not nil.
//
// See https://core.telegram.org/bots/api#making-requests
func (a *Adapter) call(ctx context.Context, method string, payload, out any) error {
	if payload == nil {
		payload = struct{}{}
	}
	return a.callWith(ctx, a.http, method, payload, out)
}

// callWith is call with another HTTP client than the adapter's.
func (a *Adapter) callWith(ctx context.Context, client *http.Client, method string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("telegram: %s: %w", method, err)
	}
	return a.do(ctx, client, method, body, "application/json", out)
}

// formFile is a file uploaded with a multipart request.
type formFile struct {
	field, name, mimeType string
	data                  []byte
}

// callForm invokes a Bot API method with a multipart body, as file
// uploads need. Values that are not strings are sent as JSON.
func (a *Adapter) callForm(ctx context.Context, method string, fields map[string]any, files []formFile, out any) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		value := fields[name]
		s, ok := value.(string)
		if !ok {
			b, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("telegram: %s: %w", method, err)
			}
			s = string(b)
		}
		if err := w.WriteField(name, s); err != nil {
			return err
		}
	}
	for _, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, f.field, f.name))
		h.Set("Content-Type", firstNonEmpty(f.mimeType, "application/octet-stream"))
		part, err := w.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := part.Write(f.data); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	return a.do(ctx, a.http, method, buf.Bytes(), w.FormDataContentType(), out)
}

// do posts a request to the Bot API and unwraps its response envelope. A
// request refused because of a rate limit is sent again after the wait
// Telegram asks for.
func (a *Adapter) do(ctx context.Context, client *http.Client, method string, body []byte, contentType string, out any) error {
	return retry.Do(ctx, func(ctx context.Context) error {
		return a.doOnce(ctx, client, method, body, contentType, out)
	})
}

func (a *Adapter) doOnce(ctx context.Context, client *http.Client, method string, body []byte, contentType string, out any) error {
	token, err := a.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.api+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram: %s: %w", method, unwrapURLError(err))
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := client.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "telegram", Op: method, Err: unwrapURLError(err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "telegram", Op: method, StatusCode: resp.StatusCode, Err: err}
	}
	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		ErrorCode   int             `json:"error_code"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return &chat.PlatformError{Adapter: "telegram", Op: method, StatusCode: resp.StatusCode, Err: fmt.Errorf("response is not JSON: %w", err)}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || !envelope.OK {
		e := &APIError{
			Method:      method,
			StatusCode:  resp.StatusCode,
			Code:        envelope.ErrorCode,
			Description: firstNonEmpty(envelope.Description, "Telegram API "+method+" failed"),
		}
		if e.Code == 0 {
			e.Code = resp.StatusCode
		}
		if e.Code == http.StatusTooManyRequests {
			after := time.Duration(envelope.Parameters.RetryAfter) * time.Second
			if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); after == 0 && err == nil {
				after = time.Duration(s) * time.Second
			}
			return &chat.RateLimitError{RetryAfter: after, Err: e}
		}
		return e
	}
	if len(envelope.Result) == 0 {
		return &chat.PlatformError{Adapter: "telegram", Op: method, Err: errors.New("response has no result")}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, out); err != nil {
		return &chat.PlatformError{Adapter: "telegram", Op: method, Err: fmt.Errorf("decoding result: %w", err)}
	}
	return nil
}

// token returns the bot token.
func (a *Adapter) token(ctx context.Context) (string, error) {
	if a.cfg.TokenFunc == nil {
		return a.cfg.BotToken, nil
	}
	t, err := a.cfg.TokenFunc(ctx)
	if err != nil {
		return "", fmt.Errorf("telegram: resolving bot token: %w", err)
	}
	if t == "" {
		return "", errors.New("telegram: TokenFunc returned an empty token")
	}
	return t, nil
}

// unwrapURLError drops the URL from a request error: it holds the bot
// token.
func unwrapURLError(err error) error {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		return uerr.Err
	}
	return err
}
