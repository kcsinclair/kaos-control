// SPDX-License-Identifier: AGPL-3.0-or-later

// Package git wraps go-git for kaos-control artifact commits and branch management.
package git

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/filesystem/dotgit"
)

// ErrNotARepo is returned when the path is not a git repository.
var ErrNotARepo = errors.New("not a git repository")

// Repo wraps a go-git repository for kaos-control operations.
//
// go-git's filesystem ObjectStorage caches the .git/objects/pack index in
// memory for the lifetime of a *gogit.Repository and is not safe for
// concurrent use. When git gc, git repack, or git maintenance replaces pack
// files on disk while the daemon is running, lookups on the long-lived handle
// fail with plumbing.ErrObjectNotFound or os.ErrNotExist. Repo serialises
// access with mu and transparently re-opens the repository on stale pack/object
// errors before retrying once.
type Repo struct {
	mu   sync.Mutex
	r    *gogit.Repository
	root string
}

// isStalePackErr reports whether err looks like a stale go-git object/pack
// cache error caused by an external git gc, git repack, or multi-pack-index
// update replacing pack files behind the open handle's back.
func isStalePackErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, plumbing.ErrObjectNotFound) ||
		errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, dotgit.ErrPackfileNotFound)
}

// reopenLocked replaces repo.r with a freshly opened go-git handle.
// Caller must hold repo.mu.
func (repo *Repo) reopenLocked() error {
	r, err := gogit.PlainOpen(repo.root)
	if err != nil {
		return fmt.Errorf("reopening git repo at %s: %w", repo.root, err)
	}
	repo.r = r
	return nil
}

// withRetry runs fn under repo.mu. If fn fails with a stale pack/object error,
// it re-opens the repository with gogit.PlainOpen and retries fn once.
func (repo *Repo) withRetry(fn func(r *gogit.Repository) error) error {
	repo.mu.Lock()
	defer repo.mu.Unlock()

	err := fn(repo.r)
	if err == nil || !isStalePackErr(err) {
		return err
	}
	if reopenErr := repo.reopenLocked(); reopenErr != nil {
		return fmt.Errorf("%w (reopen failed: %v)", err, reopenErr)
	}
	slog.Info("git: reopened repository after stale pack/object error", "root", repo.root, "err", err)
	return fn(repo.r)
}

// CommitInfo is a summary of one git commit.
type CommitInfo struct {
	SHA     string    `json:"sha"`
	Message string    `json:"message"`
	Author  string    `json:"author"`
	When    time.Time `json:"when"`
}

// Open opens an existing git repository at path.
func Open(path string) (*Repo, error) {
	r, err := gogit.PlainOpen(path)
	if err != nil {
		if errors.Is(err, gogit.ErrRepositoryNotExists) {
			return nil, ErrNotARepo
		}
		return nil, fmt.Errorf("opening git repo at %s: %w", path, err)
	}
	return &Repo{r: r, root: path}, nil
}

// IsRepo returns true if path is a git repository.
func IsRepo(path string) bool {
	_, err := gogit.PlainOpen(path)
	return err == nil
}

// CurrentBranch returns the short name of the currently checked-out branch.
func (repo *Repo) CurrentBranch() (string, error) {
	var branch string
	err := repo.withRetry(func(r *gogit.Repository) error {
		ref, err := r.Head()
		if err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}
		branch = ref.Name().Short()
		return nil
	})
	return branch, err
}

func branchExists(r *gogit.Repository, name string) bool {
	_, err := r.Reference(plumbing.NewBranchReferenceName(name), false)
	return err == nil
}

// BranchExists returns true if the named branch ref exists.
func (repo *Repo) BranchExists(name string) bool {
	var exists bool
	_ = repo.withRetry(func(r *gogit.Repository) error {
		exists = branchExists(r, name)
		return nil
	})
	return exists
}

