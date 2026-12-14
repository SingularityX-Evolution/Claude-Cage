package workbench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"al.essio.dev/pkg/shellescape"
)

var errDesktopIsolation = errors.New("Desktop 尚未通过隔离校验，请等待启动完成或重新打开")
var desktopGeneration = regexp.MustCompile("^[0-9a-f]{32}:[1-9][0-9]+$")

// Admission replaces the previous attempt before waiting for the operation
// lock. Failed, canceled and superseded attempts never publish a permit.
// No proof survives a controller restart.
type desktopAccess struct {
	mu        sync.Mutex
	instances map[string]*desktopAttempt
}
type desktopAttempt struct {
	id     string
	life   context.Context
	revoke context.CancelFunc
	ready  bool
	// Written by the operation owner, immutable once ready.
	owner, node, generation string
	persistent              bool
	link                    *accountNetworkLink
}

func (d *desktopAccess) begin(id string) *desktopAttempt {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.instances == nil {
		d.instances = make(map[string]*desktopAttempt)
	}
	if old := d.instances[id]; old != nil {
		old.revoke()
	}
	life, revoke := context.WithCancel(context.Background())
	a := &desktopAttempt{id: id, life: life, revoke: revoke}
	d.instances[id] = a
	return a
}

func (d *desktopAccess) publish(a *desktopAttempt) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.instances[a.id] == a && a.life.Err() == nil {
		a.ready = true
	}
}

func (s *Server) desktopLink(owner, node string) *accountNetworkLink {
	m := &s.accountNetworks
	m.mu.Lock()
	defer m.mu.Unlock()
	link := m.links[owner]
	if link == nil || link.node != node || link.pid <= 1 {
		return nil
	}
	select {
	case <-link.done:
		return nil
	default:
		return link
	}
}

func (a *desktopAttempt) script() string {
	profile := "legacy"
	if a.persistent {
		profile = "persistent"
	}
	return fmt.Sprintf("unit=desktop-%s; runtime=/run/desktop-%s; scope=node-%s; profile=%s; relay_pid=%d\n", a.id, a.id, a.owner, profile, a.link.pid) + desktopIsolation
}

// Check again in the actual guest command, so replacing the unit between
// the pre-upgrade check and SSH execution cannot connect a different unit.
func (a *desktopAttempt) guard() string {
	if a == nil || a.link == nil {
		return ""
	}
	return "/bin/bash -c " + shellescape.Quote(a.script()+"\n[[ $(desktop_attest) == "+a.generation+" ]]") + " || exit 1\n"
}

func (s *Server) attestDesktop(ctx context.Context, a *desktopAttempt) (string, error) {
	if a.link == nil || s.desktopLink(a.owner, a.node) != a.link {
		return "", errDesktopIsolation
	}
	call, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	data, err := s.guest(call, a.script()+"\ndesktop_attest")
	generation := string(data)
	if err != nil || !desktopGeneration.MatchString(generation) || call.Err() != nil || a.life.Err() != nil || s.desktopLink(a.owner, a.node) != a.link {
		return "", errDesktopIsolation
	}
	return generation, nil
}

func requiresDesktopIsolation(owner *claudeAccount) bool {
	return owner != nil && (owner.BrowserProfile || owner.BoundMailbox != "" || owner.ProxyNodeID != "" || owner.Environment != nil && owner.Environment.RequireProxy)
}

type desktopPermitKey struct{}

func desktopGuard(ctx context.Context) string {
	a, _ := ctx.Value(desktopPermitKey{}).(*desktopAttempt)
	return a.guard()
}

