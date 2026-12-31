package connector

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	zca "github.com/panoti/zca-go"
	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
)

const (
	stateKicked  status.BridgeStateErrorCode = "zalo-web-opened"
	stateExpired status.BridgeStateErrorCode = "zalo-session-over"
	stateOffline status.BridgeStateErrorCode = "zalo-disconnected"
)

func init() {
	status.BridgeStateHumanErrors.Update(status.BridgeStateErrorMap{
		stateKicked: "Zalo Web was opened somewhere else, so I stepped aside. Close it and send `reconnect` to go on. " +
			"Nothing is lost, I fetch what I missed.",
		stateExpired: "Zalo ended the session. Send `login` to log in again.",
		stateOffline: "The connection to Zalo is down. I keep trying.",
	})
}

const (
	// longPause is the longest one after failures. The first is ZaloConnector.FirstPause.
	longPause = 15 * time.Minute
	// saveEvery is for the cookies, which Zalo changes while the client runs.
	saveEvery = time.Hour
)

// connection is what is known about the live connection.
type connection struct {
	number  int // of connections so far
	up      bool
	since   time.Time
	over    error         // why there won't be another one, until the owner does something
	changed chan struct{} // closed at every change
}

// ZaloClient is one Zalo account in the bridge.
type ZaloClient struct {
	connector *ZaloConnector
	login     *bridgev2.UserLogin

	mu      sync.Mutex // for the fields below and the login's metadata
	account Account    // nil while not logged in
	cancel  context.CancelFunc
	done    chan struct{}
	link    connection

	sending  sync.Mutex // one message at a time for the whole account
	catchUp  catchUp
	echoes   echoes
	stickers stickers
	sets     stickerSets
	phone    phone

	reactions   oldReactions
	mutes       mutes
	unreadMarks unreadMarks
	pinnedChats pinnedChats
	pins        pinnedMessages
}

var (
	_ bridgev2.NetworkAPI                    = (*ZaloClient)(nil)
	_ bridgev2.NetworkAPIWithUserID          = (*ZaloClient)(nil)
	_ bridgev2.BackfillingNetworkAPI         = (*ZaloClient)(nil)
	_ bridgev2.ReactionHandlingNetworkAPI    = (*ZaloClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI   = (*ZaloClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI = (*ZaloClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI      = (*ZaloClient)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI    = (*ZaloClient)(nil)
	_ bridgev2.RoomAvatarHandlingNetworkAPI  = (*ZaloClient)(nil)
	_ bridgev2.UserSearchingNetworkAPI       = (*ZaloClient)(nil)
)

func (c *ZaloClient) metadata() *UserLoginMetadata { return c.login.Metadata.(*UserLoginMetadata) }

// Connect starts the connection, unless Zalo Web had taken over before the bridge was restarted.
func (c *ZaloClient) Connect(context.Context) {
	c.mu.Lock()
	paused := c.metadata().Paused
	c.mu.Unlock()
	if paused {
		c.reportKicked()
		return
	}
	c.start(nil)
}

// start runs the connection in the background. account is nil to log in with the saved session.
func (c *ZaloClient) start(account Account) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx))
	done := make(chan struct{})
	c.cancel, c.done, c.account = cancel, done, account
	c.link.over = nil
	go func() {
		defer close(done)
		c.run(ctx, account)
		cancel()
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.done == done {
			c.cancel, c.done, c.account = nil, nil, nil
		}
	}()
}

// Disconnect ends the connection and waits a moment for that.
func (c *ZaloClient) Disconnect() {
	c.mu.Lock()
	cancel, done := c.cancel, c.done
	c.mu.Unlock()
	c.mutes.mu.Lock()
	c.stopMuteTimer()
	c.mutes.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		c.login.Log.Warn().Msg("The Zalo connection takes long to end")
	}
}

func (c *ZaloClient) run(ctx context.Context, account Account) {
	log := c.login.Log
	pause := c.connector.FirstPause
	for {
		if account == nil {
			c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
			var err error
			account, err = c.open(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case errors.Is(err, errNoSession), errors.Is(err, zca.ErrSessionRefused):
				log.Err(err).Msg("The Zalo session is over")
				c.setOver(zca.ErrSessionRefused)
				c.reportExpired()
				return
			case err != nil:
				log.Err(err).Dur("pause", pause).Msg("Failed to log in to Zalo")
				if !c.waitOffline(ctx, &pause) {
					return
				}
				continue
			}
		}
		c.setAccount(account)
		started := time.Now()
		err := c.listen(ctx, account)
		c.setAccount(nil)
		switch {
		case ctx.Err() != nil, errors.Is(err, zca.ErrLoggedOut):
			return
		case errors.Is(err, zca.ErrKicked):
			log.Warn().Msg("Zalo Web was opened somewhere else, not reconnecting")
			c.setPaused(true)
			c.setOver(zca.ErrKicked)
			c.reportKicked()
			return
		case errors.Is(err, zca.ErrSessionRefused):
			log.Err(err).Msg("The Zalo session is over")
			c.setOver(zca.ErrSessionRefused)
			c.reportExpired()
			return
		}
		if time.Since(started) > longPause {
			pause = c.connector.FirstPause
		}
		log.Err(err).Dur("pause", pause).Msg("The Zalo connection ended")
		if !c.waitOffline(ctx, &pause) {
			return
		}
		account = nil
	}
}

