package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"angelcloud/backend/internal/abcli"
)

var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	command, err := abcli.NewTerminalCommand(version, os.Getenv("ANGELBASE_URL"), os.Getenv("ANGELBASE_API_KEY"), os.Getenv(abcli.NamespaceEnv))
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		err = command.ExecuteContext(ctx)
	}
	if err == nil {
		return 0
	}
	// A command's own exit status, from service exec: its output already explains it.
	var exit abcli.ExitError
	if errors.As(err, &exit) {
		return exit.Code
	}
	fmt.Fprintln(os.Stderr, "abcli:", err)
	if errors.Is(err, abcli.ErrUsage) {
		return 2
	}
	return 1
}
