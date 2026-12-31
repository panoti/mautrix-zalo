//go:build e2e

// Package e2e runs the bridge with a real Matrix server and database and a pretend Zalo. See .github/workflows/ci.yml.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
)

const (
	domain = "bridge.test"
	bot    = id.UserID("@zalobot:" + domain)
	fakeAt = "127.0.0.1:29342"
)

func ghost(uid string) id.UserID { return id.UserID("@zalo_" + uid + ":" + domain) }

// world is everything a test sees of Matrix, kept up to date by a sync loop.
type world struct {
	t      *testing.T
	client *mautrix.Client
	dir    string
	bridge *exec.Cmd
	exited chan error

	mu     sync.Mutex
	events []*event.Event
	joined map[id.RoomID]bool
	unread map[id.RoomID]int
}

func env(t *testing.T, name string) string {
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s is not set", name)
	}
	return value
}

func newWorld(t *testing.T) *world {
	server := env(t, "MATRIX_URL")
	client, err := mautrix.NewClient(server, "", "")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, client: client, dir: t.TempDir(), joined: map[id.RoomID]bool{}, unread: map[id.RoomID]int{}}
	w.register(server)
	syncer := client.Syncer.(*mautrix.DefaultSyncer)
	syncer.OnSync(func(_ context.Context, answer *mautrix.RespSync, _ string) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		for room, news := range answer.Rooms.Join {
			w.joined[room] = true
			if news.UnreadNotifications != nil {
				w.unread[room] = news.UnreadNotifications.NotificationCount
			}
		}
		for room := range answer.Rooms.Invite {
			if !w.joined[room] {
				w.joined[room] = true
				go func() { _, _ = client.JoinRoomByID(context.Background(), room) }()
			}
		}
		return true
	})
	syncer.OnEvent(func(_ context.Context, e *event.Event) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !slices.ContainsFunc(w.events, func(known *event.Event) bool { return known.ID != "" && known.ID == e.ID }) {
			w.events = append(w.events, e)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = client.SyncWithContext(ctx) }()
	return w
}

// register makes the first account of the server, which is its admin.
func (w *world) register(server string) {
	body := map[string]any{"username": "owner", "password": "made-up-password", "inhibit_login": false}
	var answer struct {
		Session     string      `json:"session"`
		UserID      id.UserID   `json:"user_id"`
		DeviceID    id.DeviceID `json:"device_id"`
		AccessToken string      `json:"access_token"`
		Error       string      `json:"error"`
	}
	for range 2 {
		data, _ := json.Marshal(body)
		response, err := http.Post(server+"/_matrix/client/v3/register", "application/json", bytes.NewReader(data))
		if err != nil {
			w.t.Fatal(err)
		}
		err = json.NewDecoder(response.Body).Decode(&answer)
		response.Body.Close()
		if err != nil {
			w.t.Fatal(err)
		}
		if answer.AccessToken != "" {
			w.client.UserID, w.client.DeviceID, w.client.AccessToken = answer.UserID, answer.DeviceID, answer.AccessToken
			return
		}
		body["auth"] = map[string]string{
			"type": "m.login.registration_token", "token": env(w.t, "MATRIX_REGISTRATION_TOKEN"), "session": answer.Session,
		}
	}
	w.t.Fatalf("no account: %s", answer.Error)
}

// eventually waits for something. what is for the message when it doesn't happen.
func (w *world) eventually(what string, check func() bool) {
	w.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if check() {
			return
		}
		select {
		case err := <-w.exited:
			w.t.Fatalf("the bridge stopped (%v) before: %s", err, what)
		default:
		}
	}
	w.dump()
	w.t.Fatalf("waited too long for: %s", what)
}

func (w *world) dump() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.events[max(0, len(w.events)-40):] {
		if e.Type == event.EventMessage || e.Type == event.StateMember || e.Type == event.EventRedaction {
			w.t.Logf("%.8s %s %s %.300v", e.RoomID, e.Sender, e.Type.Type, e.Content.Raw)
		}
	}
}

