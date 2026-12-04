// Package cigit is the git side of a tool that reviews a merge request in its
// pipeline: which commit to compare with, a checkout of it, the files the
// change touches. The base comes from GitLab's predefined CI variables.
package cigit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Base picks the base commit and says what it is; explicit (a --base flag)
// wins. A merged-results pipeline checks out the merge into the target, so
// the base is the target head; a plain MR pipeline checks out the MR head, so
// the base is the merge base: the target head would credit the MR with
// whatever the target did since. Outside an MR pipeline both are "".
func Base(explicit string) (sha, what string) {
	switch {
	case explicit != "":
		return explicit, "base"
	case os.Getenv("CI_MERGE_REQUEST_EVENT_TYPE") == "merged_result" && os.Getenv("CI_MERGE_REQUEST_TARGET_BRANCH_SHA") != "":
		return os.Getenv("CI_MERGE_REQUEST_TARGET_BRANCH_SHA"), "target " + os.Getenv("CI_MERGE_REQUEST_TARGET_BRANCH_NAME")
	case os.Getenv("CI_MERGE_REQUEST_DIFF_BASE_SHA") != "":
		return os.Getenv("CI_MERGE_REQUEST_DIFF_BASE_SHA"), "merge base with " + os.Getenv("CI_MERGE_REQUEST_TARGET_BRANCH_NAME")
	}
	return "", ""
}

// AfterWhat says what the job's checkout is: the merged result, or the
// checkout of the MR head.
func AfterWhat() string {
	if os.Getenv("CI_MERGE_REQUEST_EVENT_TYPE") == "merged_result" {
		return "merged result"
	}
	return "checkout"
}

// BaseWorktree checks commit sha out next to repo, outside it: inside, it
// would show up in the reviewed tree as untracked files. A shallow clone may
// lack the commit, so it is fetched once if missing. prog names the
// temporary directory. cleanup removes the worktree; call it on every path.
func BaseWorktree(prog, repo, sha string) (dir string, cleanup func(), err error) {
	git := func(args ...string) error {
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if git("cat-file", "-e", sha+"^{commit}") != nil {
		if err := git("fetch", "--quiet", "origin", sha); err != nil {
			return "", nil, err
		}
	}
	parent, err := os.MkdirTemp("", prog+"-ci-")
	if err != nil {
		return "", nil, err
	}
	dir = filepath.Join(parent, "base")
	cleanup = func() {
		_ = git("worktree", "remove", "--force", dir)
		_ = os.RemoveAll(parent)
	}
	if err := git("worktree", "add", "--quiet", "--detach", dir, sha); err != nil {
		cleanup()
		return "", nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

// ChangedFiles are the paths that differ between base and HEAD of repo, a
// rename as its two paths.
func ChangedFiles(repo, base string) ([]string, error) {
	out, err := exec.Command("git", "-C", repo, "diff", "--name-only", "--no-renames", "-z", base, "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only %s HEAD: %w", Short(base), err)
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// HeadSHA is the commit checked out in repo, or "" when git cannot tell.
func HeadSHA(repo string) string {
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Short is a commit SHA cut to 8 characters, for logs and notes.
func Short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
