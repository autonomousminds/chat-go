package teams

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"

	chat "github.com/autonomousminds/chat-go"
)

// RehydrateAttachment implements chat.AttachmentRehydrater: it rebuilds
// Fetch from the metadata of an attachment that was serialised.
func (a *Adapter) RehydrateAttachment(att chat.Attachment) chat.Attachment {
	fileURL := cmp.Or(att.FetchMetadata["url"], att.URL)
	if fileURL == "" {
		return att
	}
	origin := att.FetchMetadata["connectorOrigin"]
	authenticated := att.FetchMetadata["auth"] == "bot"
	att.Fetch = func(ctx context.Context) (io.ReadCloser, error) {
		return a.download(ctx, fileURL, authenticated, origin)
	}
	return att
}

// attachment describes a file sent with a message through the Bot Connector
// at serviceURL. A file the connector hosts needs the bot's token; any other
// link, such as a SharePoint download URL, carries its own authorization.
// The metadata is in the TypeScript SDK's format.
func (a *Adapter) attachment(att ActivityAttachment, serviceURL string) chat.Attachment {
	c := chat.Attachment{
		URL:      att.ContentURL,
		Name:     att.Name,
		MIMEType: att.ContentType,
	}
	isDownload := att.ContentType == "application/vnd.microsoft.teams.file.download.info"
	if isDownload {
		var info struct {
			DownloadURL string `json:"downloadUrl"`
			FileType    string `json:"fileType"`
		}
		_ = json.Unmarshal(att.Content, &info) // without a download URL there is only the name
		// ContentURL is a page about the file, not the file.
		c.URL, c.MIMEType = info.DownloadURL, fileMIMEType(att.Name, info.FileType)
	}
	c.Type = attachmentType(c.MIMEType)
	if c.URL == "" {
		return c
	}
	c.FetchMetadata = map[string]string{"url": c.URL}
	if origin := connectorOrigin(serviceURL); !isDownload && origin != "" && connectorOrigin(c.URL) == origin {
		c.FetchMetadata["auth"], c.FetchMetadata["connectorOrigin"] = "bot", origin
	}
	return a.RehydrateAttachment(c)
}

