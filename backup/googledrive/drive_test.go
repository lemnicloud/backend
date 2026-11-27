package googledrive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"angelcloud/backend/backup"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func testDrive(t *testing.T, handler http.HandlerFunc) *Folder {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := &Client{http: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		target := srv.URL + r.URL.RequestURI()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			return nil, err
		}
		req.Header = r.Header.Clone()
		return http.DefaultTransport.RoundTrip(req)
	})}, api: "https://www.googleapis.com/drive/v3", upload: "https://www.googleapis.com/upload/drive/v3"}
	return &Folder{Client: c, ID: "folder"}
}
func TestUploadChunkBoundariesAndCompletion(t *testing.T) {
	for _, size := range []int{0, 123, chunkSize, chunkSize + 17} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var received bytes.Buffer
			finished := false
			f := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					var metadata map[string]any
					json.NewDecoder(r.Body).Decode(&metadata)
					if metadata["name"] != "data.tar.zst" || metadata["mimeType"] != "application/zstd" {
						t.Error(metadata)
					}
					w.Header().Set("Location", "https://www.googleapis.com/upload/session")
					return
				}
				if r.Method != "PUT" {
					t.Fatalf("method %s", r.Method)
				}
				if r.Header.Get("Content-Type") != "application/zstd" {
					t.Error("incorrect archive content type")
				}
				n, _ := io.Copy(&received, r.Body)
				if n > chunkSize {
					t.Error("unbounded chunk")
				}
				if strings.HasSuffix(r.Header.Get("Content-Range"), fmt.Sprintf("/%d", size)) {
					finished = true
					fmt.Fprintf(w, `{"id":"uploaded-file","size":"%d"}`, size)
					return
				}
				w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received.Len()-1))
				w.WriteHeader(308)
			})
			var sent int64
			result, err := f.Upload(context.Background(), backup.Export{ID: "backup", Namespace: "namespace", ScheduleID: "schedule", Filename: "data.tar.zst"}, bytes.NewReader(bytes.Repeat([]byte("a"), size)), func(n int64) { sent += n })
			if err != nil || !finished || received.Len() != size || result.Bytes != int64(size) || sent != int64(size) {
				t.Fatalf("upload = %+v %v bytes=%d sent=%d", result, err, received.Len(), sent)
			}
		})
	}
}
func TestUploadRejectsPartialArchiveAndUntrustedSession(t *testing.T) {
	f := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://attacker.example/session")
	})
	if _, err := f.Upload(context.Background(), backup.Export{}, strings.NewReader("data"), nil); err == nil {
		t.Fatal("accepted untrusted credential destination")
	}
	f = testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.Header().Set("Location", "https://www.googleapis.com/upload/session")
			return
		}
		w.Header().Set("Range", "bytes=0-1")
		w.WriteHeader(308)
	})
	if _, err := f.Upload(context.Background(), backup.Export{}, strings.NewReader("data"), nil); err == nil {
		t.Fatal("accepted incomplete final upload")
	}
}
func TestRetentionIsScopedAndKeepsLatest(t *testing.T) {
	var deleted []string
	f := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			q := r.URL.Query().Get("q")
			if !strings.Contains(q, "'folder' in parents") || !strings.Contains(q, "angelcloud_schedule") || !strings.Contains(q, "angelcloud_namespace") {
				t.Error(q)
			}
			io.WriteString(w, `{"files":[{"id":"old","createdTime":"2026-01-01","appProperties":{"angelcloud_schedule":"job","angelcloud_namespace":"ns","angelcloud_backup":"a"}},{"id":"new","createdTime":"2026-01-02","appProperties":{"angelcloud_schedule":"job","angelcloud_namespace":"ns","angelcloud_backup":"b"}}]}`)
			return
		}
		deleted = append(deleted, r.URL.Path)
		w.WriteHeader(204)
	})
	if err := f.Prune(context.Background(), backup.Export{Namespace: "ns", ScheduleID: "job"}, 1); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != "/drive/v3/files/old" {
		t.Fatal(deleted)
	}
}
func TestFindCompletedUploadMakesRetryIdempotent(t *testing.T) {
	f := testDrive(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("q"), "angelcloud_backup") {
			t.Error("unscoped lookup")
		}
		io.WriteString(w, `{"files":[{"id":"existing","size":"42"}]}`)
	})
	result, found, err := f.Find(context.Background(), backup.Export{ID: "backup", Namespace: "ns", ScheduleID: "job"})
	if err != nil || !found || result.FileID != "existing" || result.Bytes != 42 {
		t.Fatalf("find = %+v %v %v", result, found, err)
	}
}
