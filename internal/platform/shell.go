package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/coder/websocket"
)

const (
	shellAttach    = 20 * time.Second
	shellIdle      = 10 * time.Minute
	shellTicketTTL = 30 * time.Second
)

// A shell is a pty on one starting or running cell, bridged to the console. The ticket is the
// console's credential. The runner that hosts the cell attaches with its own auth.
// Bytes are copied and not stored.
type shellHub struct {
	mu       sync.Mutex
	sessions map[string]*shellSession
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
	// exec is set for a command run without a terminal (POST /api/services/{id}/exec);
	// it collects the output instead of a console connection.
	exec     *execRun
	attached chan struct{}
	done     chan struct{}
}

func newShellHub() *shellHub {
	return &shellHub{sessions: map[string]*shellSession{}}
}

// open starts a shell for the service. A ticket the console never connected is replaced,
// so a cancelled open does not block the next one. A connected shell is left as it is.
func (h *shellHub) open(service, cell, runner, workdir, shell string, run *execRun) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropStaleLocked()
	running := 0
	for id, s := range h.sessions {
		if s.service != service || s.closed {
			continue
		}
		// Commands don't count against the one interactive shell, and don't stop one.
		if s.exec != nil || run != nil {
			if s.exec != nil {
				running++
			}
			continue
		}
		if s.user == nil {
			s.closed = true
			delete(h.sessions, id)
			continue
		}
		return "", errShellBusy
	}
	if run != nil && running >= maxExecPerService {
		return "", errExecBusy
	}
	s := &shellSession{
		id: randomHex(16), service: service, cell: cell, runner: runner, workdir: workdir, shell: shell,
		created: time.Now(), attached: make(chan struct{}), done: make(chan struct{}), exec: run,
	}
	h.sessions[s.id] = s
	return s.id, nil
}

var errShellBusy = errString("A shell is already open for this service.")

var errExecBusy = errString("Too many commands are running in this service. Wait for one to finish.")

type errString string

func (e errString) Error() string { return string(e) }

func (h *shellHub) dropStaleLocked() {
	for id, s := range h.sessions {
		if s.user == nil && s.exec == nil && time.Since(s.created) > shellTicketTTL {
			s.closed = true
			delete(h.sessions, id)
		}
	}
}

func (h *shellHub) connectUser(id string, conn *websocket.Conn) *shellSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Expire stale tickets here too, not only when another shell opens: a ticket must not
	// connect long after the access check that issued it.
	h.dropStaleLocked()
	s := h.sessions[id]
	if s == nil || s.closed || s.user != nil {
		return nil
	}
	s.user = conn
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
	svc, err := domainService(e, "writers")
	if err != nil {
		return err
	}
	ticket, err := p.openShellSession(e.Request.Context(), e.App, svc, nil)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, map[string]string{"ticket": ticket})
}

// openShellTicket authorizes a user's shell and returns the console ticket.
func (p *Platform) openShellTicket(ctx context.Context, app core.App, userID, serviceID string) (string, error) {
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return "", apis.NewNotFoundError("Service not found.", nil)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !hasNamespaceAccess(app, ns, userID, "writers") {
		return "", apis.NewNotFoundError("Service not found.", nil)
	}
	return p.openShellSession(ctx, app, svc, nil)
}

// openShellSession picks the cell, waking an On-demand service, and registers a shell on it:
// an interactive one for the console, or a command when run is set. It returns the session ID.
func (p *Platform) openShellSession(ctx context.Context, app core.App, svc *core.Record, run *execRun) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	serviceID := svc.Id
	done := p.beginInteractive(serviceID)
	defer done()
	// A shell runs in a cell of the current release, so that release's runtime decides
	// whether there is one. A saved runtime change waits for its deploy.
	runtimeID := svc.GetString("runtime")
	if rel, err := app.FindRecordById("releases", svc.GetString("release")); err == nil {
		if id := rel.GetString("runtime"); id != "" {
			runtimeID = id
		}
	}
	rt, err := app.FindRecordById("runtimes", runtimeID)
	shell := ""
	if err == nil {
		shell = strings.TrimSpace(rt.GetString("shell"))
	}
	if !shellPath(shell) {
		return "", apis.NewBadRequestError("This runtime has no shell.", nil)
	}
	cells, err := interactiveCells(ctx, app, svc)
	if err != nil {
		return "", err
	}
	var cell *core.Record
	if len(cells) > 0 {
		cell = cells[0]
	}
	if cell == nil {
		return "", apis.NewBadRequestError("Waiting for a starting or running cell on the current release.", nil)
	}
	dir := "/srv"
	if root := strings.Trim(svc.GetString("root_dir"), "/"); root != "" {
		dir = "/srv/" + root
	}
	ticket, err := p.shells.open(svc.Id, cell.Id, cell.GetString("runner"), dir, shell, run)
	if err == errShellBusy || err == errExecBusy {
		return "", apis.NewApiError(http.StatusConflict, err.Error(), nil)
	}
	if err != nil {
		return "", err
	}
	return ticket, nil
}

// Prefer a running cell, then a starting one, using the lowest slot within each
// state. Never attach an interactive session to a superseded or stopped release.
func serviceInteractiveCells(app core.App, svc *core.Record) ([]*core.Record, error) {
	return app.FindRecordsByFilter("cells", "service={:s} && release={:r} && desired_state='running' && (actual_state='running' || actual_state='starting')", "actual_state,slot", 0, 0, dbx.Params{"s": svc.Id, "r": svc.GetString("release")})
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
	body, _ := json.Marshal(map[string]string{"error": msg})
	_ = conn.Write(ctx, websocket.MessageText, body)
}
