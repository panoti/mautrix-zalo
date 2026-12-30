package connector

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/ffmpeg"
	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// room is where files are uploaded for: an encrypted room gets encrypted files.
type room struct {
	intent bridgev2.MatrixAPI
	id     id.RoomID
}

// upload is a file in Matrix.
type upload struct {
	url  id.ContentURIString
	file *event.EncryptedFileInfo
	mime string
	size int
}

func (u upload) content(kind event.MessageType, name string) *event.MessageEventContent {
	content := &event.MessageEventContent{
		MsgType: kind, Body: name, FileName: name, URL: u.url, File: u.file, Mentions: &event.Mentions{},
		Info: &event.FileInfo{MimeType: u.mime, Size: u.size},
	}
	if u.file != nil {
		content.URL = ""
	}
	return content
}

func (r room) upload(ctx context.Context, data []byte, name, mime string) (upload, error) {
	url, file, err := r.intent.UploadMedia(ctx, r.id, data, name, mime)
	return upload{url, file, mime, len(data)}, err
}

// copyFrom moves a file from Zalo to Matrix without keeping all of it in memory. accept, if there is one, says no to
// what isn't the right kind of file, for example a page with an error.
func (r room) copyFrom(ctx context.Context, address, name string, limit int64, accept func(mime string) bool) (upload, error) {
	source, err := open(ctx, address, limit)
	if err != nil {
		return upload{}, err
	}
	defer source.Close()
	kind := typeOf(name, source.mime)
	if accept != nil && !accept(kind) {
		return upload{}, fmt.Errorf("unexpected kind of file: %s", kind)
	}
	var size int64
	url, file, err := r.intent.UploadMediaStream(ctx, r.id, source.size, false, func(to io.Writer) (*bridgev2.FileStreamResult, error) {
		size, err = io.Copy(to, source)
		return &bridgev2.FileStreamResult{FileName: name, MimeType: kind}, err
	})
	return upload{url, file, kind, int(size)}, err
}

// mediaParams is what Zalo says about a file. Which of them are there depends on its kind.
type mediaParams struct {
	HD          string    `json:"hd"`
	Width       model.Int `json:"width"`
	Height      model.Int `json:"height"`
	VideoWidth  model.Int `json:"video_width"`
	VideoHeight model.Int `json:"video_height"`
	Duration    model.Int `json:"duration"` // milliseconds
	M4A         string    `json:"m4a"`
	Waveform    []float64 `json:"waveformSamples"`
}

const (
	maxPicture = 10 << 20 // of an avatar, a sticker or a preview
	maxVoice   = 50 << 20
	// copyTimeout is for one file. Other messages of the chat wait for it.
	copyTimeout = 5 * time.Minute
)

func (c *ZaloClient) maxFile() int64 { return int64(c.connector.Config.MaxFileSize) << 20 }

func isPicture(mime string) bool {
	return slices.Contains([]string{"image/jpeg", "image/png", "image/gif", "image/webp"}, mime)
}

// carry brings a photo, a video, a file, a voice message, a sticker or a place over to Matrix. It returns nil for all
// other messages.
func (c *ZaloClient) carry(ctx context.Context, to room, data model.MessageData) (*event.MessageEventContent, event.Type, error) {
	ctx, cancel := context.WithTimeout(ctx, copyTimeout)
	defer cancel()
	attachment, _ := data.Content.Attachment()
	var params mediaParams
	_ = json.Unmarshal([]byte(attachment.Params), &params)
	var content *event.MessageEventContent
	var err error
	switch data.MsgType {
	case "chat.photo", "chat.doodle", "chat.gif":
		content, err = c.carryPicture(ctx, to, data.MsgType, attachment, params)
	case "chat.video.msg":
		content, err = c.carryVideo(ctx, to, attachment, params)
	case "chat.voice":
		content, err = c.carryVoice(ctx, to, attachment, params)
	case "share.file":
		name := cmp.Or(strings.TrimSpace(attachment.Title), "file")
		var file upload
		if file, err = to.copyFrom(ctx, attachment.Href, name, c.maxFile(), nil); err == nil {
			content = file.content(event.MsgFile, name)
		}
		return content, event.EventMessage, err
	case "chat.sticker":
		content, err = c.carrySticker(ctx, to, data.Content.Object)
		return content, event.EventSticker, err
	case "chat.location.new":
		content = place(attachment)
	}
	if content != nil && content.MsgType != event.MsgLocation {
		addCaption(content, attachment.Title, data, c.matrixID)
	}
	return content, event.EventMessage, err
}

