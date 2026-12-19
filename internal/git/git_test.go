// SPDX-License-Identifier: AGPL-3.0-or-later

package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func newTestRepo(t *testing.T) (*Repo, *gogit.Repository, string) {
	t.Helper()
	dir := t.TempDir()
	gr, err := gogit.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("PlainInit: %v", err)
	}
	repo, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return repo, gr, dir
}

func commitAt(t *testing.T, gr *gogit.Repository, dir, name string, when time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	wt, err := gr.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(name); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "Test", Email: "test@example.com", When: when}
	if _, err := wt.Commit("commit "+name, &gogit.CommitOptions{Author: sig}); err != nil {
		t.Fatal(err)
	}
}

// TestCommitsSince_NoCommitsAfterCutoff verifies a clean restart case
// (FR-7.2): when nothing has been committed since a job started, the
// interrupted run produced no partial commit.
func TestCommitsSince_NoCommitsAfterCutoff(t *testing.T) {
	repo, gr, dir := newTestRepo(t)
	base := time.Now().Add(-time.Hour)
	commitAt(t, gr, dir, "a.txt", base)

	cutoff := time.Now() // after the only commit
	commits, err := repo.CommitsSince(cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 0 {
		t.Fatalf("expected no commits since cutoff, got %d", len(commits))
	}
}

// TestCommitsSince_FindsCommitAfterCutoff verifies the partial-commit
// suspicion case (FR-7.1/7.3): a commit authored after a job's start time
// is evidence the run reached its commit step before failing.
func TestCommitsSince_FindsCommitAfterCutoff(t *testing.T) {
	repo, gr, dir := newTestRepo(t)
	cutoff := time.Now()
	commitAt(t, gr, dir, "a.txt", cutoff.Add(time.Minute))

	commits, err := repo.CommitsSince(cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 {
		t.Fatalf("expected 1 commit since cutoff, got %d", len(commits))
	}
	if commits[0].Message != "commit a.txt" {
		t.Errorf("unexpected commit message %q", commits[0].Message)
	}
}

func runGitCLI(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

// TestRepo_RecoversAfterRepackAndGC reproduces the end-of-run "git status
// failed: object not found" defect: a long-lived *Repo caches packfile indexes
// in go-git's filesystem ObjectStorage; when git gc / git repack -ad replaces
// packfiles and prunes loose objects behind the handle's back, subsequent
// ModifiedFiles, AddAndCommit, Status, Log, and CommitsSince calls must
// transparently reopen the repo and succeed.
func TestRepo_RecoversAfterRepackAndGC(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not found in PATH")
	}

	dir := t.TempDir()
	runGitCLI(t, dir, "init")

	// Seed an initial commit and pack it so go-git's ObjectStorage builds an
	// initial pack index when warmed up.
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, dir, "add", "seed.txt")
	runGitCLI(t, dir, "commit", "-m", "initial seed")
	runGitCLI(t, dir, "repack", "-ad")

	// Open the long-lived handle (like project.Open does) and a raw go-git
	// control handle to confirm the test genuinely triggers the stale cache.
	repo, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rawStale, err := gogit.PlainOpen(dir)
	if err != nil {
		t.Fatalf("PlainOpen control: %v", err)
	}

	// Warm up both handles' packfile index caches.
	if _, err := repo.Status(); err != nil {
		t.Fatalf("initial Status: %v", err)
	}
	if wt, err := rawStale.Worktree(); err != nil {
		t.Fatalf("control Worktree: %v", err)
	} else if _, err := wt.Status(); err != nil {
		t.Fatalf("control initial Status: %v", err)
	}

	// Now create a new commit via the git CLI and repack + gc + write a
	// multi-pack-index behind the open handles' backs, deleting the old pack
	// and loose objects.
	beforeCommit := time.Now().Add(-time.Second)
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitCLI(t, dir, "add", "seed.txt", "extra.txt")
	runGitCLI(t, dir, "commit", "-m", "external commit")
	runGitCLI(t, dir, "repack", "-ad")
	runGitCLI(t, dir, "gc", "--prune=now")
	// multi-pack-index is supported on modern git; ignore error on ancient git.
	_ = exec.Command("git", "-C", dir, "multi-pack-index", "write").Run()

	// Modify a tracked file and add a new untracked file (simulating an agent
	// run editing the target artifact and writing a new file).
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("v3-agent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "output.txt"), []byte("agent output\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Confirm the raw go-git handle actually fails after the repack — proving
	// our test exercises the real stale-packfile bug.
	if wt, err := rawStale.Worktree(); err == nil {
		if _, err := wt.Status(); err == nil {
			t.Fatalf("expected raw stale go-git handle to fail after repack, but wt.Status() succeeded")
		}
	}

	// 1. ModifiedFiles must recover and report both changed files.
	files, err := repo.ModifiedFiles(nil)
	if err != nil {
		t.Fatalf("ModifiedFiles after repack failed: %v", err)
	}
	if !slices.Contains(files, "seed.txt") || !slices.Contains(files, "output.txt") {
		t.Fatalf("ModifiedFiles = %v, want seed.txt and output.txt", files)
	}

	// 2. Repack again right before AddAndCommit so AddAndCommit's own retry
	// path is also exercised directly.
	runGitCLI(t, dir, "repack", "-ad")

	sha, err := repo.AddAndCommit([]string{"seed.txt", "output.txt"}, "agent(backend-developer): run test [done]", "Agent", "agent@example.com")
	if err != nil {
		t.Fatalf("AddAndCommit after repack failed: %v", err)
	}
	if sha == "" {
		t.Fatal("AddAndCommit returned empty SHA")
	}

	// 3. Repack again and verify Status, Log, and CommitsSince all recover too.
	runGitCLI(t, dir, "gc", "--prune=now")

	summary, err := repo.Status()
	if err != nil {
		t.Fatalf("Status after repack failed: %v", err)
	}
	if summary.Dirty {
		t.Errorf("expected clean working tree after AddAndCommit, got Dirty=true")
	}
	if summary.HeadMessage != "agent(backend-developer): run test [done]" {
		t.Errorf("HeadMessage = %q, want agent commit message", summary.HeadMessage)
	}

	commits, err := repo.Log("seed.txt", 10)
	if err != nil {
		t.Fatalf("Log after repack failed: %v", err)
	}
	if len(commits) < 3 {
		t.Errorf("expected at least 3 commits in Log(seed.txt), got %d", len(commits))
	}

	recent, err := repo.CommitsSince(beforeCommit)
	if err != nil {
		t.Fatalf("CommitsSince after repack failed: %v", err)
	}
	if len(recent) < 2 {
		t.Errorf("expected at least 2 commits since beforeCommit, got %d", len(recent))
	}
}

func commitWithAuthorAt(t *testing.T, gr *gogit.Repository, dir, name, authorName, authorEmail string, when time.Time) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	wt, err := gr.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.Add(name); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: authorName, Email: authorEmail, When: when}
	if _, err := wt.Commit("commit "+name, &gogit.CommitOptions{Author: sig, Committer: sig}); err != nil {
		t.Fatal(err)
	}
}

