# glkit

Small Go packages for tools and bots that work with GitLab merge requests.
Standard library only.

## Packages

| Package | What it does |
|---|---|
| [`mrci`](mrci) | Writes a CI tool's verdict to the merge request its pipeline runs for: one note kept up to date, one scoped label, the bot's approval for the checked head. Retries 429/5xx with `Retry-After`, never puts the token into errors. |

## Install

```sh
go get github.com/gecube/glkit@latest
```

## Example

```go
c, err := mrci.FromEnv("my-lint", "MY_LINT_APPROVER_TOKEN")
if err != nil {
	log.Printf("my-lint: MR note skipped: %v", err) // not an MR pipeline, or no token
	return
}

// The bot's approval for the commit the author pushed, or none.
if _, err := c.SetApproval(passed, mrci.Head()); err != nil {
	log.Printf("my-lint: approval: %v", err)
}

// One note per tool: the same key edits it in place, a new key posts a new
// note at the bottom and deletes the old ones.
marker := regexp.MustCompile(`<!-- my-lint key=([0-9a-f]{16}) -->$`)
key := func(body string) (string, bool) {
	m := marker.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return m[1], true
}
labels := []string{"my-lint::passed", "my-lint::blocked", "my-lint::error"}
err = errors.Join(
	c.KeepNote(body, key),
	c.SetLabel("my-lint::passed", labels),
)
```

`FromEnv` reads GitLab's predefined CI variables (`CI_API_V4_URL`,
`CI_PROJECT_ID`, `CI_MERGE_REQUEST_IID`) and the token from the variable you
name. The token's user must be able to approve and to write notes.

## License

[Apache-2.0](LICENSE)
