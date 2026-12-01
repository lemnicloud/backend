package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"angelcloud/backend/internal/abcli"
)

var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(version)
		return 0
	}
	client, err := abcli.NewClient(os.Getenv("ANGELBASE_URL"), os.Getenv("ANGELBASE_API_KEY"), "", nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "abcli:", err)
		return 2
	}
	result, err := abcli.Run(context.Background(), os.Args[1:], client, abcli.Options{Stdin: os.Stdin})
	if err == nil {
		defer result.Body.Close()
		_, err = io.Copy(os.Stdout, result.Body)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "abcli:", err)
		if errors.Is(err, abcli.ErrUsage) {
			return 2
		}
		return 1
	}
	return 0
}
