package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

const (
	shellWait      = 50 * time.Second // under the runner's 75s HTTP timeout
	shellAttach    = 20 * time.Second
	shellIdle      = 10 * time.Minute
	shellTicketTTL = 30 * time.Second
)

// A shell is a pty on one running cell, bridged to the console. The ticket is the
// console's credential. The runner that hosts the cell attaches with its own auth.
// Bytes are copied and not stored.
type shellHub struct {
	mu       sync.Mutex
	sessions map[string]*shellSession
	waiters  map[string][]chan struct{}
}

type shellSession struct {
	id       string
	service  string
	cell     string
	runner   string
	workdir  string
	shell    string
	created  time.Time
	user     *websocket.Conn
	claimed  bool
	runnerOn bool
	closed   bool
	grpc     bool
	nonce    string
	attached chan struct{}
	done     chan struct{}
}

func newShellHub() *shellHub {
	return &shellHub{sessions: map[string]*shellSession{}, waiters: map[string][]chan struct{}{}}
}

// open starts a shell for the service. A ticket the console never connected is replaced,
// so a cancelled open does not block the next one. A connected shell is left as it is.
func (h *shellHub) open(service, cell, runner, workdir, shell string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropStaleLocked()
	for id, s := range h.sessions {
		if s.service != service || s.closed {
			continue
		}
		if s.user == nil {
			s.closed = true
			delete(h.sessions, id)
			continue
		}
		return "", errShellBusy
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	s := &shellSession{
		id: hex.EncodeToString(buf), service: service, cell: cell, runner: runner, workdir: workdir, shell: shell,
		created: time.Now(), attached: make(chan struct{}), done: make(chan struct{}),
	}
	h.sessions[s.id] = s
	return s.id, nil
}

var errShellBusy = errString("A shell is already open for this service.")

type errString string

func (e errString) Error() string { return string(e) }

func (h *shellHub) dropStaleLocked() {
	for id, s := range h.sessions {
		if s.user == nil && time.Since(s.created) > shellTicketTTL {
			s.closed = true
			delete(h.sessions, id)
		}
	}
}

func (h *shellHub) wake(runner string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.waiters[runner] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// poll waits until a console is connected to a shell on this runner.
func (h *shellHub) poll(ctx context.Context, runner string) (*shellSession, error) {
	deadline := time.NewTimer(shellWait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		h.dropStaleLocked()
		ch := make(chan struct{}, 1)
		h.waiters[runner] = append(h.waiters[runner], ch)
		s := h.claimLocked(runner)
		h.mu.Unlock()
		if s != nil {
			h.removeWaiter(runner, ch)
			return s, nil
		}
		select {
		case <-ch:
			h.removeWaiter(runner, ch)
		case <-deadline.C:
			h.removeWaiter(runner, ch)
			return nil, nil
		case <-ctx.Done():
			h.removeWaiter(runner, ch)
			return nil, ctx.Err()
		}
	}
}

func (h *shellHub) claimLocked(runner string) *shellSession {
	for _, s := range h.sessions {
		if s.runner == runner && s.user != nil && !s.claimed && !s.closed && !s.grpc {
			s.claimed = true
			return s
		}
	}
	return nil
}

func (h *shellHub) removeWaiter(runner string, ch chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := h.waiters[runner]
	for i, c := range list {
		if c == ch {
			h.waiters[runner] = append(list[:i], list[i+1:]...)
			return
		}
	}
}

func (h *shellHub) connectUser(id string, conn *websocket.Conn) *shellSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil || s.closed || s.user != nil {
		return nil
	}
	s.user = conn
	return s
}

func (h *shellHub) claimRunner(id, runner string) *shellSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil || s.closed || !s.claimed || s.runnerOn || s.runner != runner || s.user == nil {
		return nil
	}
	s.runnerOn = true
	return s
}

func (h *shellHub) end(s *shellSession) {
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		return
	}
	s.closed = true
	delete(h.sessions, s.id)
	h.mu.Unlock()
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

func (p *Platform) openShell(e *core.RequestEvent) error {
	ticket, err := p.openShellTicket(e.Request.Context(), e.App, e.Auth.Id, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, map[string]string{"ticket": ticket})
}

// shellDispatch is the offer a runner receives once a console is attached.
type shellDispatch struct {
	ID      string `json:"id"`
	Cell    string `json:"cell"`
	Workdir string `json:"workdir"`
	Shell   string `json:"shell"`
}

