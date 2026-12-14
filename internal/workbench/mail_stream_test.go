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
			token := epoch.sessions.create(ssoSession{binding: epoch, Email: epoch.subject, EmailVerified: true, Subject: "staff"})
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

type deniedEventPage struct {
	*grantStream
	calls      int
	persistent bool
}

func (g *deniedEventPage) MailboxEvents(ctx context.Context, recipient string, after int64, limit int, wait time.Duration) (mailEventPage, error) {
	g.calls++
	if g.persistent || ctx.Value(mailGrantKey{}) != "renewed" {
		return mailEventPage{}, statusError(403)
	}
	return g.grantStream.MailboxEvents(ctx, recipient, after, limit, wait)
}

func TestMailEventPageGrantRefresh(t *testing.T) {
	const recipient, subject = "user@example.com", "staff@example.com"
	for _, mode := range []string{"list", "wait", "persistent", "unchanged", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := &bindingEpoch{Context: ctx, cancel: cancel, mailbox: recipient, subject: subject, revision: "1", grant: "expired"}
			refreshes := 0
			e.refresh = func(context.Context) bool {
				refreshes++
				if mode == "revoked" {
					e.revoke()
					return false
				}
				if mode != "unchanged" {
					e.grant = "renewed"
				}
				return true
			}
			g := &deniedEventPage{grantStream: &grantStream{data: [][]byte{rawTestOriginal(recipient, "one")}}, persistent: mode == "persistent"}
			s := newMailAccountStream(dir, ssoTestAccountA, recipient, g, newMailMessageStore(dir))
			s.epoch, s.life = e, e
			s.setSSOEmail(subject)
			var wait time.Duration
			if mode == "wait" {
				wait = time.Second
			}
			_, err := s.syncOnce(t.Context(), wait)
			want := 2
			if mode == "revoked" || mode == "unchanged" {
				want = 1
			}
			if g.calls != want || refreshes != 1 {
				t.Fatalf("requests=%d refreshes=%d", g.calls, refreshes)
			}
			if mode == "list" || mode == "wait" {
				if err != nil || s.lastSeq != 1 || s.status != "connected" || len(g.grantLog) != 1 || g.grantLog[0] != "renewed" {
					t.Fatal("did not recover in the same sync")
				}
			} else if err == nil || s.lastSeq != 0 || s.lastSyncAt != 0 || len(g.grantLog) != 0 || s.status != "retrying" {
				t.Fatal("authorization failure advanced the stream")
			}
		})
	}
}
