package app

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/build"
	"github.com/grunclepug/aurlock/internal/prompt"
	"github.com/grunclepug/aurlock/internal/srcinfo"
	"github.com/grunclepug/aurlock/internal/store"
)

// cached is a file or directory in the cache that nothing needs any more.
type cached struct {
	path string
	size int64
	note string
}

// sources sorts the names of source entries as they are in a base's source
// directory. fetched is what makepkg downloads. byHand is the rest, such as
// a download behind a login, and names in a subdirectory.
type sources struct{ fetched, byHand map[string]bool }

func newSources() sources {
	return sources{fetched: map[string]bool{}, byHand: map[string]bool{}}
}

func (s sources) add(entries ...string) {
	for _, e := range entries {
		name, fetched := srcinfo.Stored(e)
		top, _, _ := strings.Cut(strings.TrimPrefix(path.Clean("/"+name), "/"), "/")
		if top == "" {
			continue
		}
		if fetched && path.Clean(name) == top {
			s.fetched[top] = true
		} else {
			// The last part too: "../foo/a.zip" is a.zip in foo's directory.
			s.byHand[top], s.byHand[path.Base(name)] = true, true
		}
	}
}

// addPast adds every source that any version up to rev had. What makepkg
// downloads on other architectures than arch isn't downloaded here.
func (s sources) addPast(ctx context.Context, repo *aur.Repo, rev, arch string) error {
	lines, err := repo.PastLines(ctx, rev, ".SRCINFO")
	if err != nil {
		return err
	}
	for _, l := range lines {
		key, val, ok := strings.Cut(l, "=")
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if !ok || !srcinfo.IsSourceKey(key) {
			continue
		}
		if _, fetched := srcinfo.Stored(val); !fetched || key == "source" || key == "source_"+arch {
			s.add(val)
		}
	}
	return nil
}

// addAt adds the sources of the version at rev: those makepkg uses on arch,
// or all if it's "".
func (s sources) addAt(ctx context.Context, repo *aur.Repo, rev, arch string) error {
	data, err := repo.Blob(ctx, rev+":.SRCINFO")
	if err != nil {
		return err
	}
	info, err := srcinfo.Parse(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf(".SRCINFO at %s: %w", short(rev), err)
	}
	if arch == "" {
		s.add(info.AllSources()...)
	} else {
		s.add(slices.Concat(info.Base["source"], info.Base["source_"+arch])...)
	}
	return nil
}

func (s sources) has(name string) bool { return s.fetched[name] || s.byHand[name] }

// unusedSources lists what is in a source directory although used doesn't
// have it. old is what makepkg downloads for one of the versions in past, so
// it can be fetched again. byHand is everything else, and what any version
// in past expected the owner to put there.
func unusedSources(dir string, used, past sources) (old, byHand []cached, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, e := range entries {
		name, whole := e.Name(), e.Name()
		if e.Type().IsRegular() {
			whole = strings.TrimSuffix(name, ".part") // an interrupted download
		}
		if used.has(name) || used.has(whole) {
			continue
		}
		c := cached{path: filepath.Join(dir, name)}
		c.size = diskUse(c.path)
		if (past.fetched[name] || past.fetched[whole]) && !past.byHand[name] && !past.byHand[whole] {
			old = append(old, c)
		} else {
			byHand = append(byHand, c)
		}
	}
	return old, byHand, nil
}

