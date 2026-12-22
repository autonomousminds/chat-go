package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/autonomousminds/chat-go/internal/graph"
)

// maxMediaSize caps a media download: 100 MiB, WhatsApp's largest file.
const maxMediaSize = 100 << 20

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
	body, err := a.graph.Download(ctx, "download media", info.URL, true, maxMediaSize)
	if errors.Is(err, graph.ErrTooLarge) {
		return nil, fmt.Errorf("%w: media %s: %w", ErrMediaTooLarge, mediaID, err)
	}
	return body, err
}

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
	h.Set("Content-Disposition", multipart.FileContentDisposition("file", filename))
	h.Set("Content-Type", uploadType(mimeType))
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
	if err := a.graph.Upload(ctx, "upload media", "/"+phoneNumberID+"/media", w.FormDataContentType(), body.Bytes(), &res); err != nil {
		return "", err
	}
	if res.ID == "" {
		return "", errors.New("whatsapp: upload media: the API returned no media ID")
	}
	return res.ID, nil
}

// uploadType returns the MIME type to upload a file as: WhatsApp takes text,
// such as CSV or JSON, only as text/plain. The file keeps its name.
func uploadType(mimeType string) string {
	t, _, _ := strings.Cut(strings.ToLower(mimeType), ";")
	switch t = strings.TrimSpace(t); {
	case strings.HasPrefix(t, "text/"), t == "application/json", t == "application/xml":
		return "text/plain"
	}
	return mimeType
}

// post sends body as JSON to the Graph API path and decodes the response
// into out.
func (a *Adapter) post(ctx context.Context, op, path string, body, out any) error {
	return a.graph.PostJSON(ctx, op, path, body, out)
}

// do makes a Graph API request and decodes its JSON response into out. An
// error response becomes an *APIError, or a *chat.RateLimitError wrapping
// one.
func (a *Adapter) do(ctx context.Context, op, method, path string, body io.Reader, contentType string, out any) error {
	return a.graph.Do(ctx, op, method, path, body, contentType, out)
}
