package connector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/panoti/mautrix-zalo/pkg/ffmpeg"
	"github.com/panoti/mautrix-zalo/pkg/msgconv"
	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/panoti/zca-go/model"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/event"
)

// outgoing is a file on its way to Zalo.
type outgoing struct {
	account Account
	chat    model.ID
	kind    model.ThreadType
	content *event.MessageEventContent
	name    string
	data    []byte
	mime    string // by its first bytes
	caption msgconv.Text
}

// sendTimeout is for the upload of one file. Zalo says over the live connection when a file has arrived, which may
// never happen.
const sendTimeout = 10 * time.Minute

// sendMedia sends a picture, a video, a voice message, a sticker or a file.
func (c *ZaloClient) sendMedia(ctx context.Context, account Account, content *event.MessageEventContent, chat model.ID, kind model.ThreadType) (model.ID, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if id, sent, err := c.sendZaloSticker(ctx, account, content, chat, kind); sent {
		return id, err
	}
	if content.Info != nil && int64(content.Info.Size) > c.maxFile() {
		return "", notSent{errTooBig}
	}
	data, err := c.connector.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return "", notSent{fmt.Errorf("failed to get the file from Matrix: %w", err)}
	}
	if int64(len(data)) > c.maxFile() {
		return "", notSent{errTooBig}
	}
	o := &outgoing{
		account: account, chat: chat, kind: kind, content: content, data: data, mime: sniff(data),
		name: path.Base(strings.ReplaceAll(strings.TrimSpace(content.GetFileName()), `\`, "/")),
	}
	if content.MsgType == event.CapMsgSticker {
		o.name = "sticker"
	} else if content.GetCaption() != "" {
		o.caption = c.toZalo(ctx, content)
		if kind != model.ThreadGroup {
			o.caption.Mentions = nil
		}
	}
	switch {
	case content.MsgType == event.MsgImage || content.MsgType == event.CapMsgSticker:
		return c.sendPicture(ctx, o)
	case content.MsgType == event.MsgVideo:
		id, err := c.sendVideo(ctx, o)
		if !canBeFile(err) {
			return id, err
		}
		c.login.Log.Err(err).Msg("Sending a video as a file")
	case content.MsgType == event.MsgAudio && content.MSC3245Voice != nil:
		id, err := c.sendVoice(ctx, o)
		if !canBeFile(err) {
			return id, err
		}
		c.login.Log.Err(err).Msg("Sending a voice message as a file")
	}
	return c.sendFile(ctx, o)
}

// sendZaloSticker sends a sticker that is one of Zalo's. sent is false if it should go as a picture instead: it is from
// somewhere else, or Zalo refused it.
func (c *ZaloClient) sendZaloSticker(ctx context.Context, account Account, content *event.MessageEventContent, chat model.ID, kind model.ThreadType) (id model.ID, sent bool, err error) {
	set, sticker, stickerType, ok := parseSticker(content.Info)
	if content.MsgType != event.CapMsgSticker || !ok {
		return "", false, nil
	}
	answer, err := account.SendSticker(ctx, sticker, set, stickerType, chat, kind)
	if _, refused := errors.AsType[*zca.APIError](err); refused {
		c.login.Log.Err(err).Msg("Zalo refused a sticker, sending it as a picture")
		return "", false, nil
	}
	return answer.MsgID, true, err
}

var errAsFile = errors.New("this kind of file can only be sent as a file")

// canBeFile says whether to try again with a plain file: not if the message may have been sent.
func canBeFile(err error) bool {
	_, refused := errors.AsType[*zca.APIError](err)
	return refused || errors.Is(err, errAsFile)
}

// withEnding makes sure that the name says what kind of file it is, because Zalo goes by that.
func withEnding(name string, allowed ...string) string {
	ending := strings.ToLower(path.Ext(name))
	for _, each := range allowed {
		if ending == each {
			return name
		}
	}
	return strings.TrimSuffix(cmp.Or(name, "file"), path.Ext(name)) + allowed[0]
}

func (c *ZaloClient) sendPicture(ctx context.Context, o *outgoing) (model.ID, error) {
	switch o.mime {
	case "image/jpeg":
		o.name = withEnding(o.name, ".jpg", ".jpeg")
	case "image/png", "image/gif", "image/webp":
		o.name = withEnding(o.name, "."+strings.TrimPrefix(o.mime, "image/"))
	default:
		data, err := ffmpeg.JPEG(ctx, o.data, 0)
		if err != nil {
			c.login.Log.Err(err).Msg("Sending a picture as a file")
			return c.sendFile(ctx, o)
		}
		o.data, o.name = data, withEnding(o.name, ".jpg")
	}
	content := model.MessageContent{Attachments: []model.AttachmentSource{{Name: o.name, Data: o.data}}}
	if o.mime == "image/gif" { // its words would become a message in front of it
		return c.sendWithText(ctx, o, content)
	}
	content.Msg, content.Mentions = o.caption.Text, o.caption.Mentions
	return firstID(o.account.SendMessage(ctx, content, o.chat, o.kind))
}

func (c *ZaloClient) sendFile(ctx context.Context, o *outgoing) (model.ID, error) {
	name := cmp.Or(o.name, "file")
	if path.Ext(name) == "" {
		name += ".bin"
	}
	return c.sendWithText(ctx, o, model.MessageContent{Attachments: []model.AttachmentSource{{Name: name, Data: o.data}}})
}

// sendWithText sends a file, then its words as a message of their own. Matrix has both in one message already, so the
// copy of the words that comes back is left out.
func (c *ZaloClient) sendWithText(ctx context.Context, o *outgoing, content model.MessageContent) (model.ID, error) {
	id, err := firstID(o.account.SendMessage(ctx, content, o.chat, o.kind))
	if err != nil || o.caption.Text == "" {
		return id, err
	}
	key := echoOfText(o.kind, o.chat, o.caption.Text)
	c.echoes.expect(key)
	words := model.MessageContent{Msg: o.caption.Text, Styles: o.caption.Styles, Mentions: o.caption.Mentions}
	if _, err := o.account.SendMessage(ctx, words, o.chat, o.kind); err != nil {
		c.echoes.seen(key)
		return "", fmt.Errorf("the file was sent, but not the words with it: %w", err)
	}
	return id, nil
}

func firstID(answer api.SendMessageResponse, err error) (model.ID, error) {
	if err != nil {
		return "", err
	}
	if len(answer.Attachments) == 0 {
		return "", nil
	}
	return answer.Attachments[0].MsgID, nil
}

func (o *outgoing) upload(ctx context.Context, name string, data []byte) (api.UploadedAttachment, error) {
	files, err := o.account.UploadAttachment(ctx, []model.AttachmentSource{{Name: name, Data: data}}, o.chat, o.kind)
	if err != nil {
		// Not the name of the file, which can be private.
		zerolog.Ctx(ctx).Err(err).Int("size", len(data)).Str("ending", path.Ext(name)).Msg("An upload to Zalo failed")
		return api.UploadedAttachment{}, err
	}
	if len(files) != 1 {
		return api.UploadedAttachment{}, errors.New("Zalo didn't say where the file is")
	}
	return files[0], nil
}

func (c *ZaloClient) sendVoice(ctx context.Context, o *outgoing) (model.ID, error) {
	voice, err := ffmpeg.Voice(ctx, o.data)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errAsFile, err)
	}
	// Not as any other file: Zalo's apps play only what comes from its server for voice messages.
	file, err := o.account.UploadVoice(ctx, model.AttachmentSource{Name: "voice.aac", Data: voice}, o.chat, o.kind)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Int("size", len(voice)).Msg("An upload of a voice message to Zalo failed")
		return "", err
	}
	sent, err := o.account.SendVoice(ctx, api.SendVoiceOptions{VoiceURL: file.FileURL}, o.chat, o.kind)
	return sent.MsgID, err
}

func (c *ZaloClient) sendVideo(ctx context.Context, o *outgoing) (model.ID, error) {
	video := o.data
	switch o.mime {
	case "video/mp4":
	case "video/quicktime":
		var err error
		if video, err = ffmpeg.MP4(ctx, video); err != nil {
			return "", fmt.Errorf("%w: %w", errAsFile, err)
		}
	default:
		return "", fmt.Errorf("%w: %s", errAsFile, o.mime)
	}
	info := o.content.GetInfo()
	options := api.SendVideoOptions{Msg: o.caption.Text, Width: info.Width, Height: info.Height, Duration: info.Duration}
	if options.Duration == 0 {
		options.Duration = int(ffmpeg.Duration(ctx, video).Milliseconds())
	}
	preview, err := ffmpeg.JPEG(ctx, video, 640)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errAsFile, err)
	}
	if options.Width == 0 || options.Height == 0 {
		options.Width, options.Height = pictureSize(preview)
	}
	picture, err := o.upload(ctx, "preview.jpg", preview)
	if err != nil {
		return "", err
	}
	options.ThumbnailURL = cmp.Or(picture.NormalURL, picture.HDURL, picture.ThumbURL)
	file, err := o.upload(ctx, withEnding(o.name, ".mp4"), video)
	if err != nil {
		return "", err
	}
	options.VideoURL = file.FileURL
	sent, err := o.account.SendVideo(ctx, options, o.chat, o.kind)
	return sent.MsgID, err
}