// cleanUp removes what an installed target no longer needs: its build
// directory, and the downloads of the version it replaced, built from the
// commits in before. Those passed that version's checksums, so the same files
// can be downloaded again. Anything else is left to aurlock clean, which
// asks. The built package stays: it's the only copy for a reinstall. The
// caller holds the build lock. A failure is only a warning, since the package
// is installed.
func (a *app) cleanUp(ctx context.Context, opts options, t *target, dirs build.Dirs, before []string) {
	if ctx.Err() != nil {
		return
	}
	if err := build.RemoveAll(dirs.Work); err != nil {
		a.warnf("warning: %s", prompt.Line(err.Error()))
	}
	used, past := newSources(), newSources()
	used.add(t.snap.SRCINFO.AllSources()...)
	old, rest, err := func() (old, rest []cached, err error) {
		// Every version counts for what was placed by hand, but only the
		// replaced one for what was downloaded.
		for _, rev := range append(before, t.head) {
			if err := past.addPast(ctx, t.repo, rev, a.arch); err != nil {
				return nil, nil, err
			}
		}
		clear(past.fetched)
		for _, rev := range before {
			if err := past.addAt(ctx, t.repo, rev, a.arch); err != nil {
				return nil, nil, err
			}
		}
		return unusedSources(dirs.SrcDest, used, past)
	}()
	if err != nil {
		a.warnf("warning: %s: can't clean up old sources: %v", t.base, err)
		return
	}
	out := a.msgOut(opts)
	if n, freed, _ := a.remove(old); n > 0 {
		fmt.Fprintf(out, ":: removed old sources of %s (%s)\n", t.base, human(freed))
	}
	if len(rest) > 0 {
		var size int64
		for _, c := range rest {
			size += c.size
		}
		fmt.Fprintf(out, ":: %s has other files that %s doesn't use (%s): see aurlock clean\n", dirs.SrcDest, t.base, human(size))
	}
}

// remove deletes list and returns how many went, their size, and whether
// all did.
func (a *app) remove(list []cached) (n int, freed int64, ok bool) {
	ok = true
	for _, c := range list {
		if err := build.RemoveAll(c.path); err != nil {
			a.warnf("warning: %s", prompt.Line(err.Error()))
			ok = false
			continue
		}
		n++
		freed += c.size
		// An emptied directory goes too. A link to another disk stays.
		if dir := filepath.Dir(c.path); filepath.Dir(dir) == filepath.Join(a.paths.cache, "src") {
			if fi, err := os.Lstat(dir); err == nil && fi.IsDir() {
				os.Remove(dir)
			}
		}
	}
	return n, freed, ok
}

func (a *app) cleanCmd(ctx context.Context, args []string) int {
	flags := newFlagSet("clean")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock clean", "List what the cache holds that no installed package needs, and delete it if you agree.", flags)
			return exitOK
		}
		return a.fail(fmt.Errorf("clean: %w", err))
	}
	if flags.NArg() > 0 {
		return a.fail(errors.New("clean takes no arguments"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.clean(ctx)
}

// clean deletes, after asking, the build directories, the sources no version
// in use needs, and everything of bases that aren't installed. The git
// mirrors stay: they're small, and hold the history reviews compare with.
func (a *app) clean(ctx context.Context) int {
	bases := map[string]bool{}
	for _, kind := range []string{"build", "src", "pkg", "gnupg-build"} {
		entries, err := os.ReadDir(filepath.Join(a.paths.cache, kind))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return a.fail(err)
		}
		for _, e := range entries {
			if store.ValidName(e.Name()) {
				bases[e.Name()] = true
			}
		}
	}
	// Held from before the installed packages are read until everything is
	// deleted, so no build changes what is in use.
	for _, base := range slices.Sorted(maps.Keys(bases)) {
		lock, err := acquireBuildLock(a.paths.cache, base)
		if err != nil {
			a.warnf("%v: leaving it alone", err)
			delete(bases, base)
			continue
		}
		defer lock.Close()
	}
	installed, err := a.installedHere(ctx)
	if err != nil {
		return a.fail(err)
	}
	commits := map[string][]string{}
	for _, in := range installed {
		commits[in.PkgBase] = append(commits[in.PkgBase], in.Commit)
	}
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}

	var old, byHand []cached
	for _, base := range slices.Sorted(maps.Keys(bases)) {
		o, h, err := a.unused(ctx, base, commits[base], approvals)
		if ctx.Err() != nil {
			return exitFail
		}
		if err != nil {
			a.warnf("%s: can't tell what is in use, leaving it alone: %v", base, err)
			continue
		}
		old, byHand = append(old, o...), append(byHand, h...)
	}
	if len(old)+len(byHand) == 0 {
		fmt.Fprintln(a.Stdout, "nothing to clean")
		return exitOK
	}

	var freed int64
	code := exitOK
	ask := func(title string, list []cached, def bool) error {
		if len(list) == 0 {
			return nil
		}
		fmt.Fprintln(a.Stdout, title)
		var size int64
		for _, c := range list {
			rel, err := filepath.Rel(a.paths.cache, c.path)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Stdout, "%10s  %s%s\n", human(c.size), prompt.Line(rel), c.note)
			size += c.size
		}
		if !a.TTY {
			return nil
		}
		yes, err := prompt.Confirm(ctx, a.in, a.Stdout, fmt.Sprintf("delete all of this (%s)?", human(size)), def)
		if err != nil || !yes {
			return err
		}
		_, n, ok := a.remove(list)
		freed += n
		if !ok {
			code = exitFail
		}
		return nil
	}
	err = ask("no longer needed in "+a.paths.cache+":", old, true)
	if err == nil {
		err = ask("not in use either, but nothing says aurlock downloaded these, so it may not be able to fetch them again:", byHand, false)
	}
	if err != nil {
		return a.fail(err)
	}
	if !a.TTY {
		return a.fail(errors.New("clean asks before it deletes anything, and stdin isn't a terminal"))
	}
	fmt.Fprintf(a.Stdout, "freed %s\n", human(freed))
	return code
}