func TestCommitsBetween_WindowAndAuthorFilter(t *testing.T) {
	repo, gr, dir := newTestRepo(t)

	// Empty repo returns empty slice, no error.
	empty, err := repo.CommitsBetween(time.Now().Add(-time.Hour), time.Now(), "")
	if err != nil {
		t.Fatalf("CommitsBetween on empty repo: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected 0 commits on empty repo, got %d", len(empty))
	}

	base := time.Now().Truncate(time.Second).Add(-10 * time.Minute)
	commitWithAuthorAt(t, gr, dir, "before.txt", "Agent A", "agent-a@example.com", base.Add(-2*time.Minute))
	commitWithAuthorAt(t, gr, dir, "in1.txt", "Agent A", "Agent-A@Example.com", base.Add(1*time.Minute))
	commitWithAuthorAt(t, gr, dir, "in2.txt", "Agent B", "agent-b@example.com", base.Add(2*time.Minute))
	commitWithAuthorAt(t, gr, dir, "after.txt", "Agent A", "agent-a@example.com", base.Add(5*time.Minute))

	// Unfiltered window [base, base+3m] should match in2 and in1 (newest first).
	got, err := repo.CommitsBetween(base, base.Add(3*time.Minute), "")
	if err != nil {
		t.Fatalf("CommitsBetween: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 commits in window, got %d: %+v", len(got), got)
	}
	if got[0].Message != "commit in2.txt" || got[1].Message != "commit in1.txt" {
		t.Errorf("unexpected commits: %+v", got)
	}

	// Case-insensitive author email filter should match only in1.
	filtered, err := repo.CommitsBetween(base, base.Add(3*time.Minute), "agent-a@example.com")
	if err != nil {
		t.Fatalf("CommitsBetween filtered: %v", err)
	}
	if len(filtered) != 1 || filtered[0].Message != "commit in1.txt" {
		t.Fatalf("expected only commit in1.txt, got %+v", filtered)
	}

	// Boundary tolerance (±1s) matches commits 1s outside exact bounds.
	boundary, err := repo.CommitsBetween(base.Add(1*time.Minute+time.Second), base.Add(1*time.Minute+time.Second), "agent-a@example.com")
	if err != nil {
		t.Fatalf("CommitsBetween boundary: %v", err)
	}
	if len(boundary) != 1 || boundary[0].Message != "commit in1.txt" {
		t.Fatalf("expected boundary tolerance to include in1.txt, got %+v", boundary)
	}
}
