// Package backup owns provider-neutral exports of stable filesystem snapshots.
package backup

import (
	"archive/tar"
	"context"
	"errors"
	"github.com/klauspost/compress/zstd"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

type Export struct{ ID, Namespace, ScheduleID, Filename string }
type Result struct {
	FileID string
	Bytes  int64
}
type RetentionError struct{}

func (RetentionError) Error() string {
	return "Backup uploaded, but older backups could not be removed."
}

// Providers own remote identity, upload, and retention. They receive no live-volume paths.
type Destination interface {
	Find(context.Context, Export) (Result, bool, error)
	// Upload calls sent, when it is not nil, with each run of archive bytes the
	// destination has acknowledged.
	Upload(ctx context.Context, export Export, archive io.Reader, sent func(int64)) (Result, error)
	Prune(context.Context, Export, int) error
}

// Progress receives byte counts as an export advances. Either func may be nil.
type Progress struct {
	// Archived is uncompressed regular-file content copied into the archive.
	Archived func(int64)
	// Sent is compressed archive bytes the destination acknowledged.
	Sent func(int64)
}

// Run streams an archive with bounded memory. A retry uses the same held snapshot.
// A destination that already holds the export reads nothing and reports no progress.
func Run(ctx context.Context, root string, destination Destination, export Export, keep int, progress Progress) (Result, error) {
	result, found, err := destination.Find(ctx, export)
	if err != nil {
		return result, err
	}
	if !found {
		reader, writer := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := Archive(ctx, root, writer, progress.Archived)
			writer.CloseWithError(err)
			done <- err
		}()
		result, err = destination.Upload(ctx, export, reader, progress.Sent)
		reader.CloseWithError(errors.New("upload ended"))
		archiveErr := <-done
		if err != nil {
			return result, err
		}
		if archiveErr != nil {
			return result, archiveErr
		}
	}
	if keep > 0 {
		if err = destination.Prune(ctx, export, keep); err != nil {
			return result, RetentionError{}
		}
	}
	return result, nil
}

// Archive writes dir as a .tar.zst stream. archived, when it is not nil, is called with
// the regular-file content bytes as they are copied in; headers, directories and links
// are not counted.
func Archive(ctx context.Context, dir string, out io.Writer, archived func(int64)) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	compressor, err := zstd.NewWriter(out, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return err
	}
	tarWriter := tar.NewWriter(compressor)
	var walk func(string) error
	walk = func(parent string) error {
		directory, err := root.OpenFile(parent, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer directory.Close()
		for {
			entries, readErr := directory.ReadDir(128)
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if entry.Name() == ".zfs" || strings.HasPrefix(entry.Name(), "._angelcloud") {
					continue
				}
				relative := filepath.Join(parent, entry.Name())
				info, err := root.Lstat(relative)
				if err != nil {
					return err
				}
				link := ""
				if info.Mode()&os.ModeSymlink != 0 {
					link, err = root.Readlink(relative)
					if err != nil {
						return err
					}
				}
				if !info.Mode().IsRegular() && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					continue
				}
				header, err := tar.FileInfoHeader(info, link)
				if err != nil {
					return err
				}
				header.Name = filepath.ToSlash(relative)
				if err = tarWriter.WriteHeader(header); err != nil {
					return err
				}
				if info.IsDir() {
					if err = walk(relative); err != nil {
						return err
					}
					continue
				}
				if !info.Mode().IsRegular() {
					continue
				}
				file, err := root.OpenFile(relative, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
				if err != nil {
					return err
				}
				opened, err := file.Stat()
				if err == nil && !opened.Mode().IsRegular() {
					err = errors.New("snapshot contains a nonregular file")
				}
				if err == nil {
					var w io.Writer = tarWriter
					if archived != nil {
						w = countingWriter{w: tarWriter, add: archived}
					}
					_, err = io.CopyN(w, file, info.Size())
				}
				closeErr := file.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	err = walk(".")
	tarErr := tarWriter.Close()
	compressionErr := compressor.Close()
	if err != nil {
		return err
	}
	if tarErr != nil {
		return tarErr
	}
	return compressionErr
}

// countingWriter reports the bytes each write accepted.
type countingWriter struct {
	w   io.Writer
	add func(int64)
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.add(int64(n))
	}
	return n, err
}
