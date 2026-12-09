package gitlabtest_test

import (
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/gecube/glkit/gitlabtest"
	"github.com/gecube/glkit/mrci"
)

// A linter's report, run against the fake as in a merge request pipeline. In
// a test, gl := gitlabtest.New(t) stops the fake when the test ends, and
// gl.SetCIEnv(t, project, iid) sets the CI variables for the test alone.
func Example() {
	gl := gitlabtest.NewServer()
	defer gl.Close()
	bot := gl.AddUser("lint-bot")
	gl.AddUser("alice")
	gl.AddProject("group/app")
	iid := gl.AddMergeRequest("group/app", gitlabtest.NewMergeRequest{Author: "alice", SHA: "c0ffee"})

	for k, v := range gl.CIEnv("group/app", iid) {
		os.Setenv(k, v)
	}
	os.Setenv("MY_LINT_TOKEN", bot.Token)
	c, err := mrci.FromEnv("my-lint", "MY_LINT_TOKEN")
	if err != nil {
		panic(err)
	}
	c.Sleep = func(time.Duration) {} // retry without the pauses

	// GitLab approves, the answer is lost on the way.
	gl.AddFault(gitlabtest.Fault{Method: "POST", Path: "/approve", LoseAnswer: true})
	a, err := c.SetApprovalOutcome(true, mrci.Head())
	fmt.Println(a.Outcome, err, gl.ApprovedBy("group/app", iid))

	key := mrci.MarkerKey(regexp.MustCompile(`<!-- my-lint key=(\w+) -->$`))
	_ = c.KeepNote("all good\n<!-- my-lint key=ok -->", key)
	_ = c.SetLabel("my-lint::passed", []string{"my-lint::passed", "my-lint::blocked"})
	notes := gl.Notes("group/app", iid)
	fmt.Println(notes[len(notes)-1].Body)
	fmt.Println(gl.Labels("group/app", iid))
	// Output:
	// already <nil> [lint-bot]
	// all good
	// <!-- my-lint key=ok -->
	// [my-lint::passed]
}
