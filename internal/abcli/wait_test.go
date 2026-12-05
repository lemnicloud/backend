package abcli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// deployServer answers a deploy and then reports each status in turn for the deployment.
func deployServer(t *testing.T, statuses ...string) (*Client, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/services/svc000000000001/deploy":
			io.WriteString(w, `{"id":"dep1","status":"checking_out"}`)
		case "GET /api/collections/deployments/records/dep1":
			i := int(reads.Add(1)) - 1
			io.WriteString(w, `{"id":"dep1","status":"`+statuses[min(i, len(statuses)-1)]+`"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "key", "ns0000000000001", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client, &reads
}

func runDeploy(t *testing.T, client *Client, extra ...string) (string, error) {
	t.Helper()
	waitInterval = time.Millisecond
	args := append([]string{"services", "deploy", "svc000000000001"}, extra...)
	res, err := Run(context.Background(), args, client, Options{Format: FormatJSON})
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return string(raw), nil
}

func TestDeployWaitSucceeds(t *testing.T) {
	client, reads := deployServer(t, "checking_out", "building", "rolling_out", "succeeded")
	out, err := runDeploy(t, client, "--wait")
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ ID, Status string }
	if json.Unmarshal([]byte(out), &got) != nil || got.Status != "succeeded" {
		t.Fatalf("got %s", out)
	}
	if reads.Load() < 4 {
		t.Fatalf("stopped polling early after %d reads", reads.Load())
	}
}

func TestDeployWaitReturnsFailedDeployment(t *testing.T) {
	client, _ := deployServer(t, "building", "failed")
	out, err := runDeploy(t, client, "--wait")
	if err != nil || !strings.Contains(out, `"status":"failed"`) {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestDeployWaitTimesOut(t *testing.T) {
	client, _ := deployServer(t, "building")
	waitInterval = 10 * time.Millisecond
	args := []string{"services", "deploy", "svc000000000001", "--wait", "--timeout", "1"}
	start := time.Now()
	_, err := Run(context.Background(), args, client, Options{Format: FormatJSON})
	if err == nil || !strings.Contains(err.Error(), "stopped waiting after 1 seconds") || !strings.Contains(err.Error(), "dep1") || !strings.Contains(err.Error(), "building") {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not stop at the timeout")
	}
}

func TestDeployWithoutWaitReturnsImmediately(t *testing.T) {
	client, reads := deployServer(t, "succeeded")
	out, err := runDeploy(t, client)
	if err != nil || !strings.Contains(out, "checking_out") || reads.Load() != 0 {
		t.Fatalf("got %q, %v, %d reads", out, err, reads.Load())
	}
}

func TestDeployTimeoutNeedsWaitAndIsBounded(t *testing.T) {
	client, _ := deployServer(t, "succeeded")
	for _, args := range [][]string{{"--timeout", "5"}, {"--wait", "--timeout", "0"}, {"--wait", "--timeout", "901"}} {
		if _, err := runDeploy(t, client, args...); err == nil || !strings.Contains(err.Error(), "--timeout") {
			t.Fatalf("%v: got %v", args, err)
		}
	}
}

func TestDeployWaitShowsInDiscovery(t *testing.T) {
	out, err := DiscoverCommands("services deploy")
	if err != nil || !strings.Contains(string(out), "--wait") || !strings.Contains(string(out), "--timeout") {
		t.Fatalf("discovery lacks --wait: %v", err)
	}
}

func TestMaxWaitCapsTheTimeout(t *testing.T) {
	client, _ := deployServer(t, "building")
	waitInterval = 10 * time.Millisecond
	args := []string{"services", "deploy", "svc000000000001", "--wait", "--timeout", "900"}
	start := time.Now()
	_, err := Run(context.Background(), args, client, Options{Format: FormatJSON, MaxWait: time.Second})
	if err == nil || !strings.Contains(err.Error(), "stopped waiting after 1 seconds") || !strings.Contains(err.Error(), "deployments get dep1") {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("did not stop at MaxWait")
	}
}
