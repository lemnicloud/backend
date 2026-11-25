package s3auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type sigV4 struct {
	accessKey, region, signedAt, payloadHash, signature string
	signedHeaders                                       []string
	expires                                             time.Duration
	presigned                                           bool
}

func parseSigV4(r *http.Request) (sigV4, bool) {
	if q := r.URL.Query().Get("X-Amz-Algorithm"); q == "AWS4-HMAC-SHA256" {
		cred := strings.Split(r.URL.Query().Get("X-Amz-Credential"), "/")
		if len(cred) != 5 || cred[2] == "" || cred[3] != "s3" || cred[4] != "aws4_request" {
			return sigV4{}, false
		}
		exp, _ := strconv.Atoi(r.URL.Query().Get("X-Amz-Expires"))
		return sigV4{
			accessKey: cred[0], region: cred[2], signedAt: r.URL.Query().Get("X-Amz-Date"),
			payloadHash: "UNSIGNED-PAYLOAD", signature: r.URL.Query().Get("X-Amz-Signature"),
			signedHeaders: strings.Split(r.URL.Query().Get("X-Amz-SignedHeaders"), ";"),
			expires:       time.Duration(exp) * time.Second, presigned: true,
		}, true
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return sigV4{}, false
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ", ") {
		k, v, ok := strings.Cut(part, "=")
		if ok {
			fields[k] = v
		}
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[3] != "s3" || cred[4] != "aws4_request" {
		return sigV4{}, false
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload == "" {
		payload = "UNSIGNED-PAYLOAD"
	}
	return sigV4{
		accessKey: cred[0], region: cred[2], signedAt: r.Header.Get("X-Amz-Date"),
		payloadHash: payload, signature: fields["Signature"],
		signedHeaders: strings.Split(fields["SignedHeaders"], ";"),
	}, true
}

func (s sigV4) valid(r *http.Request, secret string, now time.Time) bool {
	if s.accessKey == "" || s.signature == "" || secret == "" || len(s.signedAt) < 8 {
		return false
	}
	stamp, err := time.Parse("20060102T150405Z", s.signedAt)
	if err != nil {
		return false
	}
	if s.presigned {
		if s.expires <= 0 || s.expires > 7*24*time.Hour {
			return false
		}
		if now.Before(stamp.Add(-15*time.Minute)) || now.After(stamp.Add(s.expires)) {
			return false
		}
	} else if now.Sub(stamp) > 15*time.Minute || stamp.Sub(now) > 15*time.Minute {
		return false
	}
	if !s.coversHeaders(r) {
		return false
	}
	canon := s.canonical(r)
	scope := s.signedAt[:8] + "/" + s.region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canon))
	stringToSign := "AWS4-HMAC-SHA256\n" + s.signedAt + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+secret), s.signedAt[:8])
	key = hmacSHA256(key, s.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	return hmac.Equal([]byte(hex.EncodeToString(hmacSHA256(key, stringToSign))), []byte(s.signature))
}

// coversHeaders requires host and every x-amz-* header to be signed, as AWS does
// (HeadersNotSigned). Otherwise a holder of a presigned URL could add headers such
// as X-Amz-Copy-Source, or replay it against another bucket's host. A presigned
// URL can never copy.
func (s sigV4) coversHeaders(r *http.Request) bool {
	signed := make(map[string]bool, len(s.signedHeaders))
	for _, name := range s.signedHeaders {
		signed[strings.TrimSpace(strings.ToLower(name))] = true
	}
	if !signed["host"] {
		return false
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		if strings.HasPrefix(name, "x-amz-") && !signed[name] {
			return false
		}
	}
	if s.presigned && (r.Header.Get("X-Amz-Copy-Source") != "" || r.Header.Get("X-Amz-Copy-Source-Range") != "") {
		return false
	}
	return true
}

func (s sigV4) canonical(r *http.Request) string {
	headers := make([]string, 0, len(s.signedHeaders))
	var b strings.Builder
	for _, name := range s.signedHeaders {
		name = strings.TrimSpace(strings.ToLower(name))
		if name == "" {
			continue
		}
		headers = append(headers, name)
		value := strings.Join(strings.Fields(headerValue(r, name)), " ")
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(value)
		b.WriteByte('\n')
	}
	query := r.URL.Query()
	if s.presigned {
		query.Del("X-Amz-Signature")
	}
	return r.Method + "\n" + canonicalPath(r.URL.EscapedPath()) + "\n" + canonicalQuery(query) + "\n" + b.String() + "\n" + strings.Join(headers, ";") + "\n" + s.payloadHash
}

func headerValue(r *http.Request, name string) string {
	if name == "host" {
		if r.Host != "" {
			return r.Host
		}
	}
	return r.Header.Get(name)
}

// canonicalPath takes the escaped request path and encodes each segment the way SigV4 does:
// every byte except A-Z, a-z, 0-9, '-', '_', '.' and '~'. Segments are split before decoding,
// so an encoded slash (%2F) stays inside its segment.
func canonicalPath(escaped string) string {
	if escaped == "" {
		escaped = "/"
	}
	parts := strings.Split(escaped, "/")
	for i, part := range parts {
		if decoded, err := url.PathUnescape(part); err == nil {
			part = decoded
		}
		parts[i] = awsEscape(part)
	}
	return strings.Join(parts, "/")
}

func canonicalQuery(v url.Values) string {
	type pair struct{ k, val string }
	var pairs []pair
	for key, values := range v {
		ek := awsEscape(key)
		for _, value := range values {
			pairs = append(pairs, pair{ek, awsEscape(value)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k == pairs[j].k {
			return pairs[i].val < pairs[j].val
		}
		return pairs[i].k < pairs[j].k
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.k + "=" + p.val
	}
	return strings.Join(out, "&")
}

func awsEscape(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

// Verify authenticates original request metadata without retaining the secret.
func Verify(r *http.Request, secret string, now time.Time) bool {
	s, ok := parseSigV4(r)
	return ok && s.valid(r, secret, now)
}

// AccessKey returns the presented key and distinguishes absent from malformed auth.
func AccessKey(r *http.Request) (string, bool, bool) {
	s, ok := parseSigV4(r)
	supplied := r.Header.Get("Authorization") != "" || r.URL.Query().Has("X-Amz-Algorithm") || r.URL.Query().Has("X-Amz-Signature") || r.URL.Query().Has("X-Amz-Credential")
	return s.accessKey, supplied, ok
}