// EnsureBranch creates a branch pointing at HEAD if it does not already exist.
// It does not switch to the branch (worktree is unaffected).
func (repo *Repo) EnsureBranch(name string) error {
	return repo.withRetry(func(r *gogit.Repository) error {
		if branchExists(r, name) {
			return nil
		}
		head, err := r.Head()
		if err != nil {
			return fmt.Errorf("reading HEAD to create branch: %w", err)
		}
		ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName(name), head.Hash())
		if err := r.Storer.SetReference(ref); err != nil {
			return fmt.Errorf("creating branch %q: %w", name, err)
		}
		return nil
	})
}

// AddAndCommit stages the given project-relative paths and creates a commit.
// A Co-Authored-By trailer is appended to every commit message.
func (repo *Repo) AddAndCommit(relPaths []string, msg, authorName, authorEmail string) (string, error) {
	var sha string
	err := repo.withRetry(func(r *gogit.Repository) error {
		wt, err := r.Worktree()
		if err != nil {
			return fmt.Errorf("getting worktree: %w", err)
		}

		for _, p := range relPaths {
			if _, err := wt.Add(p); err != nil {
				return fmt.Errorf("staging %s: %w", p, err)
			}
		}

		fullMsg := msg + "\n\nCo-Authored-By: kaos-control <noreply@kaos-control.local>"
		hash, err := wt.Commit(fullMsg, &gogit.CommitOptions{
			Author: &object.Signature{
				Name:  authorName,
				Email: authorEmail,
				When:  time.Now(),
			},
		})
		if err != nil {
			return fmt.Errorf("committing: %w", err)
		}
		sha = hash.String()
		return nil
	})
	return sha, err
}

