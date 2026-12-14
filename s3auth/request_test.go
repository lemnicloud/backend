package s3auth

import (
	"net/http"
	"testing"
)

func TestObjectRangesAndCopySource(t *testing.T) {
	for header, want := range map[string]struct {
		offset, length, suffix int64
		ranged, invalid        bool
	}{
		"bytes=0-1":     {offset: 0, length: 2, ranged: true},
		"bytes=5-":      {offset: 5, ranged: true},
		"bytes=-3":      {suffix: 3, ranged: true},
		"bytes=3-1":     {invalid: true},
		"bytes=0-1,4-5": {},
		"items=0-1":     {invalid: true},
		"":              {},
	} {
		request, _ := http.NewRequest("GET", "http://tenant.s3.example.com/files/key", nil)
		request.Header.Set("Range", header)
		plan, err := Parse(request, "s3.example.com", nil)
		if (err != nil) != want.invalid {
			t.Fatalf("range %q error=%v", header, err)
		}
		if err == nil && (plan.File.Offset != want.offset || plan.File.Length != want.length || plan.Suffix != want.suffix || plan.Range != want.ranged) {
			t.Fatalf("range %q parsed incorrectly", header)
		}
	}
	request, _ := http.NewRequest("PUT", "http://tenant.s3.example.com/destination/key", nil)
	request.Header.Set("X-Amz-Copy-Source", "/files/dir%20a/%C3%A9.txt?versionId=1")
	plan, err := Parse(request, "s3.example.com", nil)
	if err != nil || plan.SourceBucket != "files" || plan.SourceKey != "dir a/é.txt" {
		t.Fatal("encoded copy source parsed incorrectly", err)
	}
}

func TestAnonymousReadsIgnoreQueryParameters(t *testing.T) {
	for _, test := range []struct {
		name, method, rawURL string
		public, want         bool
	}{
		{"path style", "GET", "http://tenant.s3.example.com/files/key?v=1", true, true},
		{"virtual style", "HEAD", "http://files.tenant.s3.example.com/key?utm_source=x", true, true},
		{"bucket root", "GET", "http://tenant.s3.example.com/files?v=1", true, false},
		{"listing", "GET", "http://tenant.s3.example.com/files?list-type=2", true, false},
		{"private", "GET", "http://tenant.s3.example.com/files/key?v=1", false, false},
		{"write", "PUT", "http://tenant.s3.example.com/files/key?v=1", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(test.method, test.rawURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Parse(request, "s3.example.com", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := Anonymous(request, plan, test.public); got != test.want {
				t.Fatalf("Anonymous() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestListingLimits(t *testing.T) {
	for _, tc := range []struct {
		path    string
		limit   int
		invalid bool
	}{
		{"files?max-keys=0", 0, false}, {"files?max-keys=2000", 1000, false}, {"files?max-keys=-1", 0, true},
		{"files?uploads&max-uploads=10", 10, false}, {"files/key?uploadId=x&max-parts=0", 0, false},
		{"files/key?uploadId=x&part-number-marker=bad", 0, true}, {"files?uploads&max-uploads=abc", 0, true},
	} {
		r, _ := http.NewRequest("GET", "http://tenant.s3.example.com/"+tc.path, nil)
		p, err := Parse(r, "s3.example.com", nil)
		if (err != nil) != tc.invalid || err == nil && (p.File.MaxKeys != tc.limit || p.File.EmptyPage != (tc.limit == 0)) {
			t.Errorf("%s: limit %d, empty %v, err %v", tc.path, p.File.MaxKeys, p.File.EmptyPage, err)
		}
	}
}
