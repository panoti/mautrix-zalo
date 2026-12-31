// Package connector is the Zalo side of the bridge, for the mautrix framework bridgev2.
package connector

import (
	"cmp"
	"context"
	"crypto/cipher"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/model"
	"go.mau.fi/util/configupgrade"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

// Config is the "network" part of the settings.
type Config struct {
	// SessionKey encrypts the Zalo session in the database: 64 hexadecimal characters.
	SessionKey string `yaml:"session_key"`
	// MaxGroupMembers is how many members of a group are added to a new room. The others appear when they write.
	MaxGroupMembers int `yaml:"max_group_members"`
	// SyncChats is how many of the latest chats the phone is asked for after a login. 0 turns that off.
	SyncChats int `yaml:"sync_chats"`
	// SyncUnreadChats is how many older chats come along because they have something unread.
	SyncUnreadChats int `yaml:"sync_unread_chats"`
	// SendSeen shows the others in Zalo what was read in Matrix.
	SendSeen bool `yaml:"send_seen"`
	// MaxFileSize is in megabytes, for files in both directions.
	MaxFileSize int `yaml:"max_file_size"`
}

//go:embed example-config.yaml
var exampleConfig string

// ZaloConnector connects the framework to Zalo.
type ZaloConnector struct {
	Bridge *bridgev2.Bridge
	Config Config
	Zalo   Zalo
	// FirstPause is how long the first pause after a lost connection is, 30 seconds if not set. Zalo looks at how often a
	// client logs in, so only tests make it shorter.
	FirstPause time.Duration

	seal cipher.AEAD
}

var (
	_ bridgev2.NetworkConnector            = (*ZaloConnector)(nil)
	_ bridgev2.ConfigValidatingNetwork     = (*ZaloConnector)(nil)
	_ bridgev2.IdentifierValidatingNetwork = (*ZaloConnector)(nil)
)

func (zc *ZaloConnector) Init(bridge *bridgev2.Bridge) {
	zc.Bridge = bridge
	zc.FirstPause = cmp.Or(zc.FirstPause, 30*time.Second)
	if zc.Zalo == nil {
		zc.Zalo = realZalo{zca.Options{Logger: slog.New(slog.NewJSONHandler(os.Stdout, nil))}}
	}
	zc.listenForPins()
	if processor, ok := bridge.Commands.(*commands.Processor); ok {
		processor.AddHandlers(cmdOpen, cmdReconnect, cmdStickers, cmdSync)
	}
}

func (zc *ZaloConnector) Start(context.Context) error { return nil }

func (zc *ZaloConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "Zalo",
		NetworkURL:           "https://zalo.me",
		NetworkID:            "zalo",
		BeeperBridgeType:     "github.com/panoti/mautrix-zalo",
		DefaultPort:          29341,
		DefaultCommandPrefix: "!zalo",
	}
}

func (zc *ZaloConnector) GetConfig() (example string, data any, upgrader configupgrade.Upgrader) {
	return exampleConfig, &zc.Config, configupgrade.SimpleUpgrader(func(helper configupgrade.Helper) {
		helper.Copy(configupgrade.Str, "session_key")
		helper.Copy(configupgrade.Int, "max_group_members")
		helper.Copy(configupgrade.Int, "sync_chats")
		helper.Copy(configupgrade.Int, "sync_unread_chats")
		helper.Copy(configupgrade.Bool, "send_seen")
		helper.Copy(configupgrade.Int, "max_file_size")
	})
}

func (zc *ZaloConnector) ValidateConfig() (err error) {
	if zc.Config.MaxGroupMembers <= 0 {
		return errors.New("network.max_group_members must be more than 0")
	}
	if zc.Config.SyncChats < 0 {
		return errors.New("network.sync_chats must not be less than 0")
	}
	if zc.Config.SyncUnreadChats < 0 {
		return errors.New("network.sync_unread_chats must not be less than 0")
	}
	if zc.Config.MaxFileSize <= 0 {
		return errors.New("network.max_file_size must be more than 0")
	}
	zc.seal, err = newSeal(zc.Config.SessionKey)
	return err
}

// UserLoginMetadata is what the bridge remembers of a Zalo account.
type UserLoginMetadata struct {
	// Session is the encrypted login.
	Session []byte `json:"session,omitempty"`
	// Paused means Zalo Web took over. The bridge stays away until its user says otherwise.
	Paused bool `json:"paused,omitempty"`
	// Recalled are the last messages that were taken back. Zalo still sends them when asked for missed messages, and
	// the framework forgets what was removed.
	Recalled []model.ID `json:"recalled,omitempty"`
	// UnreadMarks are the rooms that somebody marked as unread.
	UnreadMarks []networkid.PortalID `json:"unread_marks,omitempty"`
	// Stickers are the sets of stickers in Matrix.
	Stickers StickerMetadata `json:"stickers,omitzero"`
}

const maxRecalled = 500

func (m *UserLoginMetadata) addRecalled(id model.ID) {
	if !slices.Contains(m.Recalled, id) {
		m.Recalled = append(m.Recalled, id)
		m.Recalled = slices.Clone(m.Recalled[max(0, len(m.Recalled)-maxRecalled):])
	}
}

// MessageMetadata is what Zalo wants to know when a message is replied to.
type MessageMetadata struct {
	CliMsgID string `json:"cli_msg_id,omitempty"`
	MsgType  string `json:"msg_type,omitempty"`
	TS       string `json:"ts,omitempty"`
	TTL      int    `json:"ttl,omitempty"`
	// Content is only kept for what isn't a text: a photo, a file... Texts are read back from Matrix.
	Content json.RawMessage `json:"content,omitempty"`
}

func (zc *ZaloConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		UserLogin: func() any { return &UserLoginMetadata{} },
		Message:   func() any { return &MessageMetadata{} },
	}
}

func (zc *ZaloConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		DisappearingMessages: true,
		TypingRepeatInterval: typingRepeat,
		Provisioning:         bridgev2.ProvisioningCapabilities{ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{CreateDM: true}},
	}
}

func (zc *ZaloConnector) GetBridgeInfoVersion() (info, capabilities int) { return 1, 3 }

func (zc *ZaloConnector) LoadUserLogin(_ context.Context, login *bridgev2.UserLogin) error {
	login.Client = &ZaloClient{connector: zc, login: login}
	return nil
}
