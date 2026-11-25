package s3auth

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func signS3(r *http.Request, access, secret string, now time.Time) {
	r.Header.Set("X-Amz-Date", now.UTC().Format("20060102T150405Z"))
	if r.Header.Get("X-Amz-Content-Sha256") == "" {
		r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	}
	s := sigV4{
		accessKey: access, region: "us-east-1", signedAt: r.Header.Get("X-Amz-Date"),
		payloadHash: r.Header.Get("X-Amz-Content-Sha256"), signedHeaders: []string{"host", "x-amz-content-sha256", "x-amz-date"},
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+s.signedAt[:8]+"/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+s3Signature(s, r, secret))
}

func signPresign(r *http.Request, access, secret string, now time.Time, expires int) {
	date := now.UTC().Format("20060102T150405Z")
	q := r.URL.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", access+"/"+date[:8]+"/us-east-1/s3/aws4_request")
	q.Set("X-Amz-Date", date)
	q.Set("X-Amz-Expires", strconv.Itoa(expires))
	q.Set("X-Amz-SignedHeaders", "host")
	r.URL.RawQuery = q.Encode()
	s := sigV4{
		accessKey: access, region: "us-east-1", signedAt: date, payloadHash: "UNSIGNED-PAYLOAD",
		signedHeaders: []string{"host"}, presigned: true, expires: time.Duration(expires) * time.Second,
	}
	q.Set("X-Amz-Signature", s3Signature(s, r, secret))
	r.URL.RawQuery = q.Encode()
}

func s3Signature(s sigV4, r *http.Request, secret string) string {
	scope := s.signedAt[:8] + "/" + s.region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(s.canonical(r)))
	stringToSign := "AWS4-HMAC-SHA256\n" + s.signedAt + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+secret), s.signedAt[:8])
	key = hmacSHA256(key, s.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	return hex.EncodeToString(hmacSHA256(key, stringToSign))
}

// The canonical URI must encode every byte outside A-Z a-z 0-9 - _ . ~, as AWS SDKs do,
// whatever the client left unescaped on the wire.
func TestCanonicalPath(t *testing.T) {
	for raw, want := range map[string]string{
		"":                               "/",
		"/":                              "/",
		"/files/a.txt":                   "/files/a.txt",
		"/files/a b":                     "/files/a%20b",
		"/files/2026-11-07T10:00:00.log": "/files/2026-11-07T10%3A00%3A00.log",
		"/files/a+b=c@d,e;f$g&h!i":       "/files/a%2Bb%3Dc%40d%2Ce%3Bf%24g%26h%21i",
		"/files/a%3Ab":                   "/files/a%3Ab",
		"/files/a%2Fb/c":                 "/files/a%2Fb/c",
		"/files/~x_y-z":                  "/files/~x_y-z",
		"/files/%E2%9C%93":               "/files/%E2%9C%93",
	} {
		r, err := http.NewRequest("GET", "http://h"+raw, nil)
		if err != nil {
			t.Fatal(raw, err)
		}
		if got := canonicalPath(r.URL.EscapedPath()); got != want {
			t.Errorf("canonicalPath(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestVerifySignedAndPresignedRequests(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, presigned := range []bool{false, true} {
		request, _ := http.NewRequest("GET", "http://files.tenant.s3.example.com/a%20b?prefix=a%2Fb", nil)
		if presigned {
			signPresign(request, "access", "secret", now, 60)
		} else {
			signS3(request, "access", "secret", now)
		}
		if !Verify(request, "secret", now) {
			t.Fatal("valid signature refused", presigned)
		}
		if Verify(request, "other-secret", now) || Verify(request, "secret", now.Add(24*time.Hour)) {
			t.Fatal("bad key or expiry accepted")
		}
		id, supplied, parsed := AccessKey(request)
		if id != "access" || !supplied || !parsed {
			t.Fatal("credential extraction failed")
		}
		request.Host = "other.tenant.s3.example.com"
		if Verify(request, "secret", now) {
			t.Fatal("authority substitution accepted")
		}
	}
	request, _ := http.NewRequest("GET", "http://tenant.s3.example.com/files/key", nil)
	if _, supplied, _ := AccessKey(request); supplied {
		t.Fatal("anonymous request reported credentials")
	}
	request.Header.Set("Authorization", "broken")
	if _, supplied, parsed := AccessKey(request); !supplied || parsed {
		t.Fatal("malformed credentials treated as anonymous")
	}
}

// Unsigned x-amz-* headers, an unsigned host, and copy headers on a presigned URL
// are refused, so a presigned PUT can't be turned into a copy.
func TestVerifyRequiresSignedHeaders(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	put, _ := http.NewRequest("PUT", "http://public.tenant.s3.example.com/upload.txt", nil)
	signPresign(put, "access", "secret", now, 60)
	if !Verify(put, "secret", now) {
		t.Fatal("valid presigned PUT refused")
	}
	put.Header.Set("X-Amz-Copy-Source", "/private/db.sql")
	if Verify(put, "secret", now) {
		t.Fatal("unsigned copy source accepted on a presigned PUT")
	}

	signed, _ := http.NewRequest("GET", "http://files.tenant.s3.example.com/key", nil)
	signS3(signed, "access", "secret", now)
	signed.Header.Set("X-Amz-Meta-Extra", "1")
	if Verify(signed, "secret", now) {
		t.Fatal("unsigned x-amz header accepted")
	}

	noHost, _ := http.NewRequest("GET", "http://files.tenant.s3.example.com/key", nil)
	date := now.Format("20060102T150405Z")
	noHost.Header.Set("X-Amz-Date", date)
	noHost.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	s := sigV4{accessKey: "access", region: "us-east-1", signedAt: date, payloadHash: "UNSIGNED-PAYLOAD",
		signedHeaders: []string{"x-amz-content-sha256", "x-amz-date"}}
	noHost.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=access/"+date[:8]+"/us-east-1/s3/aws4_request, SignedHeaders=x-amz-content-sha256;x-amz-date, Signature="+s3Signature(s, noHost, "secret"))
	if Verify(noHost, "secret", now) {
		t.Fatal("request without a signed host accepted")
	}
}