// download fetches a file. With authenticated set it sends the bot's token,
// and only to origin, the connector the file's message came through.
func (a *Adapter) download(ctx context.Context, fileURL string, authenticated bool, origin string) (io.ReadCloser, error) {
	u, err := url.Parse(fileURL)
	if err != nil || u.Scheme != "https" && !authenticated {
		return nil, fmt.Errorf("teams: refusing to download %q", fileURL)
	}
	if authenticated && (origin == "" || connectorOrigin(fileURL) != origin) {
		return nil, fmt.Errorf("teams: refusing to send the bot's token to %q", u.Host)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, err
	}
	if authenticated {
		token, err := a.tokens.token(ctx, a.cloud.BotScope)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, &chat.PlatformError{Adapter: "teams", Op: "download", Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &chat.PlatformError{Adapter: "teams", Op: "download", StatusCode: resp.StatusCode}
	}
	return resp.Body, nil
}

// outboundAttachments converts the attachments of a message being sent. A
// public URL is sent as it is. An attachment with Fetch, such as one a user
// sent, usually has a URL Teams can't read, so its bytes are sent inline
// instead; Teams takes only small images that way (see checkInline).
func outboundAttachments(ctx context.Context, attachments []chat.Attachment) ([]Object, error) {
	var out []Object
	for _, att := range attachments {
		o := Object{"contentType": linkedMIMEType(att), "contentUrl": att.URL, "name": att.Name}
		switch {
		case att.Fetch != nil:
			mimeType, data, err := fetchImage(ctx, att)
			if err != nil {
				return nil, fmt.Errorf("teams: attachment %q: %w", att.Name, err)
			}
			o["contentType"], o["contentUrl"] = mimeType, dataURL(mimeType, data)
		case att.URL == "":
			return nil, fmt.Errorf("teams: attachment %q has no public URL to send", att.Name)
		}
		out = append(out, o)
	}
	return out, nil
}

// linkedMIMEType returns the MIME type of an attachment sent by its URL.
// Teams shows an image only when its type is one of an image, so an image
// that names none gets that of its name or URL, or else PNG.
func linkedMIMEType(att chat.Attachment) string {
	if att.MIMEType != "" && att.MIMEType != "image/*" {
		return att.MIMEType
	}
	if att.Type != chat.AttachmentImage && att.MIMEType == "" {
		return "application/octet-stream"
	}
	names := []string{att.Name}
	if u, err := url.Parse(att.URL); err == nil {
		names = append(names, u.Path)
	}
	for _, name := range names {
		if mimeType := fileMIMEType(name, ""); strings.HasPrefix(mimeType, "image/") {
			return mimeType
		}
	}
	return "image/png"
}

// fetchImage downloads an image to send inline.
func fetchImage(ctx context.Context, att chat.Attachment) (mimeType string, data []byte, err error) {
	if att.Type != chat.AttachmentImage && !strings.HasPrefix(att.MIMEType, "image/") {
		return "", nil, errInlineFormat
	}
	body, err := att.Fetch(ctx)
	if err != nil {
		return "", nil, err
	}
	defer body.Close()
	data, err = io.ReadAll(io.LimitReader(body, maxInlineImage+1))
	if err != nil {
		return "", nil, err
	}
	mimeType, err = checkInline(data)
	return mimeType, data, err
}

// fileAttachments converts the files of a message being sent, which must be
// images Teams takes inline.
func fileAttachments(files []chat.FileUpload) ([]Object, error) {
	var out []Object
	for _, f := range files {
		mimeType, err := checkInline(f.Data)
		if err != nil {
			return nil, fmt.Errorf("teams: file %q: %w", f.Filename, err)
		}
		out = append(out, Object{"contentType": mimeType, "contentUrl": dataURL(mimeType, f.Data), "name": f.Filename})
	}
	return out, nil
}

// checkInline returns the MIME type of an image to send inline, read from
// the data, since the type a user's client names may be wrong or "image/*".
// Teams accepts an image outside its limits but shows nothing, so one is an
// error here.
//
// See https://learn.microsoft.com/microsoftteams/platform/bots/how-to/agents-inline-images
func checkInline(data []byte) (string, error) {
	mimeType := http.DetectContentType(data)
	decode, ok := inlineFormats[mimeType]
	if !ok {
		return "", errInlineFormat
	}
	if len(data) > maxInlineImage {
		return "", fmt.Errorf("%w: image is over the %d bytes Teams takes inline", chat.ErrNotSupported, maxInlineImage)
	}
	size, err := decode(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("reading the image: %w", err)
	}
	if size.Width > maxInlinePixels || size.Height > maxInlinePixels {
		return "", fmt.Errorf("%w: image of %d by %d pixels is over the %d a side Teams takes inline", chat.ErrNotSupported, size.Width, size.Height, maxInlinePixels)
	}
	return mimeType, nil
}

// inlineFormats are the image formats Teams shows inline.
var inlineFormats = map[string]func(io.Reader) (image.Config, error){
	"image/gif":  gif.DecodeConfig,
	"image/jpeg": jpeg.DecodeConfig,
	"image/png":  png.DecodeConfig,
}

var errInlineFormat = fmt.Errorf("%w: Teams takes only PNG, JPEG and GIF images inline; send a link to the file", chat.ErrNotSupported)

// The largest image Teams shows inline.
const (
	maxInlineImage  = 1 << 20 // bytes
	maxInlinePixels = 1024    // a side
)

func dataURL(mimeType string, data []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// connectorOrigin returns the origin of a Bot Connector URL, or "" when the
// bot's token must not be sent there: it must use HTTPS, except on the local
// machine, where the Bot Framework Emulator runs.
func connectorOrigin(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	switch u.Scheme {
	case "https":
	case "http":
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return ""
		}
	default:
		return ""
	}
	port := u.Port()
	if port == "443" && u.Scheme == "https" || port == "80" && u.Scheme == "http" {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return u.Scheme + "://" + host
}

// attachmentType classifies a file by its MIME type.
func attachmentType(mimeType string) chat.AttachmentType {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return chat.AttachmentImage
	case strings.HasPrefix(mimeType, "video/"):
		return chat.AttachmentVideo
	case strings.HasPrefix(mimeType, "audio/"):
		return chat.AttachmentAudio
	}
	return chat.AttachmentFile
}

// fileMIMEType returns the MIME type of a file Teams describes by its type,
// a file name extension such as "pdf", or else by its name. The table is
// fixed, since the system's own differs from machine to machine.
func fileMIMEType(name, fileType string) string {
	ext := cmp.Or(strings.TrimPrefix(fileType, "."), strings.TrimPrefix(path.Ext(name), "."))
	return cmp.Or(fileMIMETypes[strings.ToLower(ext)], "application/octet-stream")
}

var fileMIMETypes = map[string]string{
	"apng": "image/apng",
	"avif": "image/avif",
	"csv":  "text/csv",
	"doc":  "application/msword",
	"docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"gif":  "image/gif",
	"jpeg": "image/jpeg",
	"jpg":  "image/jpeg",
	"json": "application/json",
	"m4a":  "audio/mp4",
	"md":   "text/markdown",
	"mov":  "video/quicktime",
	"mp3":  "audio/mpeg",
	"mp4":  "video/mp4",
	"pdf":  "application/pdf",
	"png":  "image/png",
	"ppt":  "application/vnd.ms-powerpoint",
	"pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"svg":  "image/svg+xml",
	"txt":  "text/plain",
	"wav":  "audio/wav",
	"webp": "image/webp",
	"xls":  "application/vnd.ms-excel",
	"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"zip":  "application/zip",
}