// find returns the messages of a room with this in their text. An empty room means any.
func (w *world) find(room id.RoomID, sender id.UserID, part string) (found []*event.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.events {
		if e.Type == event.EventMessage && (room == "" || e.RoomID == room) && (sender == "" || e.Sender == sender) &&
			strings.Contains(e.Content.AsMessage().Body, part) {
			found = append(found, e)
		}
	}
	return found
}

func (w *world) message(room id.RoomID, sender id.UserID, part string) *event.Event {
	w.t.Helper()
	var found []*event.Event
	w.eventually(fmt.Sprintf("a message from %s with %q", sender, part), func() bool {
		found = w.find(room, sender, part)
		return len(found) > 0
	})
	return found[0]
}

func (w *world) send(room id.RoomID, content any) id.EventID {
	w.t.Helper()
	answer, err := w.client.SendMessageEvent(context.Background(), room, event.EventMessage, content)
	if err != nil {
		w.t.Fatal(err)
	}
	return answer.EventID
}

func (w *world) say(room id.RoomID, text string) id.EventID {
	w.t.Helper()
	return w.send(room, &event.MessageEventContent{MsgType: event.MsgText, Body: text})
}

// zalo talks to the pretend Zalo.
func (w *world) zalo(method, path string, body, answer any) {
	w.t.Helper()
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(method, "http://"+fakeAt+path, bytes.NewReader(data))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		w.t.Fatal(err)
	}
	defer response.Body.Close()
	text, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK {
		w.t.Fatalf("%s: %s", path, text)
	}
	if answer != nil {
		if err := json.Unmarshal(text, answer); err != nil {
			w.t.Fatal(err)
		}
	}
}

type state struct {
	Sent []struct {
		Content struct {
			Msg    string `json:"msg"`
			Styles []struct {
				Start, Len int
				St         string
			} `json:"styles"`
			Mentions []struct {
				Pos, Len int
				UID      string
			} `json:"mentions"`
			Quote *struct {
				Content  any    `json:"content"`
				MsgID    string `json:"msgId"`
				CliMsgID string `json:"cliMsgId"`
				UIDFrom  string `json:"uidFrom"`
			} `json:"quote"`
		}
		Files []struct {
			Name string
			Data []byte
		}
		Chat string
		Kind int
	} `json:"sent"`
	Calls []struct {
		Name, Chat string
		Args       json.RawMessage
	} `json:"calls"`
	Logins    int  `json:"logins"`
	Connected bool `json:"connected"`
}

func (w *world) state() (s state) {
	w.zalo("GET", "/state", nil, &s)
	return s
}

// receive makes a message arrive from Zalo. kind is 1 for the group.
func (w *world) receive(kind int, from, to string, content any, more map[string]any) (msgID string) {
	w.t.Helper()
	data := map[string]any{"uidFrom": from, "idTo": to, "content": content}
	for k, v := range more {
		data[k] = v
	}
	w.zalo("POST", "/message", map[string]any{"Kind": kind, "Data": data}, &msgID)
	return msgID
}