// addCaption puts the words under a picture.
func addCaption(content *event.MessageEventContent, caption string, data model.MessageData, userID func(model.ID) id.UserID) {
	if strings.TrimSpace(caption) == "" {
		return
	}
	data.Content = model.Content{Text: caption}
	text, _ := msgconv.ReadText(data)
	words := msgconv.ToMatrix(text, userID)
	content.Body, content.Format, content.FormattedBody, content.Mentions = words.Body, words.Format, words.FormattedBody, words.Mentions
}

func (c *ZaloClient) carryPicture(ctx context.Context, to room, msgType string, attachment model.AttachmentContent, params mediaParams) (*event.MessageEventContent, error) {
	var tried []string
	var problems []error
	for _, address := range []string{asJPEG(params.HD), asJPEG(attachment.Href), attachment.Href, asJPEG(attachment.Thumb)} {
		if address == "" || slices.Contains(tried, address) {
			continue
		}
		tried = append(tried, address)
		var kind string
		file, err := to.copyFrom(ctx, address, "photo.jpg", c.maxFile(), func(mime string) bool {
			kind = mime
			return isPicture(mime) || msgType == "chat.gif" && mime == "video/mp4"
		})
		if err != nil {
			problems = append(problems, err)
			continue
		}
		var content *event.MessageEventContent
		if kind == "video/mp4" {
			content = file.content(event.MsgVideo, "gif.mp4")
			content.Info.MauGIF = true
		} else {
			content = file.content(event.MsgImage, "photo."+strings.TrimPrefix(kind, "image/"))
		}
		content.Info.Width, content.Info.Height = int(params.Width), int(params.Height)
		return content, nil
	}
	return nil, cmp.Or(errors.Join(problems...), errors.New("no address of the picture"))
}

func (c *ZaloClient) carryVideo(ctx context.Context, to room, attachment model.AttachmentContent, params mediaParams) (*event.MessageEventContent, error) {
	file, err := to.copyFrom(ctx, attachment.Href, "video.mp4", c.maxFile(), func(mime string) bool { return strings.HasPrefix(mime, "video/") })
	if err != nil {
		return nil, err
	}
	content := file.content(event.MsgVideo, "video.mp4")
	info := content.Info
	info.Width, info.Height, info.Duration = int(params.VideoWidth), int(params.VideoHeight), int(params.Duration)
	if attachment.Thumb == "" {
		return content, nil
	}
	preview, err := to.preview(ctx, asJPEG(attachment.Thumb))
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to copy the preview of a video")
		return content, nil
	}
	info.ThumbnailURL, info.ThumbnailFile, info.ThumbnailInfo = preview.URL, preview.File, preview.Info
	return content, nil
}

func (r room) preview(ctx context.Context, address string) (*event.MessageEventContent, error) {
	data, kind, err := fetch(ctx, address, maxPicture)
	if err != nil {
		return nil, err
	}
	if !isPicture(kind) {
		return nil, fmt.Errorf("unexpected kind of file: %s", kind)
	}
	file, err := r.upload(ctx, data, "preview."+strings.TrimPrefix(kind, "image/"), kind)
	if err != nil {
		return nil, err
	}
	content := file.content(event.MsgImage, "preview")
	content.Info.Width, content.Info.Height = pictureSize(data)
	return content, nil
}

