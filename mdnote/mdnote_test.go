package mdnote

import (
	"strings"
	"testing"
)

func TestTable(t *testing.T) {
	var b strings.Builder
	TableHead(&b, "Code", "Where")
	TableRow(&b, "`X-1`", "")
	if want := "| Code | Where |\n| --- | --- |\n| `X-1` |  |\n"; b.String() != want {
		t.Errorf("table %q, want %q", b.String(), want)
	}
}

func TestBlobURL(t *testing.T) {
	for _, tt := range []struct {
		project, sha, file string
		line               int
		want               string
	}{
		{"https://gitlab.com/g/p", "abc", "a/b.yaml", 7, "https://gitlab.com/g/p/-/blob/abc/a/b.yaml#L7"},
		{"https://gitlab.com/g/p/", "abc", "a/b.yaml", 0, "https://gitlab.com/g/p/-/blob/abc/a/b.yaml"},
		{"https://gitlab.com/g/p", "abc", "dir with space/#1?.yaml", 0, "https://gitlab.com/g/p/-/blob/abc/dir%20with%20space/%231%3F.yaml"},
		{"http://gitlab.com/g/p", "abc", "a.yaml", 0, ""},
		{"javascript:alert(1)//", "abc", "a.yaml", 0, ""},
		{"https://gitlab.com/g/p", "", "a.yaml", 0, ""},
		{"https://gitlab.com/g/p", "abc", "", 0, ""},
	} {
		if got := BlobURL(tt.project, tt.sha, tt.file, tt.line); got != tt.want {
			t.Errorf("BlobURL(%q, %q, %q, %d) = %q, want %q", tt.project, tt.sha, tt.file, tt.line, got, tt.want)
		}
	}
}