func (w *world) startBridge() {
	w.t.Helper()
	log, err := os.OpenFile(env(w.t, "TEST_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		w.t.Fatal(err)
	}
	defer log.Close()
	w.bridge = exec.Command(env(w.t, "TEST_BRIDGE"), "--no-update", "-c", filepath.Join(w.dir, "config.yaml"))
	w.bridge.Stdout, w.bridge.Stderr = log, log
	w.bridge.Env = append(os.Environ(),
		"GORACE=exitcode=0", // see races
		"FAKE_ADDRESS="+fakeAt, "FAKE_STATE="+filepath.Join(w.dir, "zalo.json"),
		// As in a real setup, where secrets are not in the file.
		"BRIDGE_NETWORK__SESSION_KEY="+strings.Repeat("ab", 32), "BRIDGE_DATABASE__URI="+env(w.t, "DATABASE_URL"))
	if err := w.bridge.Start(); err != nil {
		w.t.Fatal(err)
	}
	w.exited = make(chan error, 1)
	go func(bridge *exec.Cmd, exited chan<- error) { exited <- bridge.Wait() }(w.bridge, w.exited)
	w.eventually("the bridge to be ready", func() bool {
		// Not earlier: the server waits long before it tries again to reach a bridge that isn't there.
		response, err := http.Get("http://127.0.0.1:29341/_matrix/mau/ready")
		if err != nil {
			return false
		}
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	// The framework still finishes its start, and has a race with a command that comes at that moment.
	time.Sleep(500 * time.Millisecond)
}

// knownRaces are in the framework and do no harm: it sets the type of a sticker while it reports that the sticker has
// arrived, it reads the name of a new chat for its answer while it sets the name, two commands at once share what they add
// to the log, and it forgets since when a connection is down while it reads that to plan its notice about it.
var knownRaces = [][2]string{
	{"bridgev2.(*Portal).handleMatrixMessage()", "matrix.(*Connector).sendSuccessCheckpoint()"},
	{"bridgev2.(*Portal).updateName()", "commands.fnResolveIdentifier()"},
	{"zerolog.(*Logger).UpdateContext()", "commands.(*Processor).handleCommand()"},
	{"bridgev2.(*BridgeStateQueue).sendNotice()", "bridgev2.(*BridgeStateQueue).waitForTransientDisconnectReconnect()"},
}

// races fails the test for every other report of the race detector.
func (w *world) races() {
	log, err := os.ReadFile(env(w.t, "TEST_LOG"))
	if err != nil {
		w.t.Fatal(err)
	}
	for _, report := range strings.Split(string(log), "WARNING: DATA RACE\n")[1:] {
		report, _, _ = strings.Cut(report, "\n==================")
		where, _, _ := strings.Cut(report, "\nGoroutine ")
		if !slices.ContainsFunc(knownRaces, func(known [2]string) bool {
			return strings.Contains(where, known[0]) && strings.Contains(where, known[1])
		}) {
			w.t.Errorf("a data race:\n%s", report)
		}
	}
}

func (w *world) stopBridge() {
	w.t.Helper()
	_ = w.bridge.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-w.exited:
		if err != nil {
			w.t.Errorf("the bridge stopped with %v", err)
		}
	case <-time.After(30 * time.Second):
		_ = w.bridge.Process.Kill()
		w.t.Fatal("the bridge doesn't stop")
	}
}

const config = `
env_config_prefix: BRIDGE_
network:
  max_group_members: 100
  sync_chats: 2
  sync_unread_chats: 1
bridge:
  command_prefix: "!zalo"
  personal_filtering_spaces: true
  mute_only_on_create: false
  tag_only_on_create: false
  permissions:
    "@owner:bridge.test": admin
database:
  type: postgres
homeserver:
  address: %s
  domain: bridge.test
appservice:
  address: http://127.0.0.1:29341
  hostname: 127.0.0.1
  port: 29341
  id: zalo
  bot:
    username: zalobot
    displayname: Zalo bridge bot
  username_template: zalo_{{.}}
  as_token: made-up-as-token
  hs_token: made-up-hs-token
matrix:
  federate_rooms: false
backfill:
  enabled: true
  max_initial_messages: 50
  max_catchup_messages: 500
provisioning:
  shared_secret: disable
double_puppet:
  secrets:
    bridge.test: as_token:made-up-puppet-token
encryption:
  allow: true
  default: false
  msc4190: true
  self_sign: true
  pickle_key: made-up-pickle-key
logging:
  min_level: debug
  writers:
    - type: stdout
      format: json
`

const registration = `id: zalo
url: http://127.0.0.1:29341
as_token: made-up-as-token
hs_token: made-up-hs-token
sender_localpart: zalo_appservice_unused
rate_limited: false
namespaces:
    users:
        - regex: ^@zalobot:bridge\.test$
          exclusive: true
        - regex: ^@zalo_.*:bridge\.test$
          exclusive: true
de.sorunome.msc2409.push_ephemeral: true
receive_ephemeral: true
io.element.msc4190: true`

const puppets = `id: doublepuppet
url:
as_token: made-up-puppet-token
hs_token: made-up-puppet-hs-token
sender_localpart: doublepuppet_appservice_unused
rate_limited: false
namespaces:
    users:
        - regex: ^@owner:bridge\.test$
          exclusive: false`

func (w *world) registerBridge() {
	w.t.Helper()
	admins, err := w.client.ResolveAlias(context.Background(), "#admins:"+domain)
	if err != nil {
		w.t.Fatal(err)
	}
	for name, yaml := range map[string]string{"zalo": registration, "doublepuppet": puppets} {
		w.say(admins.RoomID, "!admin appservices register\n```yaml\n"+yaml+"\n```")
		w.message(admins.RoomID, "", "registered with ID: "+name)
	}
	if err := os.WriteFile(filepath.Join(w.dir, "config.yaml"), fmt.Appendf(nil, config, env(w.t, "MATRIX_URL")), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// once checks that a text is in a room one time, also a moment later.
func (w *world) once(room id.RoomID, text string) {
	w.t.Helper()
	time.Sleep(1500 * time.Millisecond)
	if n := len(w.find(room, "", text)); n != 1 {
		w.dump()
		w.t.Errorf("%q is there %d times, want 1", text, n)
	}
}

func TestBridge(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.registerBridge()
	w.startBridge()
	me := w.client.UserID
	w.prepareStickers()

	// Login with a QR code that changes once.
	created, err := w.client.CreateRoom(ctx, &mautrix.ReqCreateRoom{Preset: "trusted_private_chat", IsDirect: true, Invite: []id.UserID{bot}})
	if err != nil {
		t.Fatal(err)
	}
	admin := created.RoomID
	w.message(admin, bot, "")
	w.say(admin, "login qr")
	w.message(admin, bot, "http://zaloapp.com/qr/l?tk=zaloqr:v2_one+")
	w.zalo("POST", "/scan", nil, nil)
	w.message(admin, bot, "zaloqr:v2_two+")
	w.message(admin, bot, "Confirm the login on your phone")
	w.message(admin, bot, "Logged in as Chủ")
	w.eventually("the connection", func() bool { return w.state().Connected })
	if n := w.state().Logins; n != 0 {
		t.Errorf("the QR login was followed by %d more logins, want 0", n)
	}

	// The phone sends its latest chats once its owner agrees. What arrives meanwhile comes after the old messages.
	w.message(admin, bot, "Your phone asks")
	w.receive(0, "9993", "0", "tin mới", nil)
	time.Sleep(time.Second)
	if len(w.find("", "", "tin mới")) != 0 {
		t.Error("a new message didn't wait for the old ones")
	}
	w.zalo("POST", "/phone?say=yes", nil, nil)
	w.message(admin, bot, "2 chats have their room now")
	cuong := w.message("", ghost("9993"), "tin mới").RoomID
	w.message("", ghost("9992"), "nhóm hôm kia")
	var texts []string
	for _, e := range w.find(cuong, "", "") {
		texts = append(texts, e.Content.AsMessage().Body)
	}
	if got := strings.Join(texts, "|"); got != "hôm kia hỏi|hôm kia đáp|không có số|Hai bạn đã kết bạn|tin mới" {
		t.Errorf("the chat from the phone has %q", got)
	}
	answered := w.message(cuong, me, "hôm kia đáp")
	if answered.Content.AsMessage().RelatesTo.GetReplyTo() != w.message(cuong, ghost("9993"), "hôm kia hỏi").ID {
		t.Error("a reply from the phone lost what it replies to")
	}
	if age := time.Since(time.UnixMilli(answered.Timestamp)); age < 47*time.Hour {
		t.Errorf("a message from the phone is only %v old", age)
	}

	// Again: nothing comes twice, and a no is no harm.
	w.say(admin, "sync")
	w.message(admin, bot, "Asking your phone")
	w.zalo("POST", "/phone?say=yes", nil, nil)
	w.message(admin, bot, "2 had messages here already")
	w.once("", "nhóm hôm kia")
	w.once(cuong, "hôm kia hỏi")
	w.say(admin, "sync")
	w.zalo("POST", "/phone?say=no", nil, nil)
	w.message(admin, bot, "declined on your phone")

	// Zalo sends one of them later, now with its number.
	w.receive(0, "9993", "0", "không có số", map[string]any{"cliMsgId": "77803"})
	w.receive(0, "9993", "0", "trả lời cái không số", map[string]any{"quote": map[string]any{"globalMsgId": "803", "cliMsgId": "77803", "ownerId": "9993", "msg": "không có số"}})
	if got := w.message(cuong, ghost("9993"), "trả lời cái không số").Content.AsMessage().RelatesTo.GetReplyTo(); got != w.message(cuong, ghost("9993"), "không có số").ID {
		t.Errorf("the reply to a message without a number points to %q", got)
	}
	w.once(cuong, "không có số")

	// Start over: all rooms go, and come back from the phone.
	w.say(admin, "delete-all-portals")
	w.eventually("the rooms to go", func() bool {
		rooms, err := w.client.JoinedRooms(ctx)
		return err == nil && !slices.Contains(rooms.JoinedRooms, cuong)
	})
	// The connection drops meanwhile. It goes on by itself, and what is new still comes after the old messages.
	asked := func() int { return len(w.find(admin, bot, "Your phone asks")) }
	before := asked()
	w.say(admin, "sync")
	w.eventually("the question on the phone", func() bool { return asked() == before+1 })
	w.zalo("POST", "/drop", nil, nil)
	w.message(admin, bot, "I go on by myself")
	w.receive(0, "9993", "0", "tin lúc rớt mạng", nil)
	w.say(admin, "sync")
	w.message(admin, bot, "being asked already")
	w.zalo("POST", "/back", nil, nil)
	w.eventually("the question to come again", func() bool { return asked() == before+2 })
	time.Sleep(time.Second)
	if len(w.find("", "", "tin lúc rớt mạng")) != 0 {
		t.Error("a message from the time without a connection didn't wait for the old ones")
	}
	w.zalo("POST", "/phone?say=yes", nil, nil)
	w.eventually("the chats to come back", func() bool {
		return len(w.find("", ghost("9993"), "hôm kia hỏi")) == 2 && len(w.find("", "", "nhóm hôm kia")) == 2
	})
	again := w.message("", ghost("9993"), "tin lúc rớt mạng").RoomID
	w.once(again, "hôm kia hỏi")
	w.once(again, "tin lúc rớt mạng")
	texts = nil
	for _, e := range w.find(again, "", "") {
		texts = append(texts, e.Content.AsMessage().Body)
	}
	if again == cuong || texts[0] != "hôm kia hỏi" || texts[len(texts)-1] != "tin lúc rớt mạng" {
		t.Errorf("after the drop the chat has %q", texts)
	}

	// Asked for while there is no connection, it starts later.
	w.zalo("POST", "/drop", nil, nil)
	w.eventually("the end of the connection", func() bool { return !w.state().Connected })
	w.say(admin, "sync")
	w.message(admin, bot, "I ask your phone as soon as it is back")
	w.zalo("POST", "/back", nil, nil)
	w.eventually("the phone to be asked later", func() bool { return asked() == before+3 })
	kept := len(w.find(admin, bot, "2 had messages here already"))
	w.zalo("POST", "/phone?say=yes", nil, nil)
	w.eventually("the later sync to end", func() bool { return len(w.find(admin, bot, "2 had messages here already")) == kept+1 })

	// A chat with one person: a room appears, and a text goes both ways.
	first := w.receive(0, "9991", "0", "chào anh", nil)
	arrived := w.message("", ghost("9991"), "chào anh")
	an := arrived.RoomID
	w.say(an, "chào An")
	w.eventually("the text in Zalo", func() bool { s := w.state().Sent; return len(s) == 1 && s[0].Content.Msg == "chào An" })
	if s := w.state().Sent[0]; s.Chat != "9991" || s.Kind != 0 {
		t.Errorf("sent to the wrong chat: %+v", s)
	}
	w.once(an, "chào An")

	// Replies in both directions, first to a received message, then to one sent from here.
	reply := func(to *event.Event, text string) {
		content := &event.MessageEventContent{MsgType: event.MsgText, Body: text}
		content.SetReply(to)
		w.send(an, content)
	}
	reply(arrived, "trả lời")
	w.eventually("the reply", func() bool { return len(w.state().Sent) == 2 })
	if q := w.state().Sent[1].Content.Quote; q == nil || q.MsgID != first || q.CliMsgID != "77"+first || q.UIDFrom != "9991" || q.Content != "chào anh" {
		t.Errorf("quote: %+v", q)
	}
	reply(w.message(an, me, "chào An"), "nói thêm")
	w.eventually("the second reply", func() bool { return len(w.state().Sent) == 3 })
	mine := w.state().Sent[2].Content.Quote
	if mine == nil || mine.UIDFrom != "9990" || mine.Content != "chào An" {
		t.Fatalf("quote of our own message: %+v", mine)
	}
	w.receive(0, "9991", "0", "nghe rồi", map[string]any{"quote": map[string]any{"globalMsgId": mine.MsgID, "ownerId": "9990", "msg": "chào An", "fromD": "Chủ"}})
	if got := w.message(an, ghost("9991"), "nghe rồi").Content.AsMessage().RelatesTo.GetReplyTo(); got != w.message(an, me, "chào An").ID {
		t.Errorf("the reply from Zalo points to %q", got)
	}
	w.receive(0, "9991", "0", "về chuyện cũ", map[string]any{"quote": map[string]any{"globalMsgId": "5", "ownerId": "9991", "msg": "ngày xưa", "fromD": "An"}})
	w.message(an, ghost("9991"), "> An: ngày xưa")

	// Zalo's codes for emoji.
	w.receive(0, "9991", "0", "vui quá :v /-strong", nil)
	w.message(an, ghost("9991"), "vui quá 😃 👍️")

	// What the owner writes on the phone is theirs here too.
	w.receive(0, "0", "9991", "từ điện thoại", nil)
	w.message(an, me, "từ điện thoại")
	w.once(an, "từ điện thoại")

	// A group: name, members, history, styles and mentions.
	w.receive(1, "9992", "9999", map[string]any{"title": "@Chủ xem đậm", "action": "rtf", "params": `{"styles":[{"start":9,"len":3,"st":"b"}],"ver":0}`},
		map[string]any{"mentions": []any{map[string]any{"uid": "9990", "pos": 0, "len": 4, "type": 0}}})
	styled := w.message("", ghost("9992"), "xem đậm")
	groupRoom := styled.RoomID
	if c := styled.Content.AsMessage(); !strings.Contains(c.FormattedBody, "<strong>đậm</strong>") || !slices.Contains(c.Mentions.UserIDs, me) {
		t.Errorf("styles or mentions are lost: %q %+v", c.FormattedBody, c.Mentions)
	}
	w.once(groupRoom, "xem đậm")
	var name event.RoomNameEventContent
	if err := w.client.StateEvent(ctx, groupRoom, event.StateRoomName, "", &name); err != nil || name.Name != "Nhóm thử" {
		t.Errorf("the group is called %q: %v", name.Name, err)
	}
	members, err := w.client.JoinedMembers(ctx, groupRoom)
	if err != nil || members.Joined[ghost("9991")].DisplayName == "" || members.Joined[me].DisplayName == "" && len(members.Joined) < 4 {
		t.Errorf("members: %+v, %v", members, err)
	}
	content := format.HTMLToContent(`<a href="https://matrix.to/#/` + string(ghost("9992")) + `">Bình</a> <b>gấp</b> @room`)
	content.Mentions = &event.Mentions{UserIDs: []id.UserID{ghost("9992")}, Room: true}
	w.send(groupRoom, &content)
	w.eventually("the mention in Zalo", func() bool { return len(w.state().Sent) == 4 })
	if s := w.state().Sent[3]; s.Kind != 1 || !strings.HasSuffix(s.Content.Msg, " gấp @All") || len(s.Content.Mentions) != 2 || len(s.Content.Styles) != 1 ||
		s.Content.Mentions[0].UID != "9992" || s.Content.Mentions[1].UID != "-1" {
		t.Errorf("sent to the group: %+v", s)
	}

	// What can't be carried over says so.
	w.receive(0, "9991", "0", map[string]any{"href": "https://example.com/a.jpg", "title": ""}, map[string]any{"msgType": "chat.photo"})
	w.message(an, ghost("9991"), "Photo: https://example.com/a.jpg")
	w.send(an, &event.MessageEventContent{MsgType: event.MsgImage, Body: "a.jpg", URL: "mxc://bridge.test/a"})
	w.message(an, bot, "not bridged")
	w.say(an, "refuse")
	w.eventually("the refusal", func() bool { return len(w.find(an, bot, "made-up refusal")) == 1 })

	w.media(an)
	w.actions(an, groupRoom)
	w.stickers(admin, an, groupRoom)

	// A recall.
	wrong := w.receive(0, "9991", "0", "gửi nhầm", nil)
	taken := w.message(an, ghost("9991"), "gửi nhầm").ID
	w.receive(0, "9991", "0", map[string]any{"globalMsgId": wrong, "cliMsgId": "77" + wrong, "deleteMsg": 1}, map[string]any{"msgType": "chat.undo"})
	w.eventually("the recall", func() bool {
		e, err := w.client.GetEvent(ctx, an, taken)
		return err == nil && e.Unsigned.RedactedBecause != nil
	})

	// Zalo Web takes over: one notice, no fight, not even after a restart. Then everything that was missed, once.
	logins := w.state().Logins
	w.zalo("POST", "/kick", nil, nil)
	w.message(admin, bot, "Zalo Web was opened somewhere else")
	for i := range 5 {
		w.receive(0, "9991", "0", fmt.Sprintf("lỡ %d.", i), nil)
	}
	w.receive(1, "9992", "9999", "nhóm lỡ", nil)
	w.stopBridge()
	w.startBridge()
	time.Sleep(3 * time.Second)
	if s := w.state(); s.Connected || s.Logins != 0 {
		t.Errorf("the bridge took the session back from Zalo Web (%d logins before)", logins)
	}
	w.say(admin, "reconnect")
	w.message(an, ghost("9991"), "lỡ 4.")
	w.message(groupRoom, ghost("9992"), "nhóm lỡ")
	w.once(an, "lỡ 0.")
	last := -1
	for _, e := range w.find(an, ghost("9991"), "lỡ ") {
		var n int
		if _, err := fmt.Sscanf(e.Content.AsMessage().Body, "lỡ %d.", &n); err != nil || n != last+1 {
			t.Errorf("missed messages are out of order at %q", e.Content.AsMessage().Body)
		}
		last = n
	}
	for _, text := range []string{"chào anh", "chào An", "xem đậm", "từ điện thoại"} {
		w.once("", text)
	}
	if n := len(w.find(an, "", "gửi nhầm")); n != 1 {
		t.Error("a recalled message came back")
	}

	// A restart alone needs no code and no reconnect.
	w.stopBridge()
	w.startBridge()
	w.eventually("the connection after a restart", func() bool { s := w.state(); return s.Connected && s.Logins == 1 })
	w.stickersStay()

	// A chat with someone new, by phone number.
	w.say(admin, "start-chat 0900 000 001")
	w.eventually("the room of a new person", func() bool {
		return w.any(func(e *event.Event) bool {
			return e.Type == event.StateMember && e.GetStateKey() == string(ghost("9994")) && e.Content.AsMember().Membership == event.MembershipJoin
		}) != nil
	})
	w.say(admin, "start-chat 0900 000 002")
	w.message(admin, bot, "Zalo finds nobody")

	// Open a chat by name, with accents left out.
	w.say(admin, "open duong")
	w.message(admin, bot, "Opened Đường Bình")
	w.say(admin, "open nobody")
	w.message(admin, bot, "No friend or group")

	w.oldReactions(admin, again)
	w.settings(an)
	w.pinnedChats(admin, an, groupRoom, again)
	w.pinnedMessages(an, groupRoom, again)
	w.unreadChats(admin, an)

	w.say(admin, "logout 9990")
	w.eventually("the end of the connection", func() bool { return !w.state().Connected })
	w.stopBridge()
	w.races()
}
