package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"github.com/klauspost/compress/zstd"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchivePreservesFilesAndLinksWithoutReadingOutside(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("outside-canary"), 0600)
	os.Mkdir(filepath.Join(dir, "data"), 0750)
	os.WriteFile(filepath.Join(dir, "data", "hello"), []byte("hello"), 0640)
	os.WriteFile(filepath.Join(dir, "._angelcloud-storage"), []byte("internal"), 0600)
	os.Symlink(outside, filepath.Join(dir, "link"))
	var out bytes.Buffer
	if err := Archive(context.Background(), dir, &out, nil); err != nil {
		t.Fatal(err)
	}
	gz, err := zstd.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	found := map[string]string{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		found[header.Name] = string(data)
		if header.Name == "link" && (header.Typeflag != tar.TypeSymlink || header.Linkname != outside) {
			t.Fatalf("link = %+v", header)
		}
	}
	if _, err := io.Copy(io.Discard, gz); err != nil {
		t.Fatal("invalid zstd trailer", err)
	}
	if found["data/hello"] != "hello" {
		t.Fatal(found)
	}
	if _, ok := found["._angelcloud-storage"]; ok {
		t.Fatal("exported internal storage")
	}
	for _, data := range found {
		if strings.Contains(data, "outside-canary") {
			t.Fatal("read outside")
		}
	}
}

type fakeDestination struct {
	found                 bool
	uploadErr, errorPrune error
	uploads, prunes       int
}

func (f *fakeDestination) Find(context.Context, Export) (Result, bool, error) {
	return Result{FileID: "existing"}, f.found, nil
}
func (f *fakeDestination) Upload(_ context.Context, _ Export, r io.Reader, sent func(int64)) (Result, error) {
	f.uploads++
	if f.uploadErr != nil {
		return Result{}, f.uploadErr
	}
	n, err := io.Copy(io.Discard, r)
	if sent != nil {
		sent(n)
	}
	return Result{FileID: "new"}, err
}
func (f *fakeDestination) Prune(context.Context, Export, int) error { f.prunes++; return f.errorPrune }
func TestRunRetryAndFailures(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "file"), []byte("data"), 0600)
	reused := &fakeDestination{found: true}
	if _, err := Run(context.Background(), "nonexistent", reused, Export{}, 2, Progress{}); err != nil || reused.uploads != 0 || reused.prunes != 1 {
		t.Fatalf("reused = %+v %v", reused, err)
	}
	failed := &fakeDestination{uploadErr: errors.New("offline")}
	if _, err := Run(context.Background(), root, failed, Export{}, 2, Progress{}); err == nil || failed.prunes != 0 {
		t.Fatal("pruned after failed upload")
	}
	incomplete := &fakeDestination{}
	if _, err := Run(context.Background(), "nonexistent", incomplete, Export{}, 2, Progress{}); err == nil || incomplete.prunes != 0 {
		t.Fatal("archive failure was successful")
	}
	retained := &fakeDestination{errorPrune: errors.New("offline")}
	result, err := Run(context.Background(), root, retained, Export{}, 2, Progress{})
	var retention RetentionError
	if !errors.As(err, &retention) || result.FileID != "new" {
		t.Fatalf("retention = %+v %v", result, err)
	}
}

func TestRunReportsArchivedAndSentBytes(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a"), bytes.Repeat([]byte("x"), 70000), 0600)
	os.Mkdir(filepath.Join(root, "dir"), 0700)
	os.WriteFile(filepath.Join(root, "dir", "b"), []byte("hello"), 0600)
	os.Symlink("a", filepath.Join(root, "link"))
	var archived, sent int64
	if _, err := Run(context.Background(), root, &fakeDestination{}, Export{}, 0, Progress{Archived: func(n int64) { archived += n }, Sent: func(n int64) { sent += n }}); err != nil {
		t.Fatal(err)
	}
	if archived != 70005 {
		t.Fatalf("archived = %d, want the file content only", archived)
	}
	if sent <= 0 || sent >= archived {
		t.Fatalf("sent = %d, want the compressed size", sent)
	}
	archived, sent = 0, 0
	if _, err := Run(context.Background(), root, &fakeDestination{found: true}, Export{}, 0, Progress{Archived: func(n int64) { archived += n }, Sent: func(n int64) { sent += n }}); err != nil || archived != 0 || sent != 0 {
		t.Fatalf("existing export reported %d/%d %v", archived, sent, err)
	}
}
