package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// maxResponseSize caps how much of an API response is read.
const maxResponseSize = 8 << 20

// maxMediaSize caps a media download: 100 MiB, WhatsApp's largest file.
const maxMediaSize = 100 << 20

// mediaHosts serve WhatsApp media; the access token goes only to them and
// to the Graph API itself.
var mediaHosts = []string{"fbcdn.net", "fbsbx.com"}

// errUntrustedMediaURL means the Graph API pointed a media download, or a
// redirect of one, at a host the access token must not go to.
var errUntrustedMediaURL = errors.New("whatsapp: refusing to send the access token to an untrusted media URL")

// DownloadMedia downloads the media of an incoming message by its media ID.
// The caller closes the returned body.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/reference/media#download-media
func (a *Adapter) DownloadMedia(ctx context.Context, mediaID string) (io.ReadCloser, error) {
	if mediaID == "" || strings.ContainsAny(mediaID, "/?#") {
		return nil, fmt.Errorf("whatsapp: invalid media ID %q", mediaID)
	}
	var info struct {
		URL string `json:"url"`
	}
	if err := a.do(ctx, "get media URL", http.MethodGet, "/"+mediaID, nil, "", &info); err != nil {
		return nil, err
	}
	if !a.trustedMediaURL(info.URL) {
		return nil, errUntrustedMediaURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
	// Every redirect is checked before the token goes with it.
	client := *a.http
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("whatsapp: too many redirects")
		}
		if !a.trustedMediaURL(next.URL.String()) {
			return errUntrustedMediaURL
		}
		next.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "whatsapp", Op: "download media", Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "whatsapp", Op: "download media", StatusCode: resp.StatusCode}
	}
	if resp.ContentLength > maxMediaSize {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: media %s is %d bytes", ErrMediaTooLarge, mediaID, resp.ContentLength)
	}
	return &limitedBody{r: io.LimitReader(resp.Body, maxMediaSize+1), c: resp.Body}, nil
}

// trustedMediaURL reports whether u is on the Graph API's own origin or is
// an HTTPS URL on a Meta media host.
func (a *Adapter) trustedMediaURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if g, err := url.Parse(a.graph); err == nil && u.Scheme == g.Scheme && u.Host == g.Host {
		return true
	}
	if u.Scheme != "https" || u.Port() != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range mediaHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// limitedBody fails a read past maxMediaSize instead of returning a cut
// file.
type limitedBody struct {
	r io.Reader
	c io.Closer
	n int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.n > maxMediaSize {
		return 0, fmt.Errorf("%w: media is over %d bytes", ErrMediaTooLarge, maxMediaSize)
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.c.Close() }

// uploadMedia uploads a file to send and returns its media ID.
//
// See https://developers.facebook.com/docs/whatsapp/cloud-api/reference/media#upload-media
func (a *Adapter) uploadMedia(ctx context.Context, phoneNumberID, filename, mimeType string, data []byte) (string, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if err := w.WriteField("messaging_product", "whatsapp"); err != nil {
		return "", err
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	h.Set("Content-Type", mimeType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	var res struct {
		ID string `json:"id"`
	}
	if err := a.do(ctx, "upload media", http.MethodPost, "/"+phoneNumberID+"/media", &body, w.FormDataContentType(), &res); err != nil {
		return "", err
	}
	if res.ID == "" {
		return "", errors.New("whatsapp: upload media: the API returned no media ID")
	}
	return res.ID, nil
}

// post sends body as JSON to the Graph API path and decodes the response
// into out.
func (a *Adapter) post(ctx context.Context, op, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("whatsapp: %s: %w", op, err)
	}
	return a.do(ctx, op, http.MethodPost, path, bytes.NewReader(data), "application/json", out)
}

// do makes a Graph API request and decodes its JSON response into out. An
// error response becomes an *APIError, or a *chat.RateLimitError wrapping
// one.
func (a *Adapter) do(ctx context.Context, op, method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, a.graph+path, body)
	if err != nil {
		return fmt.Errorf("whatsapp: %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.AccessToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return &chat.PlatformError{Adapter: "whatsapp", Op: op, Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return &chat.PlatformError{Adapter: "whatsapp", Op: op, StatusCode: resp.StatusCode, Err: err}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newAPIError(op, resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &chat.PlatformError{Adapter: "whatsapp", Op: op, StatusCode: resp.StatusCode, Err: fmt.Errorf("response is not valid JSON: %w", err)}
	}
	return nil
}
