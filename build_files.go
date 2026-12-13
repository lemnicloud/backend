package main

import (
	"io/fs"
	"net/http"
	"os"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Resolve each open within the current build, including symlink targets.
// Deployments can replace the build directory while the server is running.
type buildFS string

func (dir buildFS) Open(name string) (fs.File, error) {
	return dir.open(name)
}

func (dir buildFS) open(name string) (*os.File, error) {
	if dir == "" || !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	return os.OpenInRoot(string(dir), name)
}

type buildFile struct {
	*os.File
	info fs.FileInfo
}

func openBuildFile(dir, name string) (*buildFile, bool) {
	f, err := buildFS(dir).open(name)
	if err != nil {
		return nil, false
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, false
	}
	return &buildFile{f, info}, true
}

func (file *buildFile) serve(e *core.RequestEvent, contentType string) error {
	defer file.Close()
	h := e.Response.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	if contentType != "" {
		h.Set("Content-Type", contentType)
		h.Set("Cache-Control", "no-cache")
	}
	http.ServeContent(e.Response, e.Request, file.info.Name(), file.info.ModTime(), file.File)
	return nil
}
