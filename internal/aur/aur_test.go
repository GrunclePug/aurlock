package aur_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/testaur"
	"github.com/grunclepug/rig/flock"
)

func TestInfo(t *testing.T) {
	fake := testaur.New(t)
	fake.SetInfo(testaur.Package{Name: "foo", Base: "foo", Version: "1-1", Maintainer: "me", FirstSubmitted: 100})
	fake.SetInfo(testaur.Package{Name: "foo-docs", Base: "foo", Version: "1-1"})
	got, err := aur.NewClient(fake.URL).Info(context.Background(), []string{"foo", "foo-docs", "nope"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["foo"].Maintainer != "me" || got["foo"].FirstSubmitted != 100 || got["foo-docs"].Maintainer != "" || got["foo-docs"].PackageBase != "foo" {
		t.Errorf("got %+v", got)
	}
}

func TestRepo(t *testing.T) {
	ctx := context.Background()
	fake := testaur.New(t)
	c1 := fake.Commit("foo", "A <a@example.org>", map[string]string{"PKGBUILD": "one\ntwo\nthree\n", ".SRCINFO": "x\n", "run.sh": "#!/bin/sh\n"})
	dir := filepath.Join(t.TempDir(), "repos", "foo.git")
	url := aur.RepoURL(fake.URL, "foo")

	repo, head, err := aur.Sync(ctx, dir, url)
	if err != nil {
		t.Fatal(err)
	}
	if head != c1 {
		t.Errorf("sync head %s, want %s", head, c1)
	}
	if h, _ := repo.Head(ctx); h != c1 {
		t.Errorf("head %s, want %s", h, c1)
	}
	c2 := fake.Commit("foo", "B <b@example.org>", map[string]string{"PKGBUILD": "one\n2\nthree\nfour\n", "run.sh": "", "new.txt": "n\n"})
	if remote, err := aur.RemoteHead(ctx, url); err != nil || remote != c2 {
		t.Errorf("remote head %s %v", remote, err)
	}
	if repo, head, err = aur.Sync(ctx, dir, url); err != nil {
		t.Fatal(err)
	}
	if head != c2 {
		t.Errorf("sync head after fetch %s, want %s", head, c2)
	}
	if h, _ := repo.Head(ctx); h != c2 {
		t.Errorf("head after fetch %s", h)
	}
	if !repo.HasCommit(ctx, c1) || repo.HasCommit(ctx, "0123456789012345678901234567890123456789") {
		t.Error("HasCommit")
	}
	if !repo.IsAncestor(ctx, c1, c2) || repo.IsAncestor(ctx, c2, c1) {
		t.Error("IsAncestor")
	}

	tree, err := repo.Tree(ctx, c1)
	if err != nil || len(tree) != 3 {
		t.Fatalf("Tree = %+v %v", tree, err)
	}
	if e := tree[1]; e.Path != "PKGBUILD" || e.Mode != "100644" {
		t.Errorf("entry = %+v", e)
	}
	if data, err := repo.Blob(ctx, tree[1].ID); err != nil || string(data) != "one\ntwo\nthree\n" {
		t.Errorf("Blob = %q %v", data, err)
	}
	tree, _ = repo.Tree(ctx, c2)
	var paths []string
	for _, e := range tree {
		paths = append(paths, e.Path)
	}
	if !slices.Equal(paths, []string{".SRCINFO", "PKGBUILD", "new.txt"}) {
		t.Errorf("Tree paths = %v", paths)
	}
	changed, _ := repo.Changed(ctx, c1, c2)
	if !slices.Equal(changed, []string{"PKGBUILD", "new.txt", "run.sh"}) {
		t.Errorf("Changed = %v", changed)
	}
	d, err := repo.FileDiff(ctx, c1, c2, "PKGBUILD")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Added, []aur.Line{{Num: 2, Text: "2"}, {Num: 4, Text: "four"}}) || !slices.Equal(d.Removed, []aur.Line{{Num: 2, Text: "two"}}) {
		t.Errorf("diff = %+v", d)
	}
	if authors, _ := repo.Authors(ctx, c1+".."+c2); !slices.Equal(authors, []string{"B <b@example.org>"}) {
		t.Errorf("authors = %v", authors)
	}
}

func TestSyncConcurrentSameMirrorAndLockWaitTimeout(t *testing.T) {
	ctx := context.Background()
	fake := testaur.New(t)
	c1 := fake.Commit("racepkg", "A <a@example.org>", map[string]string{"PKGBUILD": "one\n", ".SRCINFO": "x\n"})
	dir := filepath.Join(t.TempDir(), "repos", "racepkg.git")
	url := aur.RepoURL(fake.URL, "racepkg")

	// 1. Concurrent initial clones of the exact same mirror must serialize cleanly.
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	heads := make([]string, n)
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, head, err := aur.Sync(ctx, dir, url)
			if err != nil {
				errs[idx] = err
				return
			}
			heads[idx] = head
		}(i)
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("initial concurrent Sync[%d] failed: %v", i, errs[i])
		}
		if heads[i] != c1 {
			t.Fatalf("initial concurrent Sync[%d] head=%s, want %s", i, heads[i], c1)
		}
	}

	// Sidecar lock file must live beside dir, never inside it.
	lockPath := dir + ".lock"
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("expected sidecar lock file %s: %v", lockPath, err)
	}

	// 2. Concurrent fetches after a new commit must also serialize cleanly.
	c2 := fake.Commit("racepkg", "A <a@example.org>", map[string]string{"PKGBUILD": "two\n", ".SRCINFO": "x\n"})
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, head, err := aur.Sync(ctx, dir, url)
			if err != nil {
				errs[idx] = err
				return
			}
			heads[idx] = head
		}(i)
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("fetch concurrent Sync[%d] failed: %v", i, errs[i])
		}
		if heads[i] != c2 {
			t.Fatalf("fetch concurrent Sync[%d] head=%s, want %s", i, heads[i], c2)
		}
	}

	// 3. Holding the sidecar lock causes a Sync with a short deadline to return busy without clobbering dir.
	lock, err := flock.Acquire(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	tCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if _, _, err := aur.Sync(tCtx, dir, url); err == nil || !strings.Contains(err.Error(), "mirror lock busy") {
		t.Fatalf("expected mirror lock busy error, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		t.Fatalf("existing mirror must remain intact after lock timeout: %v", err)
	}
}

func TestSyncIfNeededAtomicTempCleanupAndErrNoHead(t *testing.T) {
	ctx := context.Background()
	fake := testaur.New(t)
	c1 := fake.Commit("fastpkg", "A <a@example.org>", map[string]string{"PKGBUILD": "one\n", ".SRCINFO": "x\n"})
	reposDir := filepath.Join(t.TempDir(), "repos")
	dir := filepath.Join(reposDir, "fastpkg.git")
	url := aur.RepoURL(fake.URL, "fastpkg")

	// Pre-create a stale temp dir from an earlier interrupted clone; Sync must sweep it.
	staleTmp := dir + ".tmp-stale"
	if err := os.MkdirAll(staleTmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, head, err := aur.Sync(ctx, dir, url); err != nil || head != c1 {
		t.Fatalf("initial Sync: head=%s err=%v", head, err)
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatalf("expected stale temp dir %s to be cleaned up, err=%v", staleTmp, err)
	}

	// SyncIfNeeded with matching wantHead skips fetch even if given an unreachable URL.
	if _, head, err := aur.SyncIfNeeded(ctx, dir, "http://127.0.0.1:1/unreachable.git", c1); err != nil || head != c1 {
		t.Fatalf("SyncIfNeeded(matching head) should skip network: head=%s err=%v", head, err)
	}

	// When remote advances, SyncIfNeeded with the new wantHead fetches it.
	c2 := fake.Commit("fastpkg", "A <a@example.org>", map[string]string{"PKGBUILD": "two\n", ".SRCINFO": "x\n"})
	if _, head, err := aur.SyncIfNeeded(ctx, dir, url, c2); err != nil || head != c2 {
		t.Fatalf("SyncIfNeeded(new head) = head=%s err=%v, want %s", head, err, c2)
	}

	// Empty bare repo (0 commits) returns wrapped ErrNoHead from RemoteHead and Sync,
	// and Sync must not publish an empty dir.
	emptyBare := filepath.Join(fake.Dir, "repos", "emptypkg.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "-b", "master", emptyBare).CombinedOutput(); err != nil {
		t.Fatalf("git init bare: %v\n%s", err, out)
	}
	emptyURL := aur.RepoURL(fake.URL, "emptypkg")
	if _, err := aur.RemoteHead(ctx, emptyURL); !errors.Is(err, aur.ErrNoHead) {
		t.Fatalf("RemoteHead(empty) = %v, want ErrNoHead", err)
	}
	emptyDir := filepath.Join(reposDir, "emptypkg.git")
	if _, _, err := aur.Sync(ctx, emptyDir, emptyURL); !errors.Is(err, aur.ErrNoHead) {
		t.Fatalf("Sync(empty) = %v, want ErrNoHead", err)
	}
	if _, err := os.Stat(emptyDir); !os.IsNotExist(err) {
		t.Fatalf("empty repo must not be published at %s, stat err=%v", emptyDir, err)
	}
}

func TestRunGitWrapsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := aur.RemoteHead(ctx, "http://127.0.0.1:1/never.git")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RemoteHead(canceled) = %v, want errors.Is(context.Canceled)", err)
	}
}

