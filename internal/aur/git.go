package aur

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrNoHead reports that a repository has no HEAD commit (for example, an
// empty or deleted AUR package repository).
var ErrNoHead = errors.New("no HEAD")

// Repo is a bare mirror of one package base's AUR repository: fetching it
// never checks anything out or runs hooks.
type Repo struct {
	Dir string
}

// RepoURL is the git URL of a package base.
func RepoURL(baseURL, pkgbase string) string {
	return baseURL + "/" + pkgbase + ".git"
}

// Sync clones url into dir, or fetches it if dir already holds a clone, and
// returns the mirror and its resolved HEAD commit while holding the sidecar
// flock (<dir>.lock).
func Sync(ctx context.Context, dir, url string) (*Repo, string, error) {
	return syncMirror(ctx, dir, url, "")
}

// SyncIfNeeded behaves like Sync, except when wantHead is non-empty and the
// existing local mirror already has HEAD == wantHead under the mirror lock,
// it skips the remote fetch and returns the local mirror directly.
func SyncIfNeeded(ctx context.Context, dir, url, wantHead string) (*Repo, string, error) {
	return syncMirror(ctx, dir, url, wantHead)
}

func syncMirror(ctx context.Context, dir, url, wantHead string) (*Repo, string, error) {
	dir = filepath.Clean(dir)
	unlock, err := acquireMirrorLock(ctx, dir+".lock")
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	parent := filepath.Dir(dir)
	tmpPrefix := filepath.Base(dir) + ".tmp-"
	if entries, rerr := os.ReadDir(parent); rerr == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), tmpPrefix) {
				_ = os.RemoveAll(filepath.Join(parent, e.Name()))
			}
		}
	}

	r := &Repo{Dir: dir}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		if wantHead != "" {
			if head, herr := r.Head(ctx); herr == nil && head == wantHead {
				return r, head, nil
			}
		}
		if _, err := r.git(ctx, "remote", "set-url", "origin", url); err != nil {
			return nil, "", err
		}
		if _, err := r.git(ctx, "fetch", "--prune", "--quiet", "origin"); err != nil {
			return nil, "", err
		}
		head, err := r.Head(ctx)
		if err != nil {
			return nil, "", err
		}
		return r, head, nil
	}

	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, "", err
	}
	tmpDir, err := os.MkdirTemp(parent, tmpPrefix)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if _, err := runGit(ctx, "", "clone", "--mirror", "--quiet", url, tmpDir); err != nil {
		return nil, "", err
	}
	head, err := (&Repo{Dir: tmpDir}).Head(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("%s: %w", dir, ErrNoHead)
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, "", err
	}
	if err := os.Rename(tmpDir, dir); err != nil {
		return nil, "", err
	}
	tmpDir = ""
	return r, head, nil
}

// acquireMirrorLock takes a context-aware waiting exclusive flock on a
// persistent sidecar file beside a bare mirror. The lock file is never unlinked
// to avoid inode-split races across concurrent processes.
func acquireMirrorLock(ctx context.Context, lockPath string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, fmt.Errorf("create mirror lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open mirror lock %s: %w", lockPath, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("mirror lock %s is not a regular file", lockPath)
	}
	fd := int(f.Fd())
	err = flockRetry(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return func() {
			_ = flockRetry(fd, syscall.LOCK_UN)
			_ = f.Close()
		}, nil
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
		f.Close()
		return nil, fmt.Errorf("flock %s: %w", lockPath, err)
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("mirror lock busy (%s): %w", filepath.Base(lockPath), ctx.Err())
		case <-ticker.C:
		}
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, fmt.Errorf("mirror lock busy (%s): %w", filepath.Base(lockPath), err)
		}
		err = flockRetry(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = flockRetry(fd, syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			f.Close()
			return nil, fmt.Errorf("flock %s: %w", lockPath, err)
		}
	}
}

func flockRetry(fd, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// RemoteHead returns the commit at a remote's HEAD without fetching.
func RemoteHead(ctx context.Context, url string) (string, error) {
	out, err := runGit(ctx, "", "ls-remote", url, "HEAD")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(out)) {
		commit, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && ref == "HEAD" && commit != "" {
			return commit, nil
		}
	}
	return "", fmt.Errorf("%s: %w", url, ErrNoHead)
}

func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	sub := args[0]
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err == nil {
			return nil
		} else if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=true", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return out, fmt.Errorf("git %s: %w", sub, ctx.Err())
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("git %s: %s", sub, msg)
	}
	return out, nil
}

func (r *Repo) git(ctx context.Context, args ...string) ([]byte, error) {
	return runGit(ctx, r.Dir, args...)
}

