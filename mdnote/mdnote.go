// Package mdnote writes the pieces of a GitLab merge request note that every
// reviewing tool needs: markdown table rows and links to a file at a commit.
// What goes into a cell is the caller's to escape.
package mdnote

import (
	"net/url"
	"strconv"
	"strings"
)

// TableHead writes a table's header row and its separator.
func TableHead(b *strings.Builder, cols ...string) {
	TableRow(b, cols...)
	sep := make([]string, len(cols))
	for i := range sep {
		sep[i] = "---"
	}
	TableRow(b, sep...)
}

// TableRow writes one table row: | a | b |.
func TableRow(b *strings.Builder, cells ...string) {
	b.WriteString("|")
	for _, c := range cells {
		b.WriteString(" " + c + " |")
	}
	b.WriteString("\n")
}

// BlobURL links to file at commit sha in the project at projectURL
// (CI_PROJECT_URL), at line when line > 0. It is "" when there is nothing
// safe to link: no sha, or a project URL that is not https.
func BlobURL(projectURL, sha, file string, line int) string {
	if !strings.HasPrefix(projectURL, "https://") || sha == "" || file == "" {
		return ""
	}
	segs := strings.Split(file, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	href := strings.TrimRight(projectURL, "/") + "/-/blob/" + url.PathEscape(sha) + "/" + strings.Join(segs, "/")
	if line > 0 {
		href += "#L" + strconv.Itoa(line)
	}
	return href
}
