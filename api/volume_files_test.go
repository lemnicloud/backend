package api

import (
	"bytes"
	"io"
	"net"
	"testing"
)

func TestFileWireLargeStreaming(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	sender, receiver := &FileWire{Conn: a}, &FileWire{Conn: b}
	data := bytes.Repeat([]byte("stream-data-"), 1000000)
	done := make(chan error, 1)
	go func() { done <- sender.Send(bytes.NewReader(data)) }()
	total := 0
	for {
		kind, chunk, e := receiver.Read()
		if e != nil {
			t.Fatal(e)
		}
		if kind == FileEnd {
			break
		}
		if kind != FileData || len(chunk) > FileChunk {
			t.Fatal("unbounded or invalid data frame")
		}
		if !bytes.Equal(chunk, data[total:total+len(chunk)]) {
			t.Fatal("stream corrupted")
		}
		total += len(chunk)
	}
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if total != len(data) {
		t.Fatalf("truncated stream: %d", total)
	}
}
func TestFileWireHeartbeatAndMetadata(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	w, r := &FileWire{Conn: a}, &FileWire{Conn: b}
	go func() { _ = w.Write(FileHeartbeat, nil); _ = w.JSON(FileResponse{Status: 200, Content: "hello"}) }()
	kind, _, e := r.Read()
	if e != nil || kind != FileHeartbeat {
		t.Fatal("heartbeat")
	}
	kind, data, e := r.Read()
	if e != nil || kind != FileMeta || !bytes.Contains(data, []byte("hello")) {
		t.Fatal("metadata")
	}
}
func TestFileWireRejectsOversizedFrames(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { _, _ = a.Write([]byte{FileData, 255, 255, 255, 255}) }()
	if _, _, e := (&FileWire{Conn: b}).Read(); e == nil || e == io.EOF {
		t.Fatal("accepted oversized frame")
	}
}
