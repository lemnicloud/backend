package platform

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Running a command in a service (POST /api/services/{id}/exec): the runtime's shell runs it
// with `-c` in one starting or running cell, as the service's user, in /srv (or the root
// directory), with no terminal. The response has its stdout, stderr and exit code. It's the
// non-interactive form of the console's Shell, for abcli and agents.

const (
	maxExecPerService  = 4
	maxExecCommand     = 16 << 10
	maxExecStdin       = 1 << 20
	maxExecOutput      = 1 << 20
	defaultExecTimeout = 60
	maxExecTimeout     = 600
)

// execRun is one command's input and what came back.
type execRun struct {
	command string
	stdin   []byte

	mu        sync.Mutex
	stdout    []byte
	stderr    []byte
	truncated bool
	exitCode  int
	exited    bool
	startErr  string
	finished  chan struct{}
}

func (r *execRun) add(stderr bool, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	room := maxExecOutput - len(r.stdout) - len(r.stderr)
	if room <= 0 {
		r.truncated = true
		return
	}
	if len(data) > room {
		data = data[:room]
		r.truncated = true
	}
	if stderr {
		r.stderr = append(r.stderr, data...)
	} else {
		r.stdout = append(r.stdout, data...)
	}
}

func (r *execRun) finish() {
	select {
	case <-r.finished:
	default:
		close(r.finished)
	}
}

func execCommand(s *shellSession) string {
	if s.exec == nil {
		return ""
	}
	return s.exec.command
}

// bridgeExecGRPC sends the command's stdin, then collects its output until it exits. When the
// request ends first (a timeout, or the caller went away), it closes the stream, and the
// runner kills the command.
func bridgeExecGRPC(run *execRun, ended <-chan struct{}, stream runnerv1.Runner_ShellServer) error {
	defer run.finish()
	for data := run.stdin; ; {
		chunk := data
		if len(chunk) > 32<<10 {
			chunk = chunk[:32<<10]
		}
		data = data[len(chunk):]
		if err := stream.Send(&runnerv1.ShellBackend{Body: &runnerv1.ShellBackend_Stdin{Stdin: &runnerv1.ShellStdin{Data: chunk, Eof: len(data) == 0}}}); err != nil {
			return err
		}
		if len(data) == 0 {
			break
		}
	}
	msgs := make(chan *runnerv1.ShellRunner)
	failed := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				failed <- err
				return
			}
			select {
			case msgs <- msg:
			case <-ended:
				return
			}
		}
	}()
	for {
		var msg *runnerv1.ShellRunner
		select {
		case <-ended:
			return status.Error(codes.Canceled, "the command was stopped")
		case err := <-failed:
			return err
		case msg = <-msgs:
		}
		switch {
		case msg.GetStdout() != nil:
			run.add(false, msg.GetStdout().GetData())
		case msg.GetStderr() != nil:
			run.add(true, msg.GetStderr().GetData())
		case msg.GetStartError() != nil:
			run.mu.Lock()
			run.startErr = msg.GetStartError().GetMessage()
			run.mu.Unlock()
			return nil
		case msg.GetExit() != nil:
			run.mu.Lock()
			run.exitCode, run.exited = int(msg.GetExit().GetCode()), true
			run.mu.Unlock()
			return nil
		}
	}
}

func (p *Platform) execCommand(e *core.RequestEvent) error {
	svc, err := domainService(e, "writers")
	if err != nil {
		return err
	}
	var body struct {
		Command string `json:"command"`
		Stdin   string `json:"stdin"`
		Timeout int    `json:"timeout"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Send a JSON body with the command to run.", nil)
	}
	body.Command = strings.TrimSpace(body.Command)
	switch {
	case body.Command == "":
		return e.BadRequestError("Give the command to run.", nil)
	case len(body.Command) > maxExecCommand:
		return e.BadRequestError("The command is longer than 16 KB.", nil)
	case strings.ContainsRune(body.Command, 0):
		return e.BadRequestError("The command can't contain a NUL byte.", nil)
	case len(body.Stdin) > maxExecStdin:
		return e.BadRequestError("Standard input is larger than 1 MB.", nil)
	}
	timeout := body.Timeout
	if timeout == 0 {
		timeout = defaultExecTimeout
	}
	if timeout < 1 || timeout > maxExecTimeout {
		return e.BadRequestError("The timeout must be between 1 and 600 seconds.", nil)
	}
	e.Set("activity_details", map[string]any{"command": activityText(body.Command), "timeout": timeout})

	run := &execRun{command: body.Command, stdin: []byte(body.Stdin), finished: make(chan struct{})}
	ctx, cancel := context.WithTimeout(e.Request.Context(), time.Duration(timeout)*time.Second+shellAttach)
	defer cancel()
	done := p.beginInteractive(svc.Id)
	defer done()
	id, err := p.openShellSession(ctx, e.App, svc, run)
	if err != nil {
		return err
	}
	p.shells.mu.Lock()
	s := p.shells.sessions[id]
	p.shells.mu.Unlock()
	if s == nil {
		return e.InternalServerError("The command couldn't start.", nil)
	}
	defer p.shells.end(s)
	p.dispatchShellGRPC(s)

	select {
	case <-s.attached:
	case <-time.After(shellAttach):
		return e.Error(http.StatusServiceUnavailable, "The runner didn't start the command.", nil)
	case <-ctx.Done():
		return ctx.Err()
	}
	timedOut := false
	select {
	case <-run.finished:
	case <-time.After(time.Duration(timeout) * time.Second):
		timedOut = true
	case <-e.Request.Context().Done():
		return e.Request.Context().Err()
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.startErr != "" {
		return e.BadRequestError(run.startErr, nil)
	}
	exit := any(run.exitCode)
	if !run.exited {
		exit = nil
	}
	result := map[string]any{
		"exit_code": exit,
		"stdout":    string(run.stdout),
		"stderr":    string(run.stderr),
		"truncated": run.truncated,
		"timed_out": timedOut,
	}
	// Only the reply and its activity event commit together. The wake and the command ran
	// outside the transaction, so they neither waited on it nor held the writer.
	return activityTransaction(e, func() error { return e.JSON(http.StatusOK, result) })
}
