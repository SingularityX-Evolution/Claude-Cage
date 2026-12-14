package workbench

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

type grantStream struct {
	data     [][]byte
	grantLog []string
	after    int64
	deny     error
	rotate   func()
}

func (g *grantStream) MailboxEvents(_ context.Context, recipient string, after int64, _ int, _ time.Duration) (mailEventPage, error) {
	g.after = after
	page := mailEventPage{Recipient: recipient}
	for i, data := range g.data {
		seq := int64(i + 1)
		if seq > after {
			page.Events = append(page.Events, mailEvent{Seq: seq, Recipient: recipient, Folder: "INBOX", SHA256: rawTestDigest(data)})
		}
	}
	return page, nil
}

func (g *grantStream) MailboxOriginal(ctx context.Context, r, id string) (mailOriginal, error) {
	grant, _ := ctx.Value(mailGrantKey{}).(string)
	g.grantLog = append(g.grantLog, grant)
	if id == rawTestDigest(g.data[0]) {
		if g.rotate != nil {
			g.rotate()
		}
		return mailOriginal{Recipient: r, SHA256: id, Folder: "INBOX", Data: g.data[0]}, nil
	}
	return mailOriginal{Recipient: r, SHA256: id, Folder: "INBOX", Data: g.data[1]}, g.deny
}

func TestMailOriginalGrantExpiryDoesNotAdvanceCursor(t *testing.T) {
	const recipient = "user@example.com"
	const subject = "staff@example.com"
	for _, failure := range []error{errMailOriginalForbidden, errMailWatchUnauthorized, statusError(429), statusError(500), context.Canceled, errMailWatchUnavailable} {
		t.Run(failure.Error(), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			epoch := &bindingEpoch{Context: ctx, cancel: cancel, mailbox: recipient, subject: subject, grant: "first"}
			set := func(v string) { epoch.mu.Lock(); defer epoch.mu.Unlock(); epoch.grant = v }
			refreshes := 0
			epoch.refresh = func(context.Context) bool { refreshes++; set("retry"); return true }
			g := &grantStream{data: [][]byte{rawTestOriginal(recipient, "one"), rawTestOriginal(recipient, "two")}, rotate: func() { set("second") }, deny: failure}
			restart := func() *mailAccountStream {
				s := newMailAccountStream(dir, ssoTestAccountA, recipient, g, newMailMessageStore(dir))
				s.epoch, s.life = epoch, epoch
				s.setSSOEmail(subject)
				if err := s.loadCursorLocked(); err != nil {
					t.Fatal(err)
				}
				return s
			}
			s := restart()
			if _, err := s.syncOnce(t.Context(), 0); !errors.Is(err, failure) {
				t.Fatal("missing download error")
			}
			s = restart()
			if s.lastSeq != 1 || len(s.messages.list(s.accountID)) != 1 || len(g.grantLog) < 2 || g.grantLog[0] != "first" || g.grantLog[1] != "second" {
				t.Fatal("grant or checkpoint stale")
			}
			if mailAuthorizationFailure(failure) {
				if refreshes != 1 || len(g.grantLog) != 3 || g.grantLog[2] != "retry" {
					t.Fatal("expected one fresh retry")
				}
			} else if refreshes != 0 || len(g.grantLog) != 2 {
				t.Fatal("unexpected retry")
			}
			g.deny = nil
			set("renewed")
			if _, err := s.syncOnce(t.Context(), 0); err != nil || g.after != 1 || restart().lastSeq != 2 || len(s.messages.list(s.accountID)) != 2 || g.grantLog[len(g.grantLog)-1] != "renewed" {
				t.Fatal("resume failed")
			}
		})
	}
}

func TestMailRevokeBeforeCursorCommit(t *testing.T) {
	for _, mode := range []string{"empty", "event", "logout"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			const recipient = "test@example.com"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			epoch := &bindingEpoch{Context: ctx, cancel: cancel, mailbox: recipient, subject: "staff@example.com", grant: "fixture", sessions: newSSOStore()}
			token := epoch.sessions.create(ssoSession{Email: epoch.subject, EmailVerified: true, Subject: "staff"})
			g := &grantStream{}
			if mode != "empty" {
				g.data = [][]byte{rawTestOriginal(recipient, "one")}
			}
			s := newMailAccountStream(dir, ssoTestAccountA, recipient, g, newMailMessageStore(dir))
			s.epoch, s.life = epoch, epoch
			s.setSSOEmail(epoch.subject)
			s.now = func() time.Time {
				if mode == "logout" {
					epoch.sessions.delete(token)
				} else {
					epoch.revoke()
				}
				return time.Unix(1, 0)
			}
			if _, err := s.syncOnce(t.Context(), 0); !errors.Is(err, context.Canceled) {
				t.Fatal("revoked publication succeeded")
			}
			if _, err := os.Stat(s.cursorPath()); !os.IsNotExist(err) || len(s.messages.list(s.accountID)) != 0 || s.snapshot() != (mailStreamStatus{Status: "syncing"}) {
				t.Fatal("revoked stream published state")
			}
		})
	}
}
