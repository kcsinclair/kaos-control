// SPDX-License-Identifier: AGPL-3.0-or-later

package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func initDoDTestRepo(t *testing.T) (string, *Repo) {
	t.Helper()
	dir := t.TempDir()
	r, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	repo := &Repo{r: r, root: dir}
	return dir, repo
}

func commitFileAt(t *testing.T, dir string, repo *Repo, relPath, content, msg string, when time.Time) string {
	t.Helper()
	abs := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	wt, err := repo.r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(relPath); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "Test", Email: "test@example.com", When: when}
	hash, err := wt.Commit(msg, &gogit.CommitOptions{Author: sig, Committer: sig})
	if err != nil {
		t.Fatal(err)
	}
	return hash.String()
}

func TestHeadSHAAndCommitsSinceFull(t *testing.T) {
	dir, repo := initDoDTestRepo(t)
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)

	sha1 := commitFileAt(t, dir, repo, "a.txt", "1", "initial commit", base)
	sha2 := commitFileAt(t, dir, repo, "b.txt", "2", "feat: implement\n\nCovers BE-1 and BE-2 in body.", base.Add(2*time.Minute))
	sha3 := commitFileAt(t, dir, repo, "c.txt", "3", "feat: [BE-3] finish", base.Add(4*time.Minute))

	head, err := repo.HeadSHA()
	if err != nil {
		t.Fatalf("HeadSHA: %v", err)
	}
	if head != sha3 {
		t.Fatalf("HeadSHA = %s, want %s", head, sha3)
	}

	commits, err := repo.CommitsSinceFull(base.Add(2 * time.Minute))
	if err != nil {
		t.Fatalf("CommitsSinceFull: %v", err)
	}
	if len(commits) != 2 {
		t.Fatalf("got %d commits, want 2 (excluded %s)", len(commits), sha1)
	}
	if commits[0].SHA != sha3 || commits[1].SHA != sha2 {
		t.Fatalf("unexpected commit order/SHAs: %+v", commits)
	}
	if !strings.Contains(commits[1].Message, "Covers BE-1 and BE-2 in body.") {
		t.Fatalf("expected full multiline commit message, got %q", commits[1].Message)
	}
}

func TestFirstInDevelopmentTime(t *testing.T) {
	dir, repo := initDoDTestRepo(t)
	base := time.Now().Add(-1 * time.Hour).Truncate(time.Second)

	rel := "lifecycle/backend-plans/demo-3-be.md"
	commitFileAt(t, dir, repo, rel, "draft", "create plan", base)
	inDevTime := base.Add(15 * time.Minute)
	commitFileAt(t, dir, repo, rel, "in-dev", "status(demo): approved → in-development [run:abc]", inDevTime)
	commitFileAt(t, dir, repo, rel, "in-dev-2", "status(demo): approved -> in-development [run:def]", base.Add(30*time.Minute))

	got, err := repo.FirstInDevelopmentTime(rel)
	if err != nil {
		t.Fatalf("FirstInDevelopmentTime: %v", err)
	}
	if !got.Equal(inDevTime) {
		t.Fatalf("FirstInDevelopmentTime = %v, want %v", got, inDevTime)
	}

	// Fallback when no transition commit exists.
	rel2 := "lifecycle/backend-plans/other-3-be.md"
	t2 := base.Add(5 * time.Minute)
	commitFileAt(t, dir, repo, rel2, "draft", "initial add", t2)
	got2, err := repo.FirstInDevelopmentTime(rel2)
	if err != nil {
		t.Fatalf("FirstInDevelopmentTime fallback: %v", err)
	}
	if !got2.Equal(t2) {
		t.Fatalf("fallback = %v, want %v", got2, t2)
	}
}

func TestCommitsSinceFullPerformance200Commits(t *testing.T) {
	dir, repo := initDoDTestRepo(t)
	base := time.Now().Add(-200 * time.Minute).Truncate(time.Second)
	for i := 0; i < 200; i++ {
		commitFileAt(t, dir, repo, "log.txt", fmt.Sprintf("%d", i), fmt.Sprintf("feat: milestone BE-%d", i+1), base.Add(time.Duration(i)*time.Minute))
	}

	start := time.Now()
	commits, err := repo.CommitsSinceFull(base)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("CommitsSinceFull: %v", err)
	}
	if len(commits) != 200 {
		t.Fatalf("got %d commits, want 200", len(commits))
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("CommitsSinceFull took %v, expected < 500ms (NFR-1)", elapsed)
	}
}