func runGit(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.org"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v\n%s", args, err, out)
	}
}

func TestPastLines(t *testing.T) {
	ctx := context.Background()
	fake := testaur.New(t)
	const by = "A <a@example.org>"
	fake.Commit("foo", by, map[string]string{".SRCINFO": "a\n\tsource = one\n", "other": "no\n"})
	fake.Commit("foo", by, map[string]string{".SRCINFO": ""})
	c3 := fake.Commit("foo", by, map[string]string{".SRCINFO": "a\n\tsource = +two"})
	fake.Commit("foo", by, map[string]string{".SRCINFO": "a\n\tsource = three\n"})
	repo, head, err := aur.Sync(ctx, filepath.Join(t.TempDir(), "foo.git"), aur.RepoURL(fake.URL, "foo"))
	if err != nil {
		t.Fatal(err)
	}
	for rev, want := range map[string][]string{
		c3:   {"\tsource = +two", "\tsource = one"},
		head: {"\tsource = +two", "\tsource = one", "\tsource = three"},
	} {
		got, err := repo.PastLines(ctx, rev, ".SRCINFO")
		if err != nil {
			t.Fatal(err)
		}
		got = slices.DeleteFunc(got, func(l string) bool { return !strings.HasPrefix(l, "\t") })
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", rev[:7], got, want)
		}
	}
	// Side branches count too, whatever the merge kept of them.
	dir := filepath.Join(t.TempDir(), "merged")
	for _, args := range [][]string{
		{"clone", "-q", repo.Dir, dir},
		{"-C", dir, "checkout", "-q", "-b", "side"},
		{"-C", dir, "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", dir, "rm", "-q", ".SRCINFO"},
		{"-C", dir, "commit", "-q", "-m", "x"},
	} {
		runGit(t, args...)
	}
	if err := os.WriteFile(filepath.Join(dir, ".SRCINFO"), []byte("\tsource = side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-C", dir, "add", ".SRCINFO"},
		{"-C", dir, "commit", "-q", "-m", "x"},
		{"-C", dir, "checkout", "-q", "master"},
		{"-C", dir, "merge", "-q", "--no-ff", "-s", "ours", "-m", "x", "side"},
	} {
		runGit(t, args...)
	}
	merged := &aur.Repo{Dir: filepath.Join(dir, ".git")}
	if got, err := merged.PastLines(ctx, "HEAD", ".SRCINFO"); err != nil || !slices.Contains(got, "\tsource = side") {
		t.Errorf("merged: %q %v", got, err)
	}
	if _, err := repo.PastLines(ctx, strings.Repeat("0", 40), ".SRCINFO"); err == nil {
		t.Error("no error for an unknown commit")
	}
}