func pictureSize(data []byte) (width, height int) {
	config, _, _ := image.DecodeConfig(bytes.NewReader(data))
	return config.Width, config.Height
}

func (c *ZaloClient) carryVoice(ctx context.Context, to room, attachment model.AttachmentContent, params mediaParams) (*event.MessageEventContent, error) {
	address := cmp.Or(params.M4A, attachment.Href)
	data, kind, err := fetch(ctx, address, min(maxVoice, c.maxFile()))
	if err != nil {
		return nil, err
	}
	name := "voice" + cmp.Or(path.Ext(address), ".aac")
	if len(data) > 1 && data[0] == 0xFF && data[1]&0xF6 == 0xF0 { // AAC without a container
		name, kind = "voice.aac", "audio/aac"
		if packed, err := ffmpeg.PackVoice(ctx, data); err == nil {
			data, name, kind = packed, "voice.m4a", "audio/mp4"
		} else {
			c.login.Log.Err(err).Msg("Failed to pack a voice message, most apps can play it anyway")
		}
	} else if strings.HasPrefix(kind, "text/") {
		return nil, fmt.Errorf("unexpected kind of file: %s", kind)
	}
	file, err := to.upload(ctx, data, name, kind)
	if err != nil {
		return nil, err
	}
	content := file.content(event.MsgAudio, name)
	content.Info.Duration = int(params.Duration)
	content.MSC3245Voice = &event.MSC3245Voice{}
	content.MSC1767Audio = &event.MSC1767Audio{Duration: int(params.Duration), Waveform: waveform(params.Waveform)}
	return content, nil
}

// waveform is the picture of a sound: Matrix wants numbers up to 1024.
func waveform(samples []float64) []int {
	result := make([]int, len(samples))
	if len(samples) == 0 {
		return result
	}
	loudest := max(slices.Max(samples), 1)
	for i, sample := range samples {
		result[i] = int(math.Round(max(sample, 0) / loudest * 1024))
	}
	return result
}

// stickers keeps those that were uploaded to rooms without encryption. The same ones come again and again.
type stickers struct {
	mu    sync.Mutex
	known map[int]event.MessageEventContent

	moving sync.Mutex // one conversion at a time
}

func (c *ZaloClient) carrySticker(ctx context.Context, to room, raw json.RawMessage) (*event.MessageEventContent, error) {
	var sticker struct {
		ID    model.Int `json:"id"`
		CatID model.Int `json:"catId"`
		Type  model.Int `json:"type"`
	}
	if err := json.Unmarshal(raw, &sticker); err != nil || sticker.ID == 0 {
		return nil, errors.New("the sticker has no number")
	}
	if known := c.stickers.get(int(sticker.ID)); known != nil {
		return known, nil
	}
	account, err := c.connected()
	if err != nil {
		return nil, err
	}
	details, err := account.GetStickersDetail(ctx, int(sticker.ID))
	if err != nil {
		return nil, err
	}
	if len(details) == 0 {
		return nil, errors.New("Zalo doesn't know this sticker")
	}
	detail := details[0]
	detail.CateID, detail.Type = cmp.Or(detail.CateID, sticker.CatID), cmp.Or(detail.Type, sticker.Type)
	return c.stickerContent(ctx, to, detail)
}

func (s *stickers) get(id int) *event.MessageEventContent {
	s.mu.Lock()
	defer s.mu.Unlock()
	known, ok := s.known[id]
	if !ok {
		return nil
	}
	info := *known.Info
	known.Info = &info
	return &known
}