func (s *Server) desktopPermit(ctx context.Context, id string, owner *claudeAccount) (*desktopAttempt, error) {
	d := &s.desktopAccess
	d.mu.Lock()
	a := d.instances[id]
	ready := a != nil && a.ready
	d.mu.Unlock()
	_, employee := scopedEmployee(ctx)
	required := employee || requiresDesktopIsolation(owner) || owner != nil && owner.Source == "managed"
	if a == nil && !required {
		return nil, nil
	}
	if !ready || a.life.Err() != nil {
		return nil, errDesktopIsolation
	}
	if required || a.link != nil {
		if owner == nil || a.link == nil || s.desktopLink(a.owner, a.node) != a.link || owner.ID != a.owner || owner.ProxyNodeID != a.node || owner.BrowserProfile != a.persistent ||
			(employee && !a.persistent) || (owner.BoundMailbox != "" && s.validateEmployeeEnvironment(owner) != nil) {
			a.revoke()
			return nil, errDesktopIsolation
		}
	}
	return a, nil
}

func (s *Server) admitDesktop(ctx context.Context, id string, owner *claudeAccount) (context.Context, func(), error) {
	a, err := s.desktopPermit(ctx, id, owner)
	if err != nil {
		return nil, nil, err
	}
	if a == nil {
		return ctx, func() {}, nil
	}
	if a.link != nil {
		gen, err := s.attestDesktop(ctx, a)
		if err != nil || gen != a.generation {
			if ctx.Err() == nil {
				a.revoke()
			}
			return nil, nil, errDesktopIsolation
		}
	}
	life, cancel := context.WithCancel(context.WithValue(ctx, desktopPermitKey{}, a))
	stop := context.AfterFunc(a.life, cancel)
	release := func() { stop(); cancel() }
	if a.life.Err() != nil || life.Err() != nil {
		release()
		return nil, nil, errDesktopIsolation
	}
	return life, release, nil
}

// The general agent job API is unavailable to employees. Expose only the
// requested instance's outcome, never its log or unrelated job metadata.
func (s *Server) accountDesktopJob(w http.ResponseWriter, r *http.Request) {
	job, ok := s.jobs.find(r.PathValue("job"))
	if !ok || !validClaudeID(job.Target) || job.Target != r.PathValue("id") || !strings.HasPrefix(job.Kind, "desktop-instance-") {
		http.Error(w, "Desktop 操作记录已失效，请重新打开", http.StatusGone)
		return
	}
	jsonReply(w, Job{ID: job.ID, Target: job.Target, Kind: job.Kind, Running: job.Running, Error: job.Error, Canceled: job.Canceled})
}

// A pending login uses its instance ID as its network owner until bound.
// A bare registry ID is a launch alias, never a connection alias.
func (list *claudeAccountList) controlOwner(id string) *claudeAccount {
	if id == list.PendingDesktop && validClaudeID(id) {
		return &claudeAccount{ID: id, Source: "managed", ProxyNodeID: list.PendingDesktopProxyNode, Environment: list.PendingDesktopEnvironment}
	}
	return list.desktopOwner(id)
}

// File and clipboard archive operations can target either a plugin or an
// account. Only the latter has a registry binding and a launch permit.
func (s *Server) admitDesktopTransfer(ctx context.Context, id string) (context.Context, func(), error) {
	if id == "" || id == "default" {
		return ctx, func() {}, nil
	}
	list, err := s.loadClaudeAccounts()
	if err != nil {
		return nil, nil, err
	}
	return s.admitDesktop(ctx, id, list.controlOwner(id))
}

// Wait for the guest-side generation check before upgrading a stream.
// Only guarded commands emit this byte. It is never forwarded as payload.
func desktopStreamGuard(ctx context.Context) string {
	if guard := desktopGuard(ctx); guard != "" {
		return guard + "printf G\n"
	}
	return ""
}

func desktopStreamReady(ctx context.Context, reader io.Reader, cancel context.CancelFunc) bool {
	a, _ := ctx.Value(desktopPermitKey{}).(*desktopAttempt)
	if a == nil || a.link == nil {
		return ctx.Err() == nil
	}
	timer := time.AfterFunc(8*time.Second, cancel)
	defer timer.Stop()
	var marker [1]byte
	_, err := io.ReadFull(reader, marker[:])
	if err != nil || marker[0] != 'G' {
		if ctx.Err() == nil {
			a.revoke()
		}
		return false
	}
	return ctx.Err() == nil && a.life.Err() == nil
}