// Log returns up to limit commits that touched relPath (relative to repo root).
func (repo *Repo) Log(relPath string, limit int) ([]*CommitInfo, error) {
	var out []*CommitInfo
	err := repo.withRetry(func(r *gogit.Repository) error {
		out = nil
		iter, err := r.Log(&gogit.LogOptions{
			FileName: &relPath,
			Order:    gogit.LogOrderCommitterTime,
		})
		if err != nil {
			return fmt.Errorf("git log: %w", err)
		}
		defer iter.Close()

		for i := 0; i < limit; i++ {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log: %w", err)
				}
				break
			}
			// Trim to first line for the summary.
			summary := strings.SplitN(c.Message, "\n", 2)[0]
			out = append(out, &CommitInfo{
				SHA:     c.Hash.String(),
				Message: summary,
				Author:  c.Author.Name,
				When:    c.Author.When,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BranchNameFor evaluates a branch template with {slug} and {lineage} placeholders.
func BranchNameFor(template, slug, lineage string) string {
	r := strings.NewReplacer(
		"{slug}", slug,
		"{lineage}", lineage,
		"{type}", lineage,
		"{index}", "",
	)
	return strings.TrimRight(r.Replace(template), "-/")
}

// FirstCommitDate returns the author date of the earliest commit that touched
// relPath (relative to the repository root). Returns an error if no commit is
// found (untracked file) or the log cannot be walked.
func (repo *Repo) FirstCommitDate(relPath string) (time.Time, error) {
	if t, err := repo.firstCommitDateNative(relPath); err == nil {
		return t, nil
	}

	var oldest time.Time
	err := repo.withRetry(func(r *gogit.Repository) error {
		oldest = time.Time{}
		iter, err := r.Log(&gogit.LogOptions{
			FileName: &relPath,
			Order:    gogit.LogOrderCommitterTime,
		})
		if err != nil {
			return fmt.Errorf("git log %s: %w", relPath, err)
		}
		defer iter.Close()

		for {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log %s: %w", relPath, err)
				}
				break
			}
			oldest = c.Author.When
		}
		if oldest.IsZero() {
			return fmt.Errorf("no commits found for %s", relPath)
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return oldest, nil
}

// HeadSHA returns the full 40-character commit hash of HEAD.
func (repo *Repo) HeadSHA() (string, error) {
	var sha string
	err := repo.withRetry(func(r *gogit.Repository) error {
		ref, err := r.Head()
		if err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}
		sha = ref.Hash().String()
		return nil
	})
	return sha, err
}

// CommitsSinceFull returns commits reachable from HEAD authored at or after
// since, with their full commit messages (subject and body), newest first.
// It tries a native `git log` fast path first and falls back to go-git so
// milestone verification completes well under 500 ms on normal repositories.
func (repo *Repo) CommitsSinceFull(since time.Time) ([]*CommitInfo, error) {
	if out, err := repo.commitsSinceFullNative(since); err == nil {
		return out, nil
	}

	sinceBound := since
	if !sinceBound.IsZero() {
		sinceBound = sinceBound.Truncate(time.Second)
	}

	var out []*CommitInfo
	err := repo.withRetry(func(r *gogit.Repository) error {
		out = nil
		ref, err := r.Head()
		if err != nil {
			if errors.Is(err, plumbing.ErrReferenceNotFound) {
				return nil
			}
			return fmt.Errorf("reading HEAD: %w", err)
		}
		iter, err := r.Log(&gogit.LogOptions{From: ref.Hash(), Order: gogit.LogOrderCommitterTime})
		if err != nil {
			return fmt.Errorf("git log: %w", err)
		}
		defer iter.Close()

		for {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log: %w", err)
				}
				break
			}
			if !sinceBound.IsZero() && c.Author.When.Before(sinceBound) {
				break
			}
			out = append(out, &CommitInfo{
				SHA:     c.Hash.String(),
				Message: strings.TrimSpace(c.Message),
				Author:  c.Author.Name,
				When:    c.Author.When,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (repo *Repo) commitsSinceFullNative(since time.Time) ([]*CommitInfo, error) {
	args := []string{"-C", repo.root, "log", "--format=%H%x1f%aN%x1f%aI%x1f%B%x1e"}
	sinceBound := since
	if !sinceBound.IsZero() {
		sinceBound = sinceBound.Truncate(time.Second)
		// Pass a 1-second margin to git --since (which checks committer date)
		// and enforce exact author-date filtering below.
		args = append(args, "--since="+sinceBound.Add(-time.Second).Format(time.RFC3339))
	}
	raw, err := exec.Command("git", args...).Output()
	if err != nil {
		return nil, err
	}
	out := make([]*CommitInfo, 0)
	for _, rec := range strings.Split(string(raw), "\x1e") {
		rec = strings.TrimLeft(rec, "\r\n")
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 4)
		if len(parts) < 4 {
			continue
		}
		when, err := time.Parse(time.RFC3339, strings.TrimSpace(parts[2]))
		if err != nil {
			continue
		}
		if !sinceBound.IsZero() && when.Before(sinceBound) {
			continue
		}
		out = append(out, &CommitInfo{
			SHA:     strings.TrimSpace(parts[0]),
			Message: strings.TrimSpace(parts[3]),
			Author:  parts[1],
			When:    when,
		})
	}
	return out, nil
}

// FirstInDevelopmentTime scans the commit history of relPath for the earliest
// commit whose message indicates a transition to in-development (containing
// "→ in-development" or "-> in-development"). If no such commit exists, it
// falls back to FirstCommitDate(relPath).
func (repo *Repo) FirstInDevelopmentTime(relPath string) (time.Time, error) {
	if t, ok, err := repo.firstInDevelopmentTimeNative(relPath); err == nil && ok {
		return t, nil
	}

	var matched time.Time
	err := repo.withRetry(func(r *gogit.Repository) error {
		matched = time.Time{}
		iter, err := r.Log(&gogit.LogOptions{
			FileName: &relPath,
			Order:    gogit.LogOrderCommitterTime,
		})
		if err != nil {
			return fmt.Errorf("git log %s: %w", relPath, err)
		}
		defer iter.Close()

		for {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log %s: %w", relPath, err)
				}
				break
			}
			if isInDevelopmentTransitionMsg(c.Message) {
				// Log iterates newest-first; overwriting keeps the earliest match.
				matched = c.Author.When
			}
		}
		return nil
	})
	if err == nil && !matched.IsZero() {
		return matched, nil
	}
	return repo.FirstCommitDate(relPath)
}

func (repo *Repo) firstInDevelopmentTimeNative(relPath string) (time.Time, bool, error) {
	raw, err := exec.Command(
		"git", "-C", repo.root,
		"log", "--format=%aI%x1f%B%x1e", "--reverse", "--", relPath,
	).Output()
	if err != nil {
		return time.Time{}, false, err
	}
	for _, rec := range strings.Split(string(raw), "\x1e") {
		rec = strings.TrimLeft(rec, "\r\n")
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 2)
		if len(parts) < 2 {
			continue
		}
		if !isInDevelopmentTransitionMsg(parts[1]) {
			continue
		}
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		return t, true, nil
	}
	return time.Time{}, false, nil
}

func isInDevelopmentTransitionMsg(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "→ in-development") || strings.Contains(lower, "-> in-development")
}

// CommitsSince returns commits reachable from HEAD whose author date is at
// or after since, newest first — used to detect whether an interrupted
// agent run reached its commit step before failing (agent-switchover-and-
// failover FR-7.1: "the partial-commit race"). Author date (not committer
// date) is used so a rebase/amend of an old commit doesn't look like new
// work. Walking stops at the first commit older than since, which is safe
// for the linear, mostly-append-only history kaos-control produces.
func (repo *Repo) CommitsSince(since time.Time) ([]*CommitInfo, error) {
	var out []*CommitInfo
	err := repo.withRetry(func(r *gogit.Repository) error {
		out = nil
		ref, err := r.Head()
		if err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}
		iter, err := r.Log(&gogit.LogOptions{From: ref.Hash(), Order: gogit.LogOrderCommitterTime})
		if err != nil {
			return fmt.Errorf("git log: %w", err)
		}
		defer iter.Close()

		for {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log: %w", err)
				}
				break
			}
			if c.Author.When.Before(since) {
				break
			}
			summary := strings.SplitN(c.Message, "\n", 2)[0]
			out = append(out, &CommitInfo{
				SHA:     c.Hash.String(),
				Message: summary,
				Author:  c.Author.Name,
				When:    c.Author.When,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CommitsBetween returns commits reachable from HEAD whose author timestamp
// falls within [since, until] (with a 1-second boundary tolerance on each end
// for filesystem/commit clock rounding), newest first. When authorEmail is
// non-empty, only commits whose author email matches case-insensitively are
// returned.
func (repo *Repo) CommitsBetween(since, until time.Time, authorEmail string) ([]*CommitInfo, error) {
	sinceBound := since.Add(-time.Second)
	untilBound := until.Add(time.Second)
	out := make([]*CommitInfo, 0)
	err := repo.withRetry(func(r *gogit.Repository) error {
		out = make([]*CommitInfo, 0)
		ref, err := r.Head()
		if err != nil {
			if errors.Is(err, plumbing.ErrReferenceNotFound) {
				return nil
			}
			return fmt.Errorf("reading HEAD: %w", err)
		}
		iter, err := r.Log(&gogit.LogOptions{From: ref.Hash(), Order: gogit.LogOrderCommitterTime})
		if err != nil {
			return fmt.Errorf("git log: %w", err)
		}
		defer iter.Close()

		for {
			c, err := iter.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) && isStalePackErr(err) {
					return fmt.Errorf("git log: %w", err)
				}
				break
			}
			if c.Author.When.After(untilBound) {
				continue
			}
			if c.Author.When.Before(sinceBound) {
				break
			}
			if authorEmail != "" && !strings.EqualFold(c.Author.Email, authorEmail) {
				continue
			}
			summary := strings.SplitN(c.Message, "\n", 2)[0]
			out = append(out, &CommitInfo{
				SHA:     c.Hash.String(),
				Message: summary,
				Author:  c.Author.Name,
				When:    c.Author.When,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (repo *Repo) firstCommitDateNative(relPath string) (time.Time, error) {
	out, err := exec.Command(
		"git", "-C", repo.root,
		"log", "--format=%aI", "--reverse", "-n", "1", "--", relPath,
	).Output()
	if err != nil {
		return time.Time{}, err
	}
	s := strings.TrimSpace(string(out))
	if s == "" {
		return time.Time{}, fmt.Errorf("no commits found for %s", relPath)
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing git date for %s: %w", relPath, err)
	}
	return t, nil
}

// ModifiedFiles returns project-relative paths of files that are new or modified
// in the working tree but not yet committed. If allowedPaths is non-empty, only
// files whose path starts with one of those prefixes are included.
func (repo *Repo) ModifiedFiles(allowedPaths []string) ([]string, error) {
	var out []string
	err := repo.withRetry(func(r *gogit.Repository) error {
		out = nil
		wt, err := r.Worktree()
		if err != nil {
			return fmt.Errorf("getting worktree: %w", err)
		}
		status, err := wt.Status()
		if err != nil {
			return fmt.Errorf("git status: %w", err)
		}
		for path, s := range status {
			if s.Worktree != gogit.Untracked && s.Worktree != gogit.Modified && s.Worktree != gogit.Added {
				continue
			}
			if len(allowedPaths) == 0 {
				out = append(out, path)
				continue
			}
			for _, ap := range allowedPaths {
				if strings.HasPrefix(path, ap) {
					out = append(out, path)
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// StatusSummary is a snapshot of the repository's working-tree state.
type StatusSummary struct {
	Branch      string `json:"branch"`
	Dirty       bool   `json:"dirty"`
	HeadSHA     string `json:"head_sha"`
	HeadMessage string `json:"head_message"`
	HeadAuthor  string `json:"head_author"`
	HeadWhen    string `json:"head_when"` // ISO 8601
}

// Status returns a StatusSummary describing the current working-tree state.
// It does not walk commit history, so it completes in O(1) commit operations.
func (repo *Repo) Status() (*StatusSummary, error) {
	var summary *StatusSummary
	err := repo.withRetry(func(r *gogit.Repository) error {
		ref, err := r.Head()
		if err != nil {
			return fmt.Errorf("reading HEAD: %w", err)
		}

		commit, err := r.CommitObject(ref.Hash())
		if err != nil {
			return fmt.Errorf("resolving HEAD commit: %w", err)
		}

		sha := ref.Hash().String()
		if len(sha) > 7 {
			sha = sha[:7]
		}

		msg := commit.Message
		if i := strings.Index(msg, "\n"); i >= 0 {
			msg = msg[:i]
		}

		wt, err := r.Worktree()
		if err != nil {
			return fmt.Errorf("getting worktree: %w", err)
		}
		wtStatus, err := wt.Status()
		if err != nil {
			return fmt.Errorf("git status: %w", err)
		}

		dirty := false
		for _, s := range wtStatus {
			if s.Worktree != gogit.Unmodified || s.Staging != gogit.Unmodified {
				dirty = true
				break
			}
		}

		summary = &StatusSummary{
			Branch:      ref.Name().Short(),
			Dirty:       dirty,
			HeadSHA:     sha,
			HeadMessage: msg,
			HeadAuthor:  commit.Author.Name,
			HeadWhen:    commit.Author.When.Format(time.RFC3339),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return summary, nil
}

// ResolveIdentity returns the author name/email to use for commits.
// Falls back to defaults when the git config has no user identity set.
func (repo *Repo) ResolveIdentity() (name, email string) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	cfg, err := repo.r.Config()
	if err == nil && cfg.User.Name != "" {
		return cfg.User.Name, cfg.User.Email
	}
	return "kaos-control", "noreply@kaos-control.local"
}