// stickerContent copies a sticker to Matrix, once for all rooms without encryption and the packs.
func (c *ZaloClient) stickerContent(ctx context.Context, to room, sticker model.StickerDetail) (*event.MessageEventContent, error) {
	if known := c.stickers.get(int(sticker.ID)); known != nil {
		return known, nil
	}
	data, kind, err := c.stickerPicture(ctx, sticker)
	if err != nil {
		return nil, err
	}
	file, err := to.upload(ctx, data, "sticker."+strings.TrimPrefix(kind, "image/"), kind)
	if err != nil {
		return nil, err
	}
	content := file.content("", cmp.Or(strings.TrimSpace(sticker.Text), "Sticker"))
	content.FileName = ""
	content.Info.Width, content.Info.Height = stickerSize, stickerSize
	content.Info.BridgedSticker = stickerInfo(sticker)
	if content.File == nil {
		c.stickers.mu.Lock()
		if c.stickers.known == nil {
			c.stickers.known = map[int]event.MessageEventContent{}
		}
		c.stickers.known[int(sticker.ID)] = *content
		c.stickers.mu.Unlock()
		return c.stickers.get(int(sticker.ID)), nil
	}
	return content, nil
}

const stickerSize = 130

// stickerPicture gets a sticker, moving if it can be.
func (c *ZaloClient) stickerPicture(ctx context.Context, sticker model.StickerDetail) (data []byte, kind string, err error) {
	if sprite := sticker.StickerSpriteURL; sprite != "" && sticker.TotalFrames > 1 && sticker.StickerWebpURL == "" {
		data, _, err = fetch(ctx, sprite, maxPicture)
		if err == nil {
			width, height := pictureSize(data)
			columns, rows := grid(width, height, int(sticker.TotalFrames))
			each := time.Duration(sticker.Duration) * time.Millisecond
			if each <= 0 || each > time.Second {
				each = 100 * time.Millisecond
			}
			if columns > 0 {
				c.stickers.moving.Lock()
				data, err = ffmpeg.Animate(ctx, data, columns, rows, each)
				c.stickers.moving.Unlock()
				if err == nil {
					return data, "image/webp", nil
				}
			}
		}
		if err != nil {
			c.login.Log.Err(err).Msg("Failed to make a sticker move")
		}
	}
	err = errors.New("the sticker has no picture")
	for _, address := range []string{sticker.StickerWebpURL, sticker.StickerURL} {
		if address == "" {
			continue
		}
		if data, kind, err = fetch(ctx, address, maxPicture); err == nil && isPicture(kind) {
			return data, kind, nil
		} else if err == nil {
			err = fmt.Errorf("unexpected kind of file: %s", kind)
		}
	}
	return nil, "", err
}

// grid finds out how the square pictures of a moving sticker are put together. It returns 0 if they don't fit.
func grid(width, height, frames int) (columns, rows int) {
	if frames <= 0 || width <= 0 || height <= 0 {
		return 0, 0
	}
	side := int(math.Round(math.Sqrt(float64(width) * float64(height) / float64(frames))))
	if side == 0 || width%side != 0 || height%side != 0 || width/side*(height/side) != frames {
		return 0, 0
	}
	return width / side, height / side
}

// place reads where someone is. It returns nil if that isn't in the message.
func place(attachment model.AttachmentContent) *event.MessageEventContent {
	for _, source := range []string{attachment.Params, attachment.Description} {
		var where map[string]any
		decoder := json.NewDecoder(strings.NewReader(source))
		decoder.UseNumber()
		if decoder.Decode(&where) != nil {
			continue
		}
		latitude, longitude := number(where, "latitude", "lat"), number(where, "longitude", "lng", "lon", "long")
		if latitude == "" || longitude == "" {
			continue
		}
		words := []string{"📍 Location"}
		if title := strings.TrimSpace(attachment.Title); title != "" {
			words[0] = "📍 " + title
		}
		words = append(words, "https://maps.google.com/?q="+latitude+","+longitude)
		return &event.MessageEventContent{
			MsgType: event.MsgLocation, Body: strings.Join(words, "\n"), GeoURI: "geo:" + latitude + "," + longitude,
			Mentions: &event.Mentions{},
		}
	}
	return nil
}

func number(values map[string]any, names ...string) string {
	for _, name := range names {
		switch value := values[name].(type) {
		case json.Number:
			return value.String()
		case string:
			if _, err := json.Number(value).Float64(); err == nil {
				return value
			}
		}
	}
	return ""
}
