package connector

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/api"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

// phoneAccount only answers SyncMessages, one error after the other and then with one chat.
type phoneAccount struct {
	Account
	errors   []error
	sessions map[*api.SyncSession]int
}

func (a *phoneAccount) SyncMessages(_ context.Context, options api.SyncMessagesOptions) (answer api.SyncMessagesResponse, err error) {
	a.sessions[options.Session]++
	options.OnProgress(api.SyncProgress{DeviceStatus: api.SyncDeviceWaitingConfirm})
	if len(a.errors) > 0 {
		err, a.errors = a.errors[0], a.errors[1:]
		return answer, err
	}
	answer.Conversations = make([]api.SyncedConversation, 1)
	return answer, nil
}

func newTestClient() *ZaloClient {
	return &ZaloClient{
		connector: &ZaloConnector{Config: Config{SyncChats: 30}},
		login:     &bridgev2.UserLogin{UserLogin: &database.UserLogin{Metadata: &UserLoginMetadata{}}, Log: zerolog.Nop()},
	}
}

func TestAskPhone(t *testing.T) {
	const (
		dropped = "The connection to Zalo dropped"
		asks    = "Your phone asks"
	)
	drop := zca.ErrDisconnected
	for name, test := range map[string]struct {
		errors []error
		after  func(c *ZaloClient, account Account) // what happens a while after each drop
		want   error
		took   time.Duration
		tries  int
		told   []string
	}{
		"no drop":        {tries: 1, told: []string{asks}},
		"another error":  {errors: []error{zca.ErrSyncDeclined}, want: zca.ErrSyncDeclined, tries: 1, told: []string{asks}},
		"two drops":      {errors: []error{drop, zca.ErrNotListening}, took: time.Minute, tries: 3, told: []string{asks, dropped, asks, asks}},
		"three drops":    {errors: []error{drop, drop, drop}, want: drop, took: time.Minute, tries: 3, told: []string{asks, dropped, asks, asks}},
		"stays away":     {errors: []error{drop}, after: func(*ZaloClient, Account) {}, want: errNoConnection, took: 10 * time.Minute, tries: 1, told: []string{asks, dropped}},
		"Zalo Web opens": {errors: []error{drop}, after: func(c *ZaloClient, _ Account) { c.setOver(zca.ErrKicked) }, want: zca.ErrKicked, took: 30 * time.Second, tries: 1, told: []string{asks, dropped}},
		"no new login": {errors: []error{drop}, after: func(c *ZaloClient, _ Account) {
			c.setUp(true) // the account is gone already
			c.setAccount(nil)
		}, want: errNoConnection, took: 10 * time.Minute, tries: 1, told: []string{asks, dropped}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newTestClient()
				account := &phoneAccount{errors: test.errors, sessions: map[*api.SyncSession]int{}}
				c.setAccount(account)
				c.setUp(true)
				if test.after == nil {
					test.after = func(c *ZaloClient, account Account) {
						c.setAccount(account)
						c.setUp(true)
					}
				}
				var told []string
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() {
					later := func(d time.Duration, do func()) {
						select {
						case <-time.After(d):
							do()
						case <-ctx.Done():
						}
					}
					for range test.errors {
						later(10*time.Second, func() { // later than the sync notices it
							c.setUp(false)
							c.setAccount(nil)
						})
						later(20*time.Second, func() { test.after(c, account) })
					}
				}()
				answer, next, err := c.askPhone(ctx, account, lastSeen{}, func(text string) { told = append(told, text) })
				took := time.Since(start)
				cancel()
				if !errors.Is(err, test.want) || test.want == nil && (err != nil || next == nil || len(answer.Conversations) != 1) {
					t.Errorf("got %v, want %v", err, test.want)
				}
				if took != test.took {
					t.Errorf("took %v, want %v", took, test.took)
				}
				tries := 0
				for session, n := range account.sessions {
					if tries += n; session == nil {
						t.Error("no session")
					}
				}
				if tries != test.tries || len(account.sessions) != 1 {
					t.Errorf("%d tries with %d sessions, want %d with one", tries, len(account.sessions), test.tries)
				}
				if len(told) != len(test.told) {
					t.Fatalf("told %q, want %q", told, test.told)
				}
				for i, start := range test.told {
					if !strings.HasPrefix(told[i], start) {
						t.Errorf("told %q, want %q", told[i], start)
					}
				}
			})
		})
	}
}

func TestAnswerSync(t *testing.T) {
	for name, test := range map[string]struct {
		set    func(c *ZaloClient)
		reply  string
		wanted bool
	}{
		"connected": {func(c *ZaloClient) {
			c.setAccount(&phoneAccount{})
			c.setUp(true)
		}, "Asking your phone", true},
		"reconnecting": {func(c *ZaloClient) { c.cancel = func() {} }, "as soon as it is back", true},
		// zca-go connects again by itself, with the same account.
		"reconnecting with the account": {func(c *ZaloClient) {
			c.cancel = func() {}
			c.setAccount(&phoneAccount{})
			c.setUp(true)
			c.setUp(false)
		}, "as soon as it is back", true},
		"running": {func(c *ZaloClient) { c.phone.running = true }, "already", false},
		"Zalo Web": {func(c *ZaloClient) {
			c.cancel = func() {} // about to end
			c.setOver(zca.ErrKicked)
			c.metadata().Paused = true
		}, "`reconnect`", false},
		"session over": {func(c *ZaloClient) { c.setOver(zca.ErrSessionRefused) }, "`login`", false},
		"turned off":   {func(c *ZaloClient) { c.connector.Config.SyncChats = 0 }, "turned off", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestClient()
			test.set(c)
			if reply, wanted := c.answerSync(); !strings.Contains(reply, test.reply) || wanted != test.wanted {
				t.Errorf("got %q, %v", reply, wanted)
			}
		})
	}
}

func TestPhoneError(t *testing.T) {
	for err, want := range map[error]string{
		zca.ErrSyncDeclined: "declined", zca.ErrKicked: "`reconnect`", zca.ErrSessionRefused: "`login`", zca.ErrDisconnected: "3 times",
		errNoConnection: "didn't come back", errors.New("made up"): "made up",
	} {
		if got := phoneError(err); !strings.Contains(got, want) {
			t.Errorf("%v: %q", err, got)
		}
	}
}