// unused lists what a base has in the cache and doesn't need. commits are
// the ones its installed packages were built from, none if it isn't
// installed.
func (a *app) unused(ctx context.Context, base string, commits []string, approvals *store.Approvals) (old, byHand []cached, err error) {
	kinds, note := []string{"build"}, ""
	if len(commits) == 0 {
		kinds, note = []string{"build", "pkg", "gnupg-build"}, "  (not installed)"
	}
	for _, kind := range kinds {
		dir := filepath.Join(a.paths.cache, kind, base)
		if fi, err := os.Lstat(dir); err == nil && fi.IsDir() {
			old = append(old, cached{path: dir, size: diskUse(dir), note: note})
		}
	}

	src := filepath.Join(a.paths.cache, "src", base)
	if entries, err := os.ReadDir(src); err != nil || len(entries) == 0 {
		return old, nil, nil
	}
	repo := &aur.Repo{Dir: filepath.Join(a.paths.cache, "repos", base+".git")}
	revs := slices.Clone(commits)
	if ap, ok := approvals.Get(base); ok && repo.HasCommit(ctx, ap.Commit) {
		revs = append(revs, ap.Commit)
	}
	used, past := newSources(), newSources()
	if len(commits) > 0 {
		// An approved version that isn't installed yet can have its sources
		// here already.
		for _, rev := range revs {
			if err := used.addAt(ctx, repo, rev, ""); err != nil {
				return nil, nil, err
			}
		}
		// So can one that isn't approved, if its files are placed by hand.
		// This only keeps more, so it doesn't matter if it can't be read.
		if head, err := repo.Head(ctx); err == nil {
			_ = used.addAt(ctx, repo, head, "")
		}
	}
	for _, rev := range revs {
		if err := past.addPast(ctx, repo, rev, a.arch); err != nil {
			return nil, nil, err
		}
	}
	o, byHand, err := unusedSources(src, used, past)
	if err != nil {
		return nil, nil, err
	}
	for _, list := range [][]cached{o, byHand} {
		for i := range list {
			list[i].note = note
		}
	}
	return append(old, o...), byHand, nil
}

// diskUse is the size of a file, or of the files in a directory.
func diskUse(path string) int64 {
	var size int64
	filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // counted as nothing
		}
		if fi, err := d.Info(); err == nil && !d.IsDir() {
			size += fi.Size()
		}
		return nil
	})
	return size
}

func human(n int64) string {
	if n < 1<<10 {
		return fmt.Sprintf("%d B", n)
	}
	v, unit := float64(n)/(1<<10), "KB"
	for _, next := range []string{"MB", "GB"} {
		if v < 1<<10 {
			break
		}
		v, unit = v/(1<<10), next
	}
	return fmt.Sprintf("%.1f %s", v, unit)
}
