package platform

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// awsChunkReader decodes an aws-chunked body with an unsigned trailer.
// Signed chunk streaming is refused before this reader is constructed.
type awsChunkReader struct {
	in    *bufio.Reader
	left  int64
	done  bool
	crc   uint32
	table *crc32.Table
	err   error
}

func newAWSChunkReader(r io.Reader) *awsChunkReader {
	return &awsChunkReader{in: bufio.NewReader(r), table: crc32.IEEETable}
}

func (r *awsChunkReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.done {
		return 0, io.EOF
	}
	if r.left == 0 {
		line, err := r.in.ReadString('\n')
		if err != nil {
			return 0, err
		}
		size, err := strconv.ParseInt(strings.TrimSpace(strings.Split(strings.TrimRight(line, "\r\n"), ";")[0]), 16, 64)
		if err != nil {
			return 0, err
		}
		if size == 0 {
			r.err = r.finishTrailer()
			r.done = true
			if r.err != nil {
				return 0, r.err
			}
			return 0, io.EOF
		}
		r.left = size
	}
	n, err := r.in.Read(p[:min(len(p), int(r.left))])
	if n > 0 {
		r.crc = crc32.Update(r.crc, r.table, p[:n])
		r.left -= int64(n)
	}
	if r.left == 0 && err == nil {
		_, err = r.in.ReadString('\n')
	}
	return n, err
}

func (r *awsChunkReader) finishTrailer() error {
	for {
		line, err := r.in.ReadString('\n')
		if err != nil && line == "" {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			return nil
		}
		name, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "x-amz-checksum-crc32") {
			if !crc32Matches(r.crc, strings.TrimSpace(value)) {
				return io.ErrUnexpectedEOF
			}
		}
		if err != nil {
			return err
		}
	}
}

func decodeS3Body(r *http.Request) (io.Reader, error) {
	var body io.Reader = r.Body
	hash := r.Header.Get("X-Amz-Content-Sha256")
	if strings.Contains(hash, "STREAMING-UNSIGNED-PAYLOAD-TRAILER") || strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
		body = newAWSChunkReader(r.Body)
	}
	if crc := r.Header.Get("X-Amz-Checksum-Crc32"); crc != "" {
		body = &crc32Reader{r: body, want: crc, table: crc32.IEEETable}
	}
	return body, nil
}

type crc32Reader struct {
	r     io.Reader
	sum   uint32
	want  string
	table *crc32.Table
	saw   bool
}

func (c *crc32Reader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.sum = crc32.Update(c.sum, c.table, p[:n])
		c.saw = true
	}
	if err == io.EOF && !crc32Matches(c.sum, c.want) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func crc32Matches(sum uint32, encoded string) bool {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 4 {
		return false
	}
	var got [4]byte
	binary.BigEndian.PutUint32(got[:], sum)
	return string(raw) == string(got[:])
}
