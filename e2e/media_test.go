//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// make lets ffmpeg invent a file.
func (w *world) make(name string, args ...string) []byte {
	w.t.Helper()
	path := filepath.Join(w.dir, name)
	if out, err := exec.Command("ffmpeg", append(append([]string{"-loglevel", "error", "-y", "-f", "lavfi"}, args...), path)...).CombinedOutput(); err != nil {
		w.t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	return data
}

// offer puts a file on a server of the pretend Zalo.
func (w *world) offer(name string, data []byte) string {
	w.t.Helper()
	address := "http://" + fakeAt + "/file/" + name
	request, _ := http.NewRequest("PUT", address, bytes.NewReader(data))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		w.t.Fatal(err)
	}
	response.Body.Close()
	return address
}

func (w *world) any(check func(*event.Event) bool) *event.Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.events {
		if check(e) {
			return e
		}
	}
	return nil
}

// file waits for a file of one kind in a room and downloads it. seen are those that a test knows already.
func (w *world) file(room id.RoomID, sender id.UserID, kind event.Type, msgType event.MessageType, seen map[id.EventID]bool) (*event.MessageEventContent, []byte) {
	w.t.Helper()
	var found *event.Event
	w.eventually("a file: "+kind.Type+" "+string(msgType), func() bool {
		found = w.any(func(e *event.Event) bool {
			return e.RoomID == room && e.Sender == sender && e.Type == kind && !seen[e.ID] && e.Content.AsMessage().MsgType == msgType
		})
		return found != nil
	})
	seen[found.ID] = true
	content := found.Content.AsMessage()
	return content, w.fetch(content.URL)
}

func (w *world) fetch(uri id.ContentURIString) []byte {
	w.t.Helper()
	data, err := w.client.DownloadBytes(context.Background(), uri.ParseOrIgnore())
	if err != nil {
		w.t.Fatalf("%s: %v", uri, err)
	}
	return data
}

func (w *world) calls(name string) (args []json.RawMessage) {
	w.t.Helper()
	for _, c := range w.state().Calls {
		if c.Name == name {
			args = append(args, c.Args)
		}
	}
	return args
}

func has(args []json.RawMessage, parts ...string) bool {
	for _, each := range args {
		all := true
		for _, part := range parts {
			all = all && bytes.Contains(each, []byte(part))
		}
		if all {
			return true
		}
	}
	return false
}