// openShellTicket authorizes a shell and returns the console ticket.
func (p *Platform) openShellTicket(ctx context.Context, app core.App, userID, serviceID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return "", apis.NewNotFoundError("Service not found.", nil)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !slices.Contains(ns.GetStringSlice("writers"), userID) {
		return "", apis.NewNotFoundError("Service not found.", nil)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	shell := ""
	if err == nil {
		shell = strings.TrimSpace(rt.GetString("shell"))
	}
	if !shellPath(shell) {
		return "", apis.NewBadRequestError("This runtime has no shell.", nil)
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running", "actual_state": "running"})
	if err != nil {
		return "", err
	}
	var cell *core.Record
	for _, c := range cells {
		if cell == nil || c.GetInt("slot") < cell.GetInt("slot") {
			cell = c
		}
	}
	if cell == nil {
		return "", apis.NewBadRequestError("The service isn't running.", nil)
	}
	dir := "/srv"
	if root := strings.Trim(svc.GetString("root_dir"), "/"); root != "" {
		dir = "/srv/" + root
	}
	ticket, err := p.shells.open(svc.Id, cell.Id, cell.GetString("runner"), dir, shell)
	if err == errShellBusy {
		return "", apis.NewApiError(http.StatusConflict, err.Error(), nil)
	}
	if err != nil {
		return "", err
	}
	return ticket, nil
}

func (p *Platform) shellUser(e *core.RequestEvent) error {
	// The ticket is the credential. The dev console is proxied from another port,
	// so the browser's Origin does not match this host.
	conn, err := websocket.Accept(e.Response, e.Request, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil
	}
	s := p.shells.connectUser(e.Request.PathValue("ticket"), conn)
	if s == nil {
		conn.Close(websocket.StatusPolicyViolation, "This shell is no longer available.")
		return nil
	}
	conn.SetReadLimit(1 << 20)
	p.shells.wake(s.runner)
	p.dispatchShellGRPC(s)
	select {
	case <-s.attached:
	case <-time.After(shellAttach):
		writeShellError(conn, "The runner didn't open the shell.")
		conn.Close(websocket.StatusNormalClosure, "")
		p.shells.end(s)
		return nil
	case <-e.Request.Context().Done():
		conn.Close(websocket.StatusGoingAway, "")
		p.shells.end(s)
		return nil
	}
	<-s.done
	return nil
}

func (p *Platform) shellPoll(e *core.RequestEvent) error {
	offer, err := p.nextShell(e.Request.Context(), e.Auth.Id)
	if err != nil {
		return err
	}
	if offer == nil {
		return e.NoContent(http.StatusNoContent)
	}
	return e.JSON(http.StatusOK, offer)
}

// nextShell waits for a console attached to a shell on this runner.
// A nil offer means the wait ended with nothing to run.
func (p *Platform) nextShell(ctx context.Context, runnerID string) (*shellDispatch, error) {
	s, err := p.shells.poll(ctx, runnerID)
	if err != nil {
		return nil, apis.NewApiError(http.StatusServiceUnavailable, "Shutting down.", nil)
	}
	if s == nil {
		return nil, nil
	}
	return &shellDispatch{ID: s.id, Cell: s.cell, Workdir: s.workdir, Shell: s.shell}, nil
}

// claimShell binds the runner websocket to a shell the console already joined.
func (p *Platform) claimShell(runnerID, id string) (*shellSession, error) {
	s := p.shells.claimRunner(id, runnerID)
	if s == nil {
		return nil, apis.NewNotFoundError("Shell not found.", nil)
	}
	return s, nil
}

func (p *Platform) shellRunner(e *core.RequestEvent) error {
	s, err := p.claimShell(e.Auth.Id, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	conn, err := websocket.Accept(e.Response, e.Request, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil
	}
	conn.SetReadLimit(1 << 20)
	select {
	case <-s.attached:
	default:
		close(s.attached)
	}
	bridgeShells(s.user, conn)
	p.shells.end(s)
	return nil
}

// shellPath is an absolute program path the runner may execute. Empty is not a shell.
func shellPath(path string) bool {
	if path == "" || len(path) > 200 || !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return false
	}
	for _, r := range path {
		switch {
		case r == '/' || r == '.' || r == '_' || r == '-' || r == '+':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

func writeShellError(conn *websocket.Conn, msg string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"error":"`+msg+`"}`))
}

// bridgeShells copies frames both ways until one side stops or the user is idle.
func bridgeShells(user, runner *websocket.Conn) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var last struct {
		mu sync.Mutex
		at time.Time
	}
	last.at = time.Now()
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				last.mu.Lock()
				idle := time.Since(last.at) > shellIdle
				last.mu.Unlock()
				if idle {
					cancel()
					return
				}
			}
		}
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer cancel()
		copyShell(ctx, user, runner, func() {
			last.mu.Lock()
			last.at = time.Now()
			last.mu.Unlock()
		})
	}()
	go func() {
		defer wg.Done()
		defer cancel()
		copyShell(ctx, runner, user, nil)
	}()
	wg.Wait()
	user.Close(websocket.StatusNormalClosure, "")
	runner.Close(websocket.StatusNormalClosure, "")
}

func copyShell(ctx context.Context, from, to *websocket.Conn, onRead func()) {
	for {
		typ, data, err := from.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText && typ != websocket.MessageBinary {
			continue
		}
		if onRead != nil {
			onRead()
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = to.Write(wctx, typ, data)
		cancel()
		if err != nil {
			return
		}
	}
}
