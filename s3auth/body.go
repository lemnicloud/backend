package s3auth

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// awsChunkReader decodes an aws-chunked body with an unsigned trailer.
// Signed chunk streaming is refused before this reader is constructed.
type awsChunkReader struct {
	in        *bufio.Reader
	left      int64
	done      bool
	crc       uint32
	table     *crc32.Table
	err       error
	expectCRC bool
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
		line, err := readChunkLine(r.in)
		if err != nil {
			return 0, err
		}
		size, err := strconv.ParseInt(strings.TrimSpace(strings.Split(strings.TrimRight(line, "\r\n"), ";")[0]), 16, 64)
		if err != nil || size < 0 {
			return 0, io.ErrUnexpectedEOF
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
		var line string
		line, err = readChunkLine(r.in)
		if err == nil && line != "\r\n" {
			err = io.ErrUnexpectedEOF
		}
	}
	return n, err
}

func (r *awsChunkReader) finishTrailer() error {
	seenCRC := false
	for {
		line, err := readChunkLine(r.in)
		if err != nil && line == "" {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if r.expectCRC && !seenCRC {
				return ErrChecksum
			}
			return nil
		}
		name, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "x-amz-checksum-crc32") {
			seenCRC = true
			if !crc32Matches(r.crc, strings.TrimSpace(value)) {
				return ErrChecksum
			}
		}
		if err != nil {
			return err
		}
	}
}

func decodeS3Body(body io.Reader, header http.Header) io.Reader {
	// A hash of the raw body, so it applies to what the client signed, before any decoding.
	body = checkContentHash(body, header)
	hash := header.Get("X-Amz-Content-Sha256")
	if strings.Contains(hash, "STREAMING-UNSIGNED-PAYLOAD-TRAILER") || strings.Contains(header.Get("Content-Encoding"), "aws-chunked") {
		chunks := newAWSChunkReader(body)
		chunks.expectCRC = strings.EqualFold(strings.TrimSpace(header.Get("X-Amz-Trailer")), "x-amz-checksum-crc32")
		body = chunks
	}
	if crc := header.Get("X-Amz-Checksum-Crc32"); crc != "" {
		body = &crc32Reader{r: body, want: crc, table: crc32.IEEETable}
	}
	return body
}

var ErrContentHash = errors.New("the body does not match the signed content hash")
var ErrChecksum = errors.New("the body does not match the content checksum")

// A chunk header or trailer must fit the fixed bufio buffer.
func readChunkLine(in *bufio.Reader) (string, error) {
	b, err := in.ReadSlice('\n')
	return string(b), err
}

// checkContentHash fails at the end of the body when it doesn't match X-Amz-Content-Sha256.
// The header can also say UNSIGNED-PAYLOAD and the like, which name no hash to check.
func checkContentHash(body io.Reader, header http.Header) io.Reader {
	want := strings.ToLower(header.Get("X-Amz-Content-Sha256"))
	if decoded, err := hex.DecodeString(want); err != nil || len(decoded) != sha256.Size {
		return body
	}
	return &contentHashReader{r: body, hash: sha256.New(), want: want}
}

type contentHashReader struct {
	r    io.Reader
	hash hash.Hash
	want string
}

func (c *contentHashReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.hash.Write(p[:n])
	if err == io.EOF && hex.EncodeToString(c.hash.Sum(nil)) != c.want {
		return n, ErrContentHash
	}
	return n, err
}

type crc32Reader struct {
	r     io.Reader
	sum   uint32
	want  string
	table *crc32.Table
}

func (c *crc32Reader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.sum = crc32.Update(c.sum, c.table, p[:n])
	}
	if err == io.EOF && !crc32Matches(c.sum, c.want) {
		return n, ErrChecksum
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

func DecodeBody(body io.Reader, header http.Header) io.Reader { return decodeS3Body(body, header) }
func CheckBody(body io.Reader, header http.Header) io.Reader  { return checkContentHash(body, header) }