func text(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// media sends every kind of file in both directions.
func (w *world) media(an id.RoomID) {
	t, me, them := w.t, w.client.UserID, ghost("9991")
	seen := map[id.EventID]bool{}
	photo := w.make("a.jpg", "-i", "testsrc=d=1:s=320x200", "-frames:v", "1")
	voice := w.make("a.aac", "-i", "sine=d=2", "-c:a", "aac", "-ac", "1", "-ar", "44100")
	video := w.make("a.mp4", "-i", "testsrc=d=1:s=320x200:r=10", "-pix_fmt", "yuv420p")
	w.offer("still.png", w.make("still.png", "-i", "testsrc=d=1:s=130x130", "-frames:v", "1"))
	w.offer("sprite.png", w.make("sprite.png", "-i", "testsrc=d=1:s=260x130", "-frames:v", "1"))
	w.offer("p.jpg", photo)
	receive := func(msgType string, content map[string]any) {
		w.receive(0, "9991", "0", content, map[string]any{"msgType": msgType})
	}

	// From Zalo. The photo has an address for JPEG XL, which is not used.
	receive("chat.photo", map[string]any{"title": "đẹp không", "params": text(map[string]any{"hd": "http://" + fakeAt + "/file/p.jxl", "width": 320, "height": 200})})
	c, data := w.file(an, them, event.EventMessage, event.MsgImage, seen)
	if !bytes.Equal(data, photo) || c.Body != "đẹp không" || c.FileName != "photo.jpeg" || c.Info.MimeType != "image/jpeg" || c.Info.Width != 320 || c.Info.Size != len(photo) {
		t.Errorf("photo: %d bytes, %+v %+v", len(data), c, c.Info)
	}
	receive("chat.voice", map[string]any{"href": w.offer("v.aac", voice), "params": `{"duration":2000,"waveformSamples":[10,20,5]}`})
	c, data = w.file(an, them, event.EventMessage, event.MsgAudio, seen)
	if c.MSC3245Voice == nil || c.MSC1767Audio == nil || len(c.MSC1767Audio.Waveform) != 3 || c.Info.Duration != 2000 || c.Info.MimeType != "audio/mp4" || string(data[4:8]) != "ftyp" {
		t.Errorf("voice: %+v %+v", c, c.Info)
	}
	receive("chat.video.msg", map[string]any{"href": w.offer("v.mp4", video), "thumb": "http://" + fakeAt + "/file/p.jpg", "params": `{"duration":1000,"video_width":320,"video_height":200}`})
	c, data = w.file(an, them, event.EventMessage, event.MsgVideo, seen)
	if !bytes.Equal(data, video) || c.Info.Duration != 1000 || c.Info.Height != 200 || !bytes.Equal(w.fetch(c.Info.ThumbnailURL), photo) || c.Info.ThumbnailInfo.Width != 320 {
		t.Errorf("video: %+v %+v", c, c.Info)
	}
	receive("share.file", map[string]any{"title": "Báo cáo.csv", "href": w.offer("f", []byte("a,b\n1,2\n"))})
	c, data = w.file(an, them, event.EventMessage, event.MsgFile, seen)
	if string(data) != "a,b\n1,2\n" || c.Body != "Báo cáo.csv" || c.Info.MimeType != "text/csv" {
		t.Errorf("file: %q %+v %+v", data, c, c.Info)
	}
	for range 2 {
		receive("chat.sticker", map[string]any{"id": 11, "catId": 1, "type": 7})
		c, data = w.file(an, them, event.EventSticker, "", seen)
		if c.Info.MimeType != "image/webp" || bytes.Count(data, []byte("ANMF")) != 2 || c.Body != "vui" ||
			c.Info.BridgedSticker == nil || c.Info.BridgedSticker.ID != "1/11/7" {
			t.Errorf("sticker: %d bytes, %+v %+v", len(data), c, c.Info)
		}
	}
	if n := len(w.calls("sticker")); n != 1 {
		t.Errorf("the same sticker was looked up %d times", n)
	}

	// To Zalo.
	send := func(msgType event.MessageType, kind event.Type, name, caption, mime string, data []byte, more func(*event.MessageEventContent)) id.EventID {
		t.Helper()
		answer, err := w.client.UploadMedia(context.Background(), mautrix.ReqUploadMedia{ContentBytes: data, ContentType: mime, FileName: name})
		if err != nil {
			t.Fatal(err)
		}
		content := &event.MessageEventContent{MsgType: msgType, Body: name, URL: answer.ContentURI.CUString(), Info: &event.FileInfo{MimeType: mime, Size: len(data)}}
		if caption != "" {
			content.Body, content.FileName = caption, name
		}
		if more != nil {
			more(content)
		}
		sent, err := w.client.SendMessageEvent(context.Background(), an, kind, content)
		if err != nil {
			t.Fatal(err)
		}
		return sent.EventID
	}
	last := func(n int) (msg, name string, data []byte) {
		t.Helper()
		w.eventually("the file in Zalo", func() bool { return len(w.state().Sent) >= n })
		message := w.state().Sent[n-1]
		if len(message.Files) != 1 {
			return message.Content.Msg, "", nil
		}
		return message.Content.Msg, message.Files[0].Name, message.Files[0].Data
	}
	n := len(w.state().Sent)
	send(event.MsgImage, event.EventMessage, "IMG 1.JPG", "nhìn nè", "image/jpeg", photo, nil)
	if msg, name, data := last(n + 1); msg != "nhìn nè" || name != "IMG 1.JPG" || !bytes.Equal(data, photo) {
		t.Errorf("sent photo: %q %q %d bytes", msg, name, len(data))
	}
	send("", event.EventSticker, "mèo", "", "image/webp", w.make("s.webp", "-i", "testsrc=d=1:s=64x64", "-frames:v", "1"), nil)
	if _, name, _ := last(n + 2); name != "sticker.webp" {
		t.Errorf("sent sticker: %q", name)
	}
	send(event.MsgFile, event.EventMessage, "a.pdf", "đọc kỹ", "application/pdf", []byte("%PDF-1.4 made up"), nil)
	if _, name, data := last(n + 3); name != "a.pdf" || string(data) != "%PDF-1.4 made up" {
		t.Errorf("sent file: %q %q", name, data)
	}
	if msg, _, _ := last(n + 4); msg != "đọc kỹ" {
		t.Errorf("the words of the file: %q", msg)
	}
	send(event.MsgAudio, event.EventMessage, "v.ogg", "", "audio/ogg", w.make("v.ogg", "-i", "sine=d=1", "-c:a", "libopus"), func(c *event.MessageEventContent) {
		c.MSC3245Voice = &event.MSC3245Voice{}
	})
	w.eventually("the voice message in Zalo", func() bool { return has(w.calls("voice"), "voice.aac") && has(w.calls("uploadVoice"), "voice.aac") })
	send(event.MsgVideo, event.EventMessage, "m.mp4", "phim", "video/mp4", video, nil)
	w.eventually("the video in Zalo", func() bool {
		return has(w.calls("video"), "m.mp4", `"Msg":"phim"`, "preview.jpg", `"Duration":1000`, `"Width":320`, `"Height":200`)
	})
	w.send(an, &event.MessageEventContent{MsgType: event.MsgLocation, Body: "Nhà", GeoURI: "geo:10.5,106.25"})
	if msg, _, _ := last(n + 5); !strings.HasSuffix(msg, "?q=10.5,106.25") {
		t.Errorf("sent place: %q", msg)
	}
	// Nothing of that comes back as a second message.
	w.once(an, "đọc kỹ")
	w.once(an, "nhìn nè")
	w.once(an, "phim")
	if w.any(func(e *event.Event) bool {
		return e.Sender == me && e.Type == event.EventMessage && strings.Contains(e.Content.AsMessage().Body, "example.com/a.pdf")
	}) != nil {
		t.Error("a sent file came back")
	}
}

// actions are reactions, recalls, what was seen, typing and the settings of a group.
func (w *world) actions(an, group id.RoomID) {
	t, me, them, ctx := w.t, w.client.UserID, ghost("9991"), context.Background()
	number := w.receive(0, "9991", "0", "thả tim đi", nil)
	theirs := w.message(an, them, "thả tim đi").ID
	mine := w.say(an, "của tôi")
	w.eventually("my message in Zalo", func() bool { s := w.state().Sent; return s[len(s)-1].Content.Msg == "của tôi" })
	react := func(from, icon string) {
		w.zalo("POST", "/reaction", map[string]any{"Kind": 0, "Data": map[string]any{
			"uidFrom": from, "idTo": "9991", "content": map[string]any{"rIcon": icon, "rMsg": []any{map[string]any{"gMsgID": number, "cMsgID": "77" + number}}},
		}}, nil)
	}
	reaction := func(sender id.UserID, target id.EventID, emoji string) *event.Event {
		return w.any(func(e *event.Event) bool {
			return e.Type == event.EventReaction && e.Sender == sender && e.Content.AsReaction().RelatesTo.EventID == target && e.Content.AsReaction().RelatesTo.Key == emoji
		})
	}
	gone := func(target id.EventID) bool {
		e, err := w.client.GetEvent(ctx, an, target)
		return err == nil && e.Unsigned.RedactedBecause != nil
	}

	// From Zalo: two of them, then all taken back.
	react("9991", "/-heart")
	react("9991", ":>")
	w.eventually("two reactions", func() bool { return reaction(them, theirs, "❤️") != nil && reaction(them, theirs, "😆") != nil })
	react("9991", "")
	w.eventually("both to go", func() bool {
		return gone(reaction(them, theirs, "❤️").ID) && gone(reaction(them, theirs, "😆").ID)
	})

	// From here: two, then one of them taken back. Zalo only takes back all, so the other one is made again.
	heart, err := w.client.SendReaction(ctx, an, theirs, "❤")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.SendReaction(ctx, an, theirs, "👍🏽"); err != nil {
		t.Fatal(err)
	}
	w.eventually("the reactions in Zalo", func() bool {
		return has(w.calls("react"), `"/-heart"`, number) && has(w.calls("react"), `"/-strong"`, number)
	})
	if _, err := w.client.RedactEvent(ctx, an, heart.EventID); err != nil {
		t.Fatal(err)
	}
	w.eventually("the reactions to be put right", func() bool { return len(w.calls("react")) == 4 })
	if calls := w.calls("react")[2:]; !has(calls[:1], `"icon":""`) || !has(calls[1:], `"/-strong"`) {
		t.Errorf("taking back one of two: %s", calls)
	}
	if _, err := w.client.SendReaction(ctx, an, theirs, "🦖"); err != nil {
		t.Fatal(err)
	}
	w.message(an, bot, "no reaction like")
	time.Sleep(time.Second)
	if n := len(w.calls("react")); n != 4 {
		t.Errorf("%d reactions in Zalo, want 4", n)
	}
	if e := w.any(func(e *event.Event) bool {
		return e.Type == event.EventReaction && e.Sender == me && e.Content.Raw["fi.mau.double_puppet_source"] != nil
	}); e != nil {
		t.Errorf("an own reaction came back: %v", e.Content.Raw)
	}

	// Recall what was sent from here.
	if _, err := w.client.RedactEvent(ctx, an, mine); err != nil {
		t.Fatal(err)
	}
	w.eventually("the recall in Zalo", func() bool { return len(w.calls("undo")) == 1 })

	// Seen and typing.
	if err := w.client.SendReceipt(ctx, an, theirs, event.ReceiptTypeRead, nil); err != nil {
		t.Fatal(err)
	}
	w.eventually("the message to be seen in Zalo", func() bool { return has(w.calls("seen"), `"msgId":"`+number+`"`, `"uidFrom":"9991"`) })
	if _, err := w.client.UserTyping(ctx, an, true, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	w.eventually("the typing in Zalo", func() bool { return len(w.calls("typing")) > 0 })

	// The group: its creator may rename it.
	if _, err := w.client.SendStateEvent(ctx, group, event.StateRoomName, "", &event.RoomNameEventContent{Name: "Tên mới"}); err != nil {
		t.Fatal(err)
	}
	w.eventually("the new name in Zalo", func() bool { return has(w.calls("name"), "Tên mới") })
	icon, err := w.client.UploadMedia(ctx, mautrix.ReqUploadMedia{ContentBytes: w.make("i.png", "-i", "testsrc=d=1:s=64x64", "-frames:v", "1"), ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.client.SendStateEvent(ctx, group, event.StateRoomAvatar, "", &event.RoomAvatarEventContent{URL: icon.ContentURI.CUString()}); err != nil {
		t.Fatal(err)
	}
	w.eventually("the new picture in Zalo", func() bool { return has(w.calls("avatar"), "avatar.png") })
}
