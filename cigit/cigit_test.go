package cigit

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var gitEnv = []string{
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.org",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.org",
	"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), gitEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// gitRepo makes a repository with one commit per step: files written ("" to
// delete) before the commit. It returns the commit SHAs.
func gitRepo(t *testing.T, steps ...map[string]string) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	var shas []string
	for i, files := range steps {
		for p, body := range files {
			full := filepath.Join(dir, filepath.FromSlash(p))
			if body == "" {
				if err := os.Remove(full); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "--allow-empty", "-m", "step "+string(rune('a'+i)))
		shas = append(shas, git(t, dir, "rev-parse", "HEAD"))
	}
	return dir, shas
}

func TestBase(t *testing.T) {
	t.Setenv("CI_MERGE_REQUEST_EVENT_TYPE", "")
	t.Setenv("CI_MERGE_REQUEST_DIFF_BASE_SHA", "")
	t.Setenv("CI_MERGE_REQUEST_TARGET_BRANCH_SHA", "")
	t.Setenv("CI_MERGE_REQUEST_TARGET_BRANCH_NAME", "main")
	if sha, what := Base(""); sha != "" || what != "" {
		t.Errorf("not an MR pipeline: %q %q", sha, what)
	}
	t.Setenv("CI_MERGE_REQUEST_DIFF_BASE_SHA", "abc")
	if sha, what := Base(""); sha != "abc" || what != "merge base with main" {
		t.Errorf("plain MR pipeline: %q %q", sha, what)
	}
	if AfterWhat() != "checkout" {
		t.Errorf("after %q", AfterWhat())
	}
	t.Setenv("CI_MERGE_REQUEST_EVENT_TYPE", "merged_result")
	if sha, _ := Base(""); sha != "abc" {
		t.Errorf("merged results without the target SHA falls back to the merge base: %q", sha)
	}
	t.Setenv("CI_MERGE_REQUEST_TARGET_BRANCH_SHA", "def")
	if sha, what := Base(""); sha != "def" || what != "target main" {
		t.Errorf("merged results pipeline: %q %q", sha, what)
	}
	if AfterWhat() != "merged result" {
		t.Errorf("after %q", AfterWhat())
	}
	if sha, what := Base("explicit"); sha != "explicit" || what != "base" {
		t.Errorf("--base wins, got %q %q", sha, what)
	}
}

func TestBaseWorktree(t *testing.T) {
	repo, shas := gitRepo(t, map[string]string{"a.txt": "one"}, map[string]string{"a.txt": "two"})
	dir, cleanup, err := BaseWorktree("tool", repo, shas[0])
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(b) != "one" {
		t.Fatalf("base content %q %v", b, err)
	}
	if strings.HasPrefix(dir, repo) || !strings.Contains(filepath.Base(filepath.Dir(dir)), "tool-ci-") {
		t.Errorf("worktree at %s", dir)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("worktree left at %s: %v", dir, err)
	}
	if list := git(t, repo, "worktree", "list"); strings.Count(list, "\n") != 0 {
		t.Errorf("worktrees left behind:\n%s", list)
	}
}

// A shallow clone fetches the base it lacks.
func TestBaseWorktreeFetchesIntoAShallowClone(t *testing.T) {
	origin, shas := gitRepo(t, map[string]string{"a.txt": "one"}, map[string]string{"a.txt": "two"})
	git(t, origin, "config", "uploadpack.allowReachableSHA1InWant", "true")
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, origin, "clone", "-q", "--depth", "1", "file://"+origin, clone)
	dir, cleanup, err := BaseWorktree("tool", clone, shas[0])
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if b, err := os.ReadFile(filepath.Join(dir, "a.txt")); err != nil || string(b) != "one" {
		t.Fatalf("base content %q %v", b, err)
	}
}

func TestBaseWorktreeOfAnUnknownCommit(t *testing.T) {
	repo, _ := gitRepo(t, map[string]string{"a.txt": "one"})
	if _, _, err := BaseWorktree("tool", repo, strings.Repeat("0", 40)); err == nil || !strings.Contains(err.Error(), "git fetch") {
		t.Errorf("error %v", err)
	}
}

func TestChangedFilesAndHead(t *testing.T) {
	repo, shas := gitRepo(t,
		map[string]string{"keep.txt": "k", "gone.txt": "g", "old name.txt": "same"},
		map[string]string{"gone.txt": "", "new\nline.txt": "n", "keep.txt": "k2"})
	git(t, repo, "mv", "old name.txt", "renamed.txt")
	git(t, repo, "commit", "-q", "-m", "rename")
	got, err := ChangedFiles(repo, shas[0])
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"gone.txt", "keep.txt", "new\nline.txt", "old name.txt", "renamed.txt"}; !slices.Equal(got, want) {
		t.Errorf("changed %q, want %q", got, want)
	}
	if HeadSHA(repo) != git(t, repo, "rev-parse", "HEAD") {
		t.Errorf("head %q", HeadSHA(repo))
	}
	if HeadSHA(t.TempDir()) != "" {
		t.Error("not a repository: want no head")
	}
	if _, err := ChangedFiles(repo, "nope"); err == nil || !strings.Contains(err.Error(), "git diff --name-only nope HEAD") {
		t.Errorf("unknown base: %v", err)
	}
}

func TestShort(t *testing.T) {
	if Short("0123456789abcdef") != "01234567" || Short("abc") != "abc" {
		t.Errorf("%q %q", Short("0123456789abcdef"), Short("abc"))
	}
}
