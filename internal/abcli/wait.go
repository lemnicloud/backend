package abcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/spf13/pflag"
)

const (
	// defaultWaitSeconds stays under the time most tool hosts allow one call.
	defaultWaitSeconds = 60
	maxWaitSeconds     = 900
)

// waitInterval is how often --wait reads the deployment. Tests shorten it.
var waitInterval = 2 * time.Second

// waitOptions reads --wait and --timeout for a command that supports them.
func (cmd command) waitOptions(flags *pflag.FlagSet) (bool, time.Duration, error) {
	if !cmd.Wait {
		return false, 0, nil
	}
	wait, _ := flags.GetBool("wait")
	seconds, _ := flags.GetInt("timeout")
	if flags.Changed("timeout") && !wait {
		return false, 0, usage("--timeout needs --wait")
	}
	if seconds < 1 || seconds > maxWaitSeconds {
		return false, 0, usage("--timeout must be between 1 and %d seconds", maxWaitSeconds)
	}
	return wait, time.Duration(seconds) * time.Second, nil
}

// runAndWait sends the command, then reads the deployment it returned until it
// succeeds or fails. The result is the finished deployment record, in the output format.
func (cmd command) runAndWait(ctx context.Context, client *Client, path, contentType string, body io.Reader, options Options, timeout time.Duration) (Result, error) {
	res, err := client.request(ctx, cmd.Method, path, contentType, accept(FormatJSON), body, options.ReadOnly)
	if err != nil {
		return Result{}, err
	}
	var deployment struct{ ID, Status string }
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&deployment)
	res.Body.Close()
	if err != nil || deployment.ID == "" {
		return Result{}, errors.New("could not read the deployment to wait for")
	}
	deploymentPath := "/api/collections/deployments/records/" + url.PathEscape(deployment.ID)
	deadline := time.Now().Add(timeout)
	for !finishedDeployment(deployment.Status) {
		wait := min(waitInterval, time.Until(deadline))
		if wait <= 0 {
			return Result{}, fmt.Errorf("stopped waiting after %d seconds: deployment %s started and is still %s. It keeps going; run deployments get %s to follow it", int(timeout.Seconds()), deployment.ID, deployment.Status, deployment.ID)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(wait):
		}
		res, err := client.request(ctx, http.MethodGet, deploymentPath, "", accept(FormatJSON), nil, true)
		if err != nil {
			return Result{}, fmt.Errorf("deployment %s was requested, but reading it failed: %w", deployment.ID, err)
		}
		err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&deployment)
		res.Body.Close()
		if err != nil {
			return Result{}, errors.New("could not read the deployment")
		}
	}
	res, err = client.request(ctx, http.MethodGet, deploymentPath, "", accept(options.Format), nil, true)
	if err != nil {
		return Result{}, err
	}
	return Result{Body: res.Body, ContentType: res.Header.Get("Content-Type"), Format: options.Format, Display: cmd.Display}, nil
}

func finishedDeployment(status string) bool { return status == "succeeded" || status == "failed" }