// Cmd returns a git command for the caller to attach to the terminal. It
// has no context: an interactive pager must not be killed mid-screen.
func (r *Repo) Cmd(args ...string) *exec.Cmd {
	return exec.Command("git", append([]string{"-C", r.Dir}, args...)...)
}

func (r *Repo) Head(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", fmt.Errorf("%s: %w", r.Dir, ErrNoHead)
	}
	head := strings.TrimSpace(string(out))
	if head == "" {
		return "", fmt.Errorf("%s: %w", r.Dir, ErrNoHead)
	}
	return head, nil
}

func (r *Repo) HasCommit(ctx context.Context, commit string) bool {
	_, err := r.git(ctx, "cat-file", "-e", commit+"^{commit}")
	return err == nil
}

// IsAncestor reports whether a is an ancestor of, or equal to, b.
func (r *Repo) IsAncestor(ctx context.Context, a, b string) bool {
	_, err := r.git(ctx, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// Blob returns the content of a blob by its object id, unconverted.
func (r *Repo) Blob(ctx context.Context, id string) ([]byte, error) {
	return r.git(ctx, "cat-file", "blob", id)
}

// Entry is one file in a tree.
type Entry struct {
	Path string
	Mode string // git mode: 100644, 100755 or 120000 for a symlink
	ID   string // blob id
}

// Tree lists every file at a commit. Submodules are left out.
func (r *Repo) Tree(ctx context.Context, commit string) ([]Entry, error) {
	out, err := r.git(ctx, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, err
	}
	var entries []Entry
	for _, rec := range splitZ(out) {
		// <mode> SP <type> SP <id> TAB <path>
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 {
			return nil, fmt.Errorf("ls-tree: bad entry %q", rec)
		}
		if f[1] == "blob" {
			entries = append(entries, Entry{Path: path, Mode: f[0], ID: f[2]})
		}
	}
	return entries, nil
}

// Changed lists the files that differ between two commits.
func (r *Repo) Changed(ctx context.Context, from, to string) ([]string, error) {
	out, err := r.git(ctx, "diff", "--no-ext-diff", "--no-renames", "--name-only", "-z", from, to)
	if err != nil {
		return nil, err
	}
	return splitZ(out), nil
}

func splitZ(b []byte) []string {
	var out []string
	for s := range strings.SplitSeq(string(b), "\x00") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Authors lists the distinct "name <email>" authors of the commits a
// revision range selects, such as "abc..HEAD" or "abc".
func (r *Repo) Authors(ctx context.Context, rev string) ([]string, error) {
	out, err := r.git(ctx, "log", "--format=%an <%ae>", rev, "--")
	if err != nil {
		return nil, err
	}
	var authors []string
	seen := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\n")
		if line != "" && !seen[line] {
			seen[line] = true
			authors = append(authors, line)
		}
	}
	return authors, nil
}

// Line is one line of a file, numbered from 1.
type Line struct {
	Num  int
	Text string
}

// Diff is the change to one file: added lines numbered in the new file,
// removed lines in the old one.
type Diff struct {
	Added   []Line
	Removed []Line
	Binary  bool
}

func (r *Repo) FileDiff(ctx context.Context, from, to, path string) (Diff, error) {
	out, err := r.git(ctx, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "-U0", from, to, "--", path)
	if err != nil {
		return Diff{}, err
	}
	return parseDiff(out)
}

func parseDiff(out []byte) (Diff, error) {
	var d Diff
	oldN, newN := 0, 0
	inHunk := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			d.Binary = true
			inHunk = false
		case strings.HasPrefix(line, "@@ "):
			// @@ -a[,b] +c[,d] @@
			f := strings.Fields(line)
			if len(f) < 3 {
				return d, fmt.Errorf("bad hunk header %q", line)
			}
			var err error
			if oldN, err = hunkStart(f[1]); err != nil {
				return d, err
			}
			if newN, err = hunkStart(f[2]); err != nil {
				return d, err
			}
			inHunk = true
		case !inHunk:
		case strings.HasPrefix(line, "+"):
			d.Added = append(d.Added, Line{newN, line[1:]})
			newN++
		case strings.HasPrefix(line, "-"):
			d.Removed = append(d.Removed, Line{oldN, line[1:]})
			oldN++
		case strings.HasPrefix(line, " "):
			oldN++
			newN++
		case strings.HasPrefix(line, "diff "):
			inHunk = false
		}
	}
	return d, sc.Err()
}

func hunkStart(s string) (int, error) {
	s = strings.TrimLeft(s, "-+")
	s, _, _ = strings.Cut(s, ",")
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("bad hunk range %q", s)
	}
	// Only an empty range starts at 0, and it has no lines to number.
	return max(n, 1), nil
}

func (r *Repo) DiffText(ctx context.Context, from, to string) (string, error) {
	out, err := r.git(ctx, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", from, to)
	return string(out), err
}
