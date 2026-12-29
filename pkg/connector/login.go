package connector

import (
	"context"
	"errors"
	"fmt"
	"time"

	zca "github.com/panoti/zca-go"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
)

const (
	flowQR       = "qr"
	stepQR       = "com.github.panoti.zalo.qr"
	stepConfirm  = "com.github.panoti.zalo.confirm"
	stepComplete = "com.github.panoti.zalo.complete"

	// A code lasts under two minutes. After this many the login ends, so that it doesn't ask Zalo for codes forever.
	maxCodes = 5
)

func text(s string) l10n.Message { return l10n.Message{Text: s} }

func (zc *ZaloConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{ID: flowQR, Name: text("QR code"), Description: text("Scan a QR code with Zalo on your phone")}}
}

func (zc *ZaloConnector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != flowQR {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &qrLogin{connector: zc, user: user}, nil
}

type qrResult struct {
	account Account
	err     error
}

type qrLogin struct {
	connector *ZaloConnector
	user      *bridgev2.User

	cancel context.CancelFunc
	events chan zca.QREvent
	result chan qrResult
}

var _ bridgev2.LoginProcessDisplayAndWait = (*qrLogin)(nil)

func (q *qrLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	// The login goes on after this call returned.
	background, cancel := context.WithTimeout(q.connector.Bridge.BackgroundCtx, 15*time.Minute)
	q.cancel = cancel
	q.events, q.result = make(chan zca.QREvent), make(chan qrResult, 1)
	go func() {
		account, err := q.run(background)
		q.result <- qrResult{account, err}
	}()
	return q.Wait(ctx)
}

func (q *qrLogin) run(ctx context.Context) (account Account, err error) {
	for range maxCodes {
		account, err = q.connector.Zalo.LoginQR(ctx, func(e zca.QREvent) {
			select {
			case q.events <- e:
			case <-ctx.Done():
			}
		})
		if !errors.Is(err, zca.ErrQRExpired) {
			return account, err
		}
	}
	return nil, err
}

func (q *qrLogin) Cancel() {
	if q.cancel != nil {
		q.cancel()
	}
}

func (q *qrLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	select {
	case <-ctx.Done():
		q.Cancel()
		return nil, ctx.Err()
	case e := <-q.events:
		if e.Type == zca.QRCodeScanned {
			return &bridgev2.LoginStep{
				Type: bridgev2.LoginStepTypeDisplayAndWait, StepID: stepConfirm,
				Instructions:         text("Scanned. Confirm the login on your phone."),
				DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{Type: bridgev2.LoginDisplayTypeNothing},
			}, nil
		}
		return &bridgev2.LoginStep{
			Type: bridgev2.LoginStepTypeDisplayAndWait, StepID: stepQR,
			Instructions: text("Scan this code with Zalo on your phone. If the code changes, scan it again. " +
				"Zalo Web must be closed."),
			DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
				Type: bridgev2.LoginDisplayTypeQR,
				// Exactly what Zalo's own picture says. The app refuses a token that is escaped, as in "zaloqr%3Av2_".
				Data: "http://zaloapp.com/qr/l?tk=" + e.Token,
			},
		}, nil
	case result := <-q.result:
		q.Cancel()
		if result.err != nil {
			return nil, loginError(result.err)
		}
		return q.finish(ctx, result.account)
	}
}

func loginError(err error) error {
	switch {
	case errors.Is(err, zca.ErrQRExpired):
		return errors.New("nobody scanned the code. Send `login` for a new one")
	case errors.Is(err, zca.ErrQRDeclined):
		return errors.New("the login was declined on the phone")
	}
	return err
}

func (q *qrLogin) finish(ctx context.Context, account Account) (*bridgev2.LoginStep, error) {
	session, err := sealSession(q.connector.seal, account.Credentials())
	if err != nil {
		return nil, err
	}
	own := account.GetOwnID()
	name := string(own)
	if profile, err := findUser(ctx, account, own); err == nil && profile.name != "" {
		name = profile.name
	}
	login, err := q.user.NewLogin(ctx, &database.UserLogin{
		ID:            networkid.UserLoginID(own),
		RemoteName:    name,
		RemoteProfile: status.RemoteProfile{Name: name},
		Metadata:      &UserLoginMetadata{Session: session},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, fmt.Errorf("failed to save the login: %w", err)
	}
	client := login.Client.(*ZaloClient)
	next := "A chat gets its room with its next message. To open one now, send `open` and a part of its name."
	if q.connector.Config.SyncChats > 0 {
		client.phone.wanted = true
		next = "Keep Zalo open on your phone, I ask it for your latest chats now. To open another one, send `open` and a part of its name."
	}
	client.start(account)
	return &bridgev2.LoginStep{
		Type: bridgev2.LoginStepTypeComplete, StepID: stepComplete,
		Instructions:   text("Logged in as " + name + ". " + next),
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: login.ID, UserLogin: login},
	}, nil
}
