package s3auth

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestContentHashVerification(t *testing.T) {
	for hash, valid := range map[string]bool{"2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824": true, "UNSIGNED-PAYLOAD": true, strings.Repeat("0", 64): false} {
		_, err := io.ReadAll(DecodeBody(strings.NewReader("hello"), http.Header{"X-Amz-Content-Sha256": []string{hash}}))
		if valid && err != nil || !valid && !errors.Is(err, ErrContentHash) {
			t.Fatalf("hash verification valid=%v error=%v", valid, err)
		}
	}
}

func TestChunkedBodyRejectsMalformedFraming(t *testing.T) {
	for _, body := range []string{"-1\r\n", strings.Repeat("a", 8192) + "\n", "1\r\nx\r\n0\r\nx-amz-checksum-crc32:wrong\r\n\r\n"} {
		_, err := io.ReadAll(DecodeBody(strings.NewReader(body), http.Header{"Content-Encoding": []string{"aws-chunked"}}))
		if err == nil {
			t.Fatal("malformed or corrupt streaming body accepted")
		}
	}
}

func TestBodyChecksumsAndUnsignedStreamingTrailer(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		for _, valid := range []bool{false, true} {
			checksum := "NhCmhg==" // CRC32 of hello.
			if !valid {
				checksum = "AAAAAA=="
			}
			header := http.Header{}
			body := "hello"
			if chunked {
				header.Set("Content-Encoding", "aws-chunked")
				header.Set("X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER")
				header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
				body = "5\r\nhello\r\n0\r\nx-amz-checksum-crc32:" + checksum + "\r\n\r\n"
			} else {
				header.Set("X-Amz-Checksum-Crc32", checksum)
			}
			decoded, err := io.ReadAll(DecodeBody(strings.NewReader(body), header))
			if valid && (err != nil || string(decoded) != "hello") || !valid && !errors.Is(err, ErrChecksum) {
				t.Fatalf("checksum validation: chunked=%v valid=%v error=%v", chunked, valid, err)
			}
		}
	}
	_, err := io.ReadAll(DecodeBody(strings.NewReader("5\r\nhello\r\n0\r\n\r\n"), http.Header{"Content-Encoding": []string{"aws-chunked"}, "X-Amz-Trailer": []string{"x-amz-checksum-crc32"}}))
	if !errors.Is(err, ErrChecksum) {
		t.Fatal("declared trailer could be omitted", err)
	}
}
