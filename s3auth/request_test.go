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
