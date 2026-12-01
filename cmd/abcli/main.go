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
	fmt.Fprintln(os.Stderr, "abcli:", err)
	if errors.Is(err, abcli.ErrUsage) {
		return 2
	}
	return 1
}
