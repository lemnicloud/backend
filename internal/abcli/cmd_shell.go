package abcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"
)

// ExitError ends abcli with a command's own exit status, such as service exec's. main prints
// nothing for it.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// hostedExecTimeout keeps a command under MCP's wait, so the tool call returns in time.
const hostedExecTimeout = 35

func init() {
	addCommand(&command{
		Noun: "service", Verb: "exec", Short: "Run a command in a service and print its output", Level: LevelWrite,
		Long: "Run a command in one of the service's running cells, through the runtime's shell, as the service's user, in /srv " +
			"(or its root directory), with its variables and no terminal. A sleeping On-demand service wakes first. " +
			"Put the command after --. One argument is passed to the shell as written, so pipes and && work; several are quoted one by one. " +
			"abcli prints stdout and stderr and exits with the command's exit status. Under MCP the timeout is at most 35 seconds.",
		Args: []arg{serviceArg, {Name: "command", Help: "The command, after --.", Variadic: true}},
		Flags: []flag{
			{Name: "timeout", Kind: kindInt, Help: "Seconds before the command is stopped, 1 to 600. Default 60 (30 under MCP)."},
			{Name: "stdin", Kind: kindString, Help: "Standard input for the command. In a terminal, piped input is used when this is left out."},
		},
		Examples: []string{"service exec web -- ls -la", "service exec db -- \"mariadb -e 'show databases'\"", "service exec blog -- wp plugin list"},
		Intents:  []string{"run a command", "ssh", "execute", "console", "terminal", "artisan", "manage.py"},
		Run:      serviceExec,
	})
	addCommand(&command{
		Noun: "service", Verb: "shell", Short: "Open an interactive shell in a service (terminal only)", Level: LevelWrite,
		Long: "Open an interactive shell in one of the service's running cells, as in the console's Shell tab: as the service's user, " +
			"in /srv, with its variables. One shell per service at a time. Exit the shell, or press Ctrl-D, to leave. " +
			"Agents use service exec instead.",
		Args:     []arg{serviceArg},
		Examples: []string{"service shell web"},
		Intents:  []string{"ssh", "terminal", "console", "interactive"},
		Run:      serviceShell,
	})
}

// execCommandLine is the shell command for service exec's arguments: one is used as written,
// several are quoted for sh one by one.
func execCommandLine(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.IndexFunc(a, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,@%+", r))
		}) < 0 {
			quoted[i] = a
			continue
		}
		quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func serviceExec(x *ctx) error {
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	words := x.rest(1)
	if len(words) == 0 {
		return usage("give the command after --, such as abcli service exec %s -- ls -la", x.arg(0))
	}
	timeout := x.num("timeout")
	switch {
	case timeout == 0 && x.hosted:
		timeout = 30
	case timeout == 0:
		timeout = 60
	case timeout < 1 || timeout > 600:
		return usage("--timeout must be between 1 and 600 seconds")
	case x.hosted && timeout > hostedExecTimeout:
		timeout = hostedExecTimeout
	}
	body := map[string]any{"command": execCommandLine(words), "timeout": timeout}
	if x.changed("stdin") {
		body["stdin"] = x.str("stdin")
	} else if !x.hosted {
		if f, ok := x.in.(*os.File); ok && !term.IsTerminal(int(f.Fd())) {
			data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
			if err != nil {
				return err
			}
			if len(data) > 1<<20 {
				return usage("standard input is larger than 1 MB")
			}
			body["stdin"] = string(data)
		}
	}
	raw, err := x.client.callTimeout(x, http.MethodPost, "/api/services/"+pathID(id)+"/exec", body, time.Duration(timeout+60)*time.Second)
	if err != nil {
		return err
	}
	var res struct {
		ExitCode  *int   `json:"exit_code"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Truncated bool   `json:"truncated"`
		TimedOut  bool   `json:"timed_out"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return errors.New("could not read the command's result")
	}
	if x.format != FormatHuman || x.hosted {
		return x.print(raw, view{})
	}
	io.WriteString(x.out, res.Stdout)
	io.WriteString(x.errOut, res.Stderr)
	if res.Truncated {
		x.note("abcli: output past 1 MB was cut off")
	}
	switch {
	case res.TimedOut:
		x.note("abcli: the command was stopped after %d seconds", timeout)
		return ExitError{Code: 124}
	case res.ExitCode != nil && *res.ExitCode != 0:
		return ExitError{Code: *res.ExitCode}
	}
	return nil
}

func serviceShell(x *ctx) error {
	if x.hosted {
		return usage("service shell needs a terminal. Use service exec to run a command")
	}
	in, ok := x.in.(*os.File)
	if !ok || !term.IsTerminal(int(in.Fd())) {
		return usage("service shell needs a terminal. Use service exec to run a command")
	}
	id, err := x.resolve("service", x.arg(0))
	if err != nil {
		return err
	}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/shell", nil, nil)
	if err != nil {
		return err
	}
	var opened struct{ Ticket string }
	if json.Unmarshal(raw, &opened) != nil || opened.Ticket == "" {
		return errors.New("could not open the shell")
	}
	scheme := "wss"
	if x.client.origin.Scheme == "http" {
		scheme = "ws"
	}
	ctx, cancel := context.WithCancel(x)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, scheme+"://"+x.client.origin.Host+"/api/shells/"+opened.Ticket, nil)
	if err != nil {
		return fmt.Errorf("could not connect to the shell: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	state, err := term.MakeRaw(int(in.Fd()))
	if err != nil {
		return err
	}
	defer term.Restore(int(in.Fd()), state)

	var writeMu sync.Mutex
	write := func(typ websocket.MessageType, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(ctx, typ, data)
	}
	sendSize := func() {
		if cols, rows, err := term.GetSize(int(in.Fd())); err == nil && cols > 0 && rows > 0 {
			size, _ := json.Marshal(map[string]int{"cols": min(cols, 500), "rows": min(rows, 500)})
			_ = write(websocket.MessageText, size)
		}
	}
	sendSize()
	stopResize := watchResize(ctx, sendSize)
	defer stopResize()

	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				if write(websocket.MessageBinary, append([]byte(nil), buf[:n]...)) != nil {
					cancel()
					return
				}
			}
			if err != nil {
				cancel()
				return
			}
		}
	}()
	var failure string
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			break
		}
		if typ == websocket.MessageBinary {
			_, _ = x.out.Write(data)
			continue
		}
		var msg struct{ Error string }
		if json.Unmarshal(data, &msg) == nil && msg.Error != "" {
			failure = msg.Error
		}
	}
	term.Restore(int(in.Fd()), state)
	if failure != "" {
		return errors.New(failure)
	}
	return nil
}