// waitOffline waits longer each time. It returns false if the bridge was asked to stop.
func (c *ZaloClient) waitOffline(ctx context.Context, pause *time.Duration) bool {
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: stateOffline})
	select {
	case <-ctx.Done():
		return false
	case <-time.After(*pause):
		*pause = min(*pause*2, longPause)
		return true
	}
}

var errNoSession = errors.New("no usable session")

func (c *ZaloClient) open(ctx context.Context) (Account, error) {
	c.mu.Lock()
	sealed := c.metadata().Session
	c.mu.Unlock()
	credentials, err := openSession(c.connector.seal, sealed)
	if err != nil {
		return nil, errors.Join(errNoSession, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return c.connector.Zalo.Login(ctx, credentials)
}

func (c *ZaloClient) listen(ctx context.Context, account Account) error {
	c.saveSession(account)
	stopSaving := make(chan struct{})
	var saving sync.WaitGroup
	saving.Go(func() {
		ticker := time.NewTicker(saveEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				c.saveSession(account)
			case <-stopSaving:
				return
			}
		}
	})
	err := account.Listen(ctx, func(e model.Event) { c.handleEvent(ctx, account, e) })
	close(stopSaving)
	saving.Wait()
	if !errors.Is(err, zca.ErrLoggedOut) && !errors.Is(err, zca.ErrSessionRefused) {
		c.saveSession(account)
	}
	return err
}

func (c *ZaloClient) saveSession(account Account) {
	sealed, err := sealSession(c.connector.seal, account.Credentials())
	if err != nil {
		c.login.Log.Err(err).Msg("Failed to encrypt the Zalo session")
		return
	}
	c.changeMetadata(func(meta *UserLoginMetadata) { meta.Session = sealed })
}

func (c *ZaloClient) setPaused(paused bool) {
	c.changeMetadata(func(meta *UserLoginMetadata) { meta.Paused = paused })
}

func (c *ZaloClient) wasRecalled(id model.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.metadata().Recalled, id)
}

func (c *ZaloClient) changeMetadata(change func(*UserLoginMetadata)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change(c.metadata())
	// Not the connection's context: this also runs when that has just ended.
	ctx, cancel := context.WithTimeout(c.login.Log.WithContext(context.Background()), 10*time.Second)
	defer cancel()
	if err := c.login.Save(ctx); err != nil {
		c.login.Log.Err(err).Msg("Failed to save the login")
	}
}

func (c *ZaloClient) setAccount(account Account) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.account = account
	if account == nil {
		c.link.up = false
	}
}

// setUp notes that the live connection is there, or that it has ended. It returns how long it was there.
func (c *ZaloClient) setUp(up bool) (lasted time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.link.up = up; up {
		c.link.number++
		c.link.since = time.Now()
	} else if !c.link.since.IsZero() {
		lasted = time.Since(c.link.since)
	}
	c.link.tell()
	return lasted
}

func (c *ZaloClient) setOver(why error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.link.over = why
	c.link.tell()
}

func (l *connection) tell() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

func (c *ZaloClient) connectionNumber() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.link.number
}

func (c *ZaloClient) isUp() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.link.up && c.account != nil
}

// waitConnected waits for a connection that is newer than the one with this number. It ends early if there won't be one
// without the owner.
func (c *ZaloClient) waitConnected(ctx context.Context, last int) (Account, error) {
	for {
		c.mu.Lock()
		if c.link.changed == nil {
			c.link.changed = make(chan struct{})
		}
		link, account := c.link, c.account
		c.mu.Unlock()
		switch {
		case link.over != nil:
			return nil, link.over
		case link.up && link.number > last && account != nil:
			return account, nil
		}
		select {
		case <-link.changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// connected returns the account, or an error to show when there is no connection.
func (c *ZaloClient) connected() (Account, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.account == nil {
		return nil, bridgev2.ErrNotLoggedIn
	}
	return c.account, nil
}

func (c *ZaloClient) reportKicked() {
	c.login.BridgeState.Send(status.BridgeState{
		StateEvent: status.StateUnknownError, Error: stateKicked, UserAction: status.UserActionRestart, BlockAutoReconnect: true,
	})
}

func (c *ZaloClient) reportExpired() {
	c.login.BridgeState.Send(status.BridgeState{StateEvent: status.StateBadCredentials, Error: stateExpired})
}

// IsLoggedIn says whether there is a session, also when the connection is down for a moment.
func (c *ZaloClient) IsLoggedIn() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancel != nil
}

// LogoutRemote ends the session at Zalo.
func (c *ZaloClient) LogoutRemote(ctx context.Context) {
	if account, err := c.connected(); err == nil {
		if err := account.Logout(ctx); err != nil {
			c.login.Log.Err(err).Msg("Failed to log out of Zalo")
		}
	}
	c.setOver(zca.ErrLoggedOut)
	c.Disconnect()
}

// IsThisUser says whether a Zalo user is the owner of this login.
func (c *ZaloClient) IsThisUser(_ context.Context, id networkid.UserID) bool {
	return networkid.UserLoginID(id) == c.login.ID
}

// GetUserID returns the owner of this login.
func (c *ZaloClient) GetUserID() networkid.UserID { return networkid.UserID(c.login.ID) }
