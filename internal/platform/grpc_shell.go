package platform

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (p *Platform) dispatchShellGRPC(s *shellSession) {
	if s == nil || p.runnerSrv == nil {
		return
	}
	sess := p.runnerSrv.broker.current(s.runner)
	if sess == nil {
		return
	}
	p.shells.mu.Lock()
	if s.closed || (s.user == nil && s.exec == nil) || s.grpc || s.claimed {
		p.shells.mu.Unlock()
		return
	}
	s.grpc = true
	s.nonce = randomHex(16)
	p.shells.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.runnerSrv.push(ctx, s.runner, shellPush(s)); err != nil {
		p.app.Logger().Warn("shell push failed", "shell", s.id, "error", err)
	}
}

func shellPush(s *shellSession) *runnerv1.BackendToRunner {
	return &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_OpenShell{OpenShell: &runnerv1.OpenShell{
		RequestId: s.id, CellId: s.cell, Workdir: s.workdir, Shell: s.shell, Nonce: s.nonce, Command: execCommand(s),
	}}}
}

func (h *shellHub) claimGRPC(id, nonce, runner string) *shellSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil || s.closed || s.claimed || s.runnerOn || s.runner != runner || (s.user == nil && s.exec == nil) || !s.grpc || s.nonce == "" || s.nonce != nonce {
		return nil
	}
	s.claimed = true
	s.runnerOn = true
	return s
}

func (s *runnerServer) Shell(stream runnerv1.Runner_ShellServer) error {
	runner := runnerFromContext(stream.Context())
	if runner == nil {
		return status.Error(codes.Unauthenticated, "runner authentication required")
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	attach := msg.GetAttach()
	if attach == nil {
		return status.Error(codes.InvalidArgument, "the first message must be attach")
	}
	sess := s.broker.current(runner.Id)
	if sess == nil || attach.GetSessionGeneration() != sess.generation {
		return status.Error(codes.Aborted, "stale session")
	}
	sh := s.p.shells.claimGRPC(attach.GetRequestId(), attach.GetNonce(), runner.Id)
	if sh == nil {
		return status.Error(codes.NotFound, "shell not found")
	}
	defer s.p.shells.end(sh)
	if err := stream.Send(&runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Attached{Attached: &runnerv1.ShellAttached{RequestId: sh.id}}}); err != nil {
		return err
	}
	select {
	case <-sh.attached:
	default:
		close(sh.attached)
	}
	if sh.exec != nil {
		return bridgeExecGRPC(sh.exec, sh.done, stream)
	}
	return bridgeShellGRPC(sh.user, stream)
}

// bridgeShellGRPC copies console input to the runner and runner output to the console.
// The idle timer resets only when the console sends input.
func bridgeShellGRPC(user *websocket.Conn, stream runnerv1.Runner_ShellServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	defer user.Close(websocket.StatusNormalClosure, "")

	var last struct {
		mu sync.Mutex
		at time.Time
	}
	last.at = time.Now()
	touch := func() {
		last.mu.Lock()
		last.at = time.Now()
		last.mu.Unlock()
	}
	var sendMu sync.Mutex
	send := func(msg *runnerv1.ShellBackend) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(msg)
	}

	recv := make(chan *runnerv1.ShellRunner, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				cancel()
				return
			}
			select {
			case recv <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		for {
			typ, data, err := user.Read(ctx)
			if err != nil {
				cancel()
				return
			}
			touch()
			var msg *runnerv1.ShellBackend
			switch typ {
			case websocket.MessageBinary:
				if len(data) == 0 {
					continue
				}
				msg = &runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Stdin{Stdin: &runnerv1.ShellStdin{Data: append([]byte(nil), data...)}}}
			case websocket.MessageText:
				var size struct {
					Cols uint32 `json:"cols"`
					Rows uint32 `json:"rows"`
				}
				if json.Unmarshal(data, &size) != nil || size.Cols < 1 || size.Cols > 500 || size.Rows < 1 || size.Rows > 500 {
					continue
				}
				msg = &runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Resize{Resize: &runnerv1.ShellResize{Cols: size.Cols, Rows: size.Rows}}}
			default:
				continue
			}
			if send(msg) != nil {
				cancel()
				return
			}
		}
	}()

	idle := time.NewTicker(30 * time.Second)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-idle.C:
			last.mu.Lock()
			quiet := time.Since(last.at) > shellIdle
			last.mu.Unlock()
			if quiet {
				cancel()
				return status.Error(codes.DeadlineExceeded, "shell idle")
			}
		case msg := <-recv:
			switch {
			case msg.GetStartError() != nil:
				writeShellError(user, msg.GetStartError().GetMessage())
				return nil
			case msg.GetExit() != nil:
				return nil
			case msg.GetStdout() != nil:
				data := msg.GetStdout().GetData()
				if len(data) == 0 {
					continue
				}
				wctx, stop := context.WithTimeout(ctx, 10*time.Second)
				err := user.Write(wctx, websocket.MessageBinary, data)
				stop()
				if err != nil {
					return err
				}
			}
		}
	}
}
