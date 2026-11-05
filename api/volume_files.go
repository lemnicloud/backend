package api

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const FileTextLimit = 2 << 20
const FileChunk = 32 << 10
const FileIdle = 90 * time.Second
const (
	FileMeta      byte = 1
	FileData      byte = 2
	FileEnd       byte = 3
	FileHeartbeat byte = 4
)

type FileRequest struct {
	Cursor      string `json:"cursor,omitempty"`
	Op          string `json:"op"`
	Path        string `json:"path"`
	Destination string `json:"destination,omitempty"`
	Replace     bool   `json:"replace,omitempty"`
	Revision    string `json:"revision,omitempty"`
	Content     string `json:"content,omitempty"`
	Sort        string `json:"sort,omitempty"`
	Desc        bool   `json:"desc,omitempty"`
	Page        int    `json:"page,omitempty"`
}
type FileOffer struct {
	ID        string      `json:"id"`
	Volume    string      `json:"volume"`
	Namespace string      `json:"namespace"`
	Request   FileRequest `json:"request"`
}
type FileEntry struct {
	Name     string    `json:"name"`
	Type     string    `json:"type"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}
type FileResponse struct {
	Next     string      `json:"next,omitempty"`
	Status   int         `json:"status"`
	Error    string      `json:"error,omitempty"`
	Entries  []FileEntry `json:"entries,omitempty"`
	Total    int         `json:"total,omitempty"`
	Content  string      `json:"content,omitempty"`
	Revision string      `json:"revision,omitempty"`
	Size     int64       `json:"size,omitempty"`
}

// FileWire frames a full-duplex binary WebSocket stream. Frames are bounded even
// for unbounded uploads/downloads. Heartbeats share the serialized writer.
type FileWire struct {
	Conn net.Conn
	mu   sync.Mutex
}

func (w *FileWire) Write(kind byte, data []byte) error {
	if len(data) > 16<<20 || (kind == FileData && len(data) > FileChunk) {
		return errors.New("file frame too large")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.Conn.SetWriteDeadline(time.Now().Add(FileIdle))
	var h [5]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(data)))
	if err := writeAll(w.Conn, h[:]); err != nil {
		return err
	}
	return writeAll(w.Conn, data)
}
func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		part := b
		if len(part) > FileChunk {
			part = part[:FileChunk]
		}
		n, err := w.Write(part)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
func (w *FileWire) JSON(v any) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return w.Write(FileMeta, b)
}
func (w *FileWire) Read() (byte, []byte, error) {
	_ = w.Conn.SetReadDeadline(time.Now().Add(FileIdle))
	var h [5]byte
	if _, e := io.ReadFull(w.Conn, h[:]); e != nil {
		return 0, nil, e
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > 16<<20 || (h[0] == FileData && n > FileChunk) {
		return 0, nil, errors.New("file frame too large")
	}
	b := make([]byte, n)
	_, e := io.ReadFull(w.Conn, b)
	return h[0], b, e
}
func (w *FileWire) Send(r io.Reader) error {
	b := make([]byte, FileChunk)
	for {
		n, e := r.Read(b)
		if n > 0 {
			if err := w.Write(FileData, b[:n]); err != nil {
				return err
			}
		}
		if e == io.EOF {
			return w.Write(FileEnd, nil)
		}
		if e != nil {
			return e
		}
	}
}
