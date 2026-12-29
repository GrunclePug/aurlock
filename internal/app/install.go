package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/build"
	"github.com/grunclepug/aurlock/internal/check"
	"github.com/grunclepug/aurlock/internal/prompt"
	"github.com/grunclepug/aurlock/internal/srcinfo"
	"github.com/grunclepug/aurlock/internal/store"
	"github.com/grunclepug/rig/atomicfile"
	"github.com/grunclepug/rig/flock"
)

// options control install and upgrade execution modes.
type options struct {
	needed         bool   // skip packages installed at the approved commit
	noconfirm      bool   // no prompts: approved packages only
	removemake     bool   // remove make dependencies installed for the build
	nonInteractive bool   // never prompt stdin
	approveClean   bool   // auto-approve strict check.IsCleanBump updates
	tendHelper     bool   // delegate root pacman ops to tend exec-system
	tendBin        string // explicit allowlisted tend path (/usr/bin/tend or /usr/local/bin/tend)
	jsonOut        bool   // emit structured JSON report on stdout, chatter on stderr
	onlyBase       string // upgrade only this pkgbase
	pinCommit      string // require AUR HEAD == pinCommit
}

// target is one package base to review, build and install.
type target struct {
	base  string
	names []string // packages of the base to install
	rpc   aur.Package

	repo              *aur.Repo
	head              string
	snap              *check.Snapshot // at head
	online            bool            // the approved build may use the network
	current           bool            // upgrade only: installed at HEAD already
	autoApproved      bool            // approved via --approve-clean in this run
	pendingApproval   *store.Approval // persisted only after post-build verification & install succeed
	oldVersion        string          // prior installed or approved version
	installedVersions []string        // recorded + live pacman versions for all packages in this base
}

func (t *target) label() string {
	return t.names[0]
}

func (a *app) install(ctx context.Context, opts options, names []string) int {
	if len(names) == 0 {
		return a.fail(errors.New("no packages given"))
	}
	for _, n := range names {
		if !store.ValidName(n) {
			return a.fail(fmt.Errorf("%q isn't a valid package name", n))
		}
	}
	if opts.needed {
		var err error
		if names, err = a.skipCurrent(ctx, names); err != nil {
			return a.fail(err)
		}
		if len(names) == 0 {
			return exitOK
		}
	}
	info, err := a.rpc.Info(ctx, names)
	if err != nil {
		return a.fail(err)
	}
	var targets []*target
	byBase := map[string]*target{}
	for _, n := range names {
		p, ok := info[n]
		if !ok {
			return a.fail(fmt.Errorf("%s: not in the AUR", n))
		}
		if !store.ValidName(p.PackageBase) {
			return a.fail(fmt.Errorf("%s: bad package base %q", n, p.PackageBase))
		}
		if t, ok := byBase[p.PackageBase]; ok {
			if !slices.Contains(t.names, n) {
				t.names = append(t.names, n)
			}
			continue
		}
		t := &target{base: p.PackageBase, names: []string{n}, rpc: p}
		byBase[p.PackageBase] = t
		targets = append(targets, t)
	}
	return a.process(ctx, opts, targets, false)
}

// skipCurrent drops the packages installed here at the approved commit.
func (a *app) skipCurrent(ctx context.Context, names []string) ([]string, error) {
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return nil, err
	}
	installed, err := a.installedHere(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		i := slices.IndexFunc(installed, func(in store.Installed) bool { return in.PkgName == n })
		if i >= 0 {
			ap, ok := approvals.Get(installed[i].PkgBase)
			if ok && ap.Commit == installed[i].Commit {
				continue
			}
		}
		out = append(out, n)
	}
	return out, nil
}

func (a *app) upgrade(ctx context.Context, opts options) int {
	installed, live, err := a.installedHereWithLive(ctx)
	if err != nil {
		return a.fail(err)
	}
	var names []string
	for _, in := range installed {
		if opts.onlyBase != "" && in.PkgBase != opts.onlyBase {
			continue
		}
		names = append(names, in.PkgName)
	}
	if opts.onlyBase != "" && len(names) == 0 {
		return a.fail(fmt.Errorf("%s: not installed by aurlock", opts.onlyBase))
	}
	info, err := a.rpc.Info(ctx, names)
	if err != nil {
		return a.fail(err)
	}
	var targets []*target
	byBase := map[string]*target{}
	for _, in := range installed {
		if opts.onlyBase != "" && in.PkgBase != opts.onlyBase {
			continue
		}
		p, ok := info[in.PkgName]
		if !ok {
			a.warnf("%s: no longer in the AUR, skipping", in.PkgName)
			continue
		}
		if p.PackageBase != in.PkgBase {
			a.warnf("%s: moved from package base %s to %s, skipping: reinstall it with aurlock install", in.PkgName, in.PkgBase, p.PackageBase)
			continue
		}
		if t, ok := byBase[in.PkgBase]; ok {
			t.names = append(t.names, in.PkgName)
			t.addInstalledVersion(in.Version, live[in.PkgName])
			continue
		}
		t := &target{base: in.PkgBase, names: []string{in.PkgName}, rpc: p, oldVersion: in.Version}
		t.addInstalledVersion(in.Version, live[in.PkgName])
		byBase[in.PkgBase] = t
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		if opts.jsonOut {
			return a.writeJSON(upgradeJSONReport{SchemaVersion: 1})
		}
		fmt.Fprintln(a.Stdout, "nothing to upgrade")
		return exitOK
	}
	return a.process(ctx, opts, targets, true)
}

// process reviews every target first, then builds and installs the
// approved ones.
func (a *app) process(ctx context.Context, opts options, targets []*target, upgrade bool) int {
	failed := false
	var ready []*target
	rep := upgradeJSONReport{SchemaVersion: 1}
	for _, t := range targets {
		ok, pending, err := a.review(ctx, opts, t, upgrade)
		if ctx.Err() != nil {
			return exitFail
		}
		if err != nil {
			if pending != nil {
				rep.NeedsApproval = append(rep.NeedsApproval, *pending)
			}
			a.warnf("%s: %v", t.label(), err)
			// Under --noconfirm or --non-interactive a pending review is a skip,
			// not a failure: arcus apply -y and tend go on with other packages.
			if (!opts.noconfirm && !opts.nonInteractive) || !errors.Is(err, errNeedsReview) {
				failed = true
				if pending == nil {
					rep.Failed = append(rep.Failed, upgradeFailureJSON{
						PkgBase: t.base,
						Names:   t.names,
						Error:   err.Error(),
					})
				}
			}
			continue
		}
		if t.current {
			rep.UpToDate = append(rep.UpToDate, t.base)
		}
		if ok {
			ready = append(ready, t)
		}
	}
	if upgrade && !opts.jsonOut && !slices.ContainsFunc(targets, func(t *target) bool { return !t.current }) {
		fmt.Fprintln(a.Stdout, "nothing to upgrade")
	}
	for _, t := range ready {
		if ctx.Err() != nil {
			return exitFail
		}
		if err := a.build(ctx, opts, t); err != nil {
			failed = true
			if ctx.Err() == nil {
				a.warnf("%s: %v", t.label(), err)
				rep.Failed = append(rep.Failed, upgradeFailureJSON{
					PkgBase: t.base,
					Names:   t.names,
					Commit:  t.head,
					Error:   err.Error(),
				})
			}
			continue
		}
		item := upgradedPkgJSON{
			PkgBase:    t.base,
			Names:      t.names,
			OldVersion: t.oldVersion,
			NewVersion: t.snap.SRCINFO.Version(),
			Commit:     t.head,
		}
		rep.Upgraded = append(rep.Upgraded, item)
		if t.autoApproved {
			rep.AutoApproved = append(rep.AutoApproved, item)
		}
	}
	if opts.jsonOut {
		if code := a.writeJSON(rep); code != exitOK {
			return code
		}
	}
	if failed {
		return exitFail
	}
	return exitOK
}

// errNeedsReview is a review that can't happen here: --noconfirm,
// --non-interactive, or no terminal.
var errNeedsReview = errors.New("needs review")

type evalResult struct {
	ap              store.Approval
	approved        bool
	update          bool
	isAncestor      bool
	input           check.Input
	flags           []check.Flag
	notes           []string
	cleanBump       bool
	cleanBumpReason string
}

func (t *target) addInstalledVersion(vers ...string) {
	for _, v := range vers {
		if v != "" && !slices.Contains(t.installedVersions, v) {
			t.installedVersions = append(t.installedVersions, v)
		}
	}
}

func (a *app) evaluateTarget(ctx context.Context, t *target, approvals *store.Approvals) (evalResult, error) {
	ap, approved := approvals.Get(t.base)
	in := check.Input{Arch: a.arch, Now: a.Now(), RPC: t.rpc, New: t.snap}
	var extra []check.Flag
	update := approved && t.repo.HasCommit(ctx, ap.Commit)
	isAncestor := false
	if approved && !update {
		extra = append(extra, check.Flag{Group: check.Who, Text: "the approved commit " + short(ap.Commit) + " isn't in the AUR history: reviewing the whole package"})
	}
	if update {
		if err := a.updateInput(ctx, t, ap, &in); err != nil {
			return evalResult{}, err
		}
		isAncestor = t.repo.IsAncestor(ctx, ap.Commit, t.head)
		if !isAncestor {
			extra = append(extra, check.Flag{Group: check.Who, Text: "history rewritten: the approved commit isn't an ancestor of HEAD"})
		}
	}
	result := check.Run(in)
	flags := append(extra, result.Flags...)
	newVer := t.snap.SRCINFO.Version()
	clean, reason := check.CheckCleanBump(in, flags, isAncestor, ap.Online)
	if clean && t.oldVersion != "" && check.VerCmp(newVer, t.oldVersion) <= 0 {
		clean = false
		reason = "candidate version is not newer than installed version"
	}
	if clean {
		for _, v := range t.installedVersions {
			if v != "" && check.VerCmp(newVer, v) <= 0 {
				clean = false
				reason = "candidate version is not newer than installed version"
				break
			}
		}
	}
	if clean && a.refusal(t.base) == t.head {
		clean = false
		reason = "an earlier second opinion on this commit was not an OK"
	}
	if clean || len(flags) > 0 {
		reason = ""
	}
	return evalResult{
		ap:              ap,
		approved:        approved,
		update:          update,
		isAncestor:      isAncestor,
		input:           in,
		flags:           flags,
		notes:           result.Notes,
		cleanBump:       clean,
		cleanBumpReason: reason,
	}, nil
}

// review fetches a target and decides whether it may be built: approved
// at HEAD already, auto-approved via strict --approve-clean, or approved
// interactively by the owner.
func (a *app) review(ctx context.Context, opts options, t *target, upgrade bool) (bool, *pendingApprovalJSON, error) {
	var err error
	t.repo, t.head, err = aur.Sync(ctx, filepath.Join(a.paths.cache, "repos", t.base+".git"), aur.RepoURL(a.AURURL, t.base))
	if err != nil {
		return false, nil, err
	}
	if opts.pinCommit != "" && t.head != opts.pinCommit {
		return false, nil, fmt.Errorf("AUR HEAD %s does not match pinned commit %s", short(t.head), short(opts.pinCommit))
	}
	if upgrade {
		current, err := a.allInstalledAt(t)
		if err != nil {
			return false, nil, err
		}
		if current {
			t.current = true
			return false, nil, nil
		}
	}
	if t.snap, err = snapshot(ctx, t.repo, t.head); err != nil {
		return false, nil, err
	}
	for _, n := range t.names {
		if _, ok := t.snap.SRCINFO.Package(n); !ok {
			return false, nil, fmt.Errorf("package base %s doesn't build %s", t.base, n)
		}
	}
	if err := a.checkDeps(ctx, t.snap.SRCINFO); err != nil {
		return false, nil, err
	}

	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return false, nil, err
	}
	ap, approved := approvals.Get(t.base)
	version := t.snap.SRCINFO.Version()
	hint, hintLog := a.readHint(t.base)
	out := a.msgOut(opts)

	if approved && ap.Commit == t.head {
		t.online = ap.Online
		fmt.Fprintf(out, ":: %s %s is approved\n", t.base, version)
		if !ap.Online && hint == t.head && a.TTY && !opts.noconfirm && !opts.nonInteractive {
			text := grantText(t.snap, hintLog)
			ai := a.aiInput(t, nil)
			ai.Content, ai.Grant = text+"\n"+srcinfoText(t.snap), true
			d, err := prompt.Ask(ctx, a.in, a.Stdout, prompt.Review{
				PkgBase: t.base, NewVersion: version, Grant: true, Refused: a.refusal(t.base) == refusalMark(t, true),
				View:    func() error { return prompt.Page(a.Getenv("PAGER"), text, a.Stdout, a.Stderr) },
				Opinion: a.opinion(ctx, t, ai),
			})
			if err != nil {
				return false, nil, err
			}
			if d.Approve {
				ap.Online = true
				if err := a.saveApproval(ap); err != nil {
					return false, nil, err
				}
				os.Remove(filepath.Join(a.paths.refused, t.base))
				t.online = true
			}
		}
		return true, nil, nil
	}

	ev, err := a.evaluateTarget(ctx, t, approvals)
	if err != nil {
		return false, nil, err
	}

	if opts.nonInteractive && opts.approveClean && ev.cleanBump {
		maintainer := t.rpc.Maintainer
		if maintainer == "" {
			maintainer = "-"
		}
		// Defer persisting the approval until build() finishes post-build
		// .INSTALL verification and install, so a rejected auto-approved build
		// can never poison the approvals file for a subsequent run.
		t.pendingApproval = &store.Approval{
			PkgBase: t.base, Commit: t.head, Version: version, Maintainer: maintainer,
			Date: a.Now().Format(time.DateOnly), Online: false,
		}
		t.online = false
		t.autoApproved = true
		fmt.Fprintf(out, ":: %s %s auto-approved (clean bump)\n", t.base, version)
		return true, nil, nil
	}

	if opts.noconfirm || opts.nonInteractive {
		oldVer := t.oldVersion
		if ev.update && ev.ap.Version != "" {
			oldVer = ev.ap.Version
		}
		pend := &pendingApprovalJSON{
			PkgBase:         t.base,
			Names:           t.names,
			OldVersion:      oldVer,
			NewVersion:      version,
			Commit:          t.head,
			Maintainer:      t.rpc.Maintainer,
			Flags:           flagsToJSON(ev.flags),
			Notes:           ev.notes,
			CleanBump:       ev.cleanBump,
			CleanBumpReason: ev.cleanBumpReason,
		}
		return false, pend, fmt.Errorf("%w: run aurlock install %s", errNeedsReview, t.label())
	}
	if !a.TTY {
		return false, nil, fmt.Errorf("%w, but stdin isn't a terminal: run aurlock install %s in one", errNeedsReview, t.label())
	}

	r := prompt.Review{
		PkgBase:    t.base,
		NewVersion: version,
		Flags:      ev.flags,
		Notes:      ev.notes,
		OfferGrant: (ev.approved && ev.ap.Online) || hint != "",
		View:       a.viewer(ctx, t),
	}
	ai, err := a.buildAIInput(ctx, t, ev)
	if err != nil {
		return false, nil, err
	}
	if ev.update {
		r.OldVersion = ev.ap.Version
		r.Diff = func() error {
			cmd := t.repo.Cmd("diff", ev.ap.Commit+".."+t.head)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = a.Stdin, a.Stdout, a.Stderr
			return cmd.Run()
		}
	}
	r.Opinion = a.opinion(ctx, t, ai)
	r.Refused = a.refusal(t.base) == refusalMark(t, false)

	d, err := prompt.Ask(ctx, a.in, a.Stdout, r)
	if err != nil || !d.Approve {
		return false, nil, err
	}
	maintainer := t.rpc.Maintainer
	if maintainer == "" {
		maintainer = "-"
	}
	err = a.saveApproval(store.Approval{
		PkgBase: t.base, Commit: t.head, Version: version, Maintainer: maintainer,
		Date: a.Now().Format(time.DateOnly), Online: d.Online,
	})
	if err != nil {
		return false, nil, err
	}
	os.Remove(filepath.Join(a.paths.refused, t.base))
	t.online = d.Online
	return true, nil, nil
}

// refusal is what the last no of a second opinion on a base was about: a
// refusalMark, or "" if there was none since an approval.
func (a *app) refusal(base string) string {
	data, _ := os.ReadFile(filepath.Join(a.paths.refused, base))
	return strings.TrimSpace(string(data))
}

// opinion asks for second opinions on a package. The flags can grow while
// the prompt is open, by a network grant. A no is remembered for the commit,
// so that asking again, in another run or at another prompt, can't overturn
// it.
func (a *app) opinion(ctx context.Context, t *target, ai prompt.AIInput) func([]check.Flag) (prompt.Opinion, error) {
	mark := refusalMark(t, ai.Grant)
	return func(flags []check.Flag) (prompt.Opinion, error) {
		ai.Flags = flags
		op, _, err := prompt.SecondOpinion(ctx, a.Getenv("AURLOCK_AI"), a.cfg.AICmds, ai, a.Now())
		switch {
		case err != nil:
		case op.Read && !op.OK:
			if err := atomicfile.Write(filepath.Join(a.paths.refused, t.base), []byte(mark+"\n"), 0o600); err != nil {
				a.warnf("%v", err)
			}
		case op.OK && a.refusal(t.base) == mark:
			op.OK = false
			op.Text += "\nThis doesn't count as an OK: an earlier one on this commit was not."
		}
		return op, err
	}
}

// refusalMark is what refusal returns after a no to a review of t, or to
// its network grant.
func refusalMark(t *target, grant bool) string {
	if grant {
		return t.head + " network"
	}
	return t.head
}

// aiInput is what a second opinion on any question about a target gets. old
// is the approved snapshot, nil if there is none to compare with.
func (a *app) aiInput(t *target, old *check.Snapshot) prompt.AIInput {
	ai := prompt.AIInput{PkgName: t.label(), PkgBase: t.base, NewVersion: t.snap.SRCINFO.Version(), Maintainer: t.rpc.Maintainer}
	ai.Unseen, ai.NotShown = unseen(t.snap, old)
	if t.rpc.FirstSubmitted > 0 {
		ai.FirstSubmitted = time.Unix(t.rpc.FirstSubmitted, 0)
	}
	return ai
}

func (a *app) buildAIInput(ctx context.Context, t *target, ev evalResult) (prompt.AIInput, error) {
	ai := a.aiInput(t, ev.input.Old)
	ai.Flags = ev.flags
	ai.Content = reviewText(t.snap) + "\n" + srcinfoText(t.snap)
	if ev.update {
		ai.OldVersion, ai.OldMaintainer = ev.ap.Version, ev.ap.Maintainer
		diff, err := t.repo.DiffText(ctx, ev.ap.Commit, t.head)
		if err != nil {
			return prompt.AIInput{}, err
		}
		ai.Content = "The diff since the approved commit:\n\n" + diff + "\nThe package's files at the new commit:\n\n" + ai.Content
	}
	return ai, nil
}

// allInstalledAt reports whether every package of a target is installed
// here at its AUR HEAD.
func (a *app) allInstalledAt(t *target) (bool, error) {
	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return false, err
	}
	for _, n := range t.names {
		if in, ok := log.Get(n); !ok || in.Commit != t.head {
			return false, nil
		}
	}
	return true, nil
}

// updateInput fills in what an update review compares against.
func (a *app) updateInput(ctx context.Context, t *target, ap store.Approval, in *check.Input) error {
	old, err := snapshot(ctx, t.repo, ap.Commit)
	if err != nil {
		return fmt.Errorf("approved commit: %w", err)
	}
	in.Old, in.Maintainer = old, ap.Maintainer
	changed, err := t.repo.Changed(ctx, ap.Commit, t.head)
	if err != nil {
		return err
	}
	in.Diffs = map[string]aur.Diff{}
	for _, f := range changed {
		if in.Diffs[f], err = t.repo.FileDiff(ctx, ap.Commit, t.head, f); err != nil {
			return err
		}
	}
	before, err := t.repo.Authors(ctx, ap.Commit)
	if err != nil {
		return err
	}
	since, err := t.repo.Authors(ctx, ap.Commit+".."+t.head)
	if err != nil {
		return err
	}
	for _, author := range since {
		if !slices.Contains(before, author) && !knownPart(before, author) {
			in.NewAuthors = append(in.NewAuthors, author)
		}
	}
	return nil
}

// knownPart reports whether an author's name or email appears in the
// earlier history: only an author new in both counts as new.
func knownPart(before []string, author string) bool {
	name, email := splitAuthor(author)
	for _, b := range before {
		n, e := splitAuthor(b)
		if n == name || e == email {
			return true
		}
	}
	return false
}

func splitAuthor(s string) (name, email string) {
	i := strings.LastIndex(s, " <")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSuffix(s[i+2:], ">")
}

// snapshot reads a package repository at a commit, without running any
// of it.
func snapshot(ctx context.Context, repo *aur.Repo, commit string) (*check.Snapshot, error) {
	entries, err := repo.Tree(ctx, commit)
	if err != nil {
		return nil, err
	}
	s := &check.Snapshot{Files: map[string][]byte{}, Modes: map[string]string{}}
	for _, e := range entries {
		if s.Files[e.Path], err = repo.Blob(ctx, e.ID); err != nil {
			return nil, err
		}
		s.Modes[e.Path] = e.Mode
	}
	data, ok := s.Files[".SRCINFO"]
	if !ok {
		return nil, fmt.Errorf("commit %s has no .SRCINFO", short(commit))
	}
	if _, ok := s.Files["PKGBUILD"]; !ok {
		return nil, fmt.Errorf("commit %s has no PKGBUILD", short(commit))
	}
	if s.SRCINFO, err = srcinfo.Parse(bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf(".SRCINFO: %w", err)
	}
	return s, nil
}

// maxShown is the largest file reviewText shows in full.
const maxShown = 64 << 10

// notText reports whether reviewText only names a file.
func notText(data []byte) bool {
	return len(data) > maxShown || bytes.IndexByte(data, 0) >= 0
}

// unseen lists the files reviewText only names. An opinion that didn't see
// one of files is never an OK. known is left to the reviewer: what is the
// same in the approved snapshot old (nil on a first install), and images by
// both name and content, unless the file is run as an install script.
func unseen(s, old *check.Snapshot) (files, known []string) {
	var scripts []string
	for _, f := range s.SRCINFO.Install() {
		scripts = append(scripts, path.Clean(f))
	}
	for _, f := range slices.Sorted(maps.Keys(s.Files)) {
		data, mode := s.Files[f], s.Modes[f]
		if !notText(data) {
			continue
		}
		same := false
		if old != nil {
			was, ok := old.Files[f]
			same = ok && bytes.Equal(was, data) && old.Modes[f] == mode
		}
		image := mode != "100755" && slices.Contains(imageExts, path.Ext(f)) && strings.HasPrefix(http.DetectContentType(data), "image/")
		if (same || image) && !slices.Contains(scripts, f) {
			known = append(known, f)
		} else {
			files = append(files, f)
		}
	}
	return files, known
}

var imageExts = []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico"}

// srcinfoText is the .SRCINFO for the second opinion. reviewText leaves it
// out, but aurlock takes the dependencies from it.
func srcinfoText(s *check.Snapshot) string {
	data := s.Files[".SRCINFO"]
	if notText(data) {
		return "==> .SRCINFO <==\n(binary or too large to show)\n"
	}
	return "==> .SRCINFO <==\n" + string(data)
}

// reviewText is what a review reads, for the pager and the second opinion.
func reviewText(s *check.Snapshot) string {
	text, _ := reviewTextInfo(s)
	return text
}

// reviewTextInfo returns the review text and whether any file was omitted
// because it is binary or exceeds maxShown.
func reviewTextInfo(s *check.Snapshot) (string, bool) {
	first := append([]string{"PKGBUILD"}, s.SRCINFO.Install()...)
	var rest []string
	for _, f := range slices.Sorted(maps.Keys(s.Files)) {
		if f != ".SRCINFO" && !slices.Contains(first, f) {
			rest = append(rest, f)
		}
	}
	var b strings.Builder
	omitted := false
	if si, ok := s.Files[".SRCINFO"]; ok {
		if notText(si) {
			omitted = true
		}
	}
	for _, f := range append(first, rest...) {
		data, ok := s.Files[f]
		if !ok {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		if notText(data) {
			omitted = true
			fmt.Fprintf(&b, "==> %s <==\n(%d bytes, binary or too large to show)\n", f, len(data))
			continue
		}
		fmt.Fprintf(&b, "==> %s <==\n%s", f, data)
		if !bytes.HasSuffix(data, []byte("\n")) {
			b.WriteString("\n")
		}
	}
	return b.String(), omitted
}

// grantText is what the grant prompt's [v] and [a] show: the failed
// build's last output, then the package.
func grantText(s *check.Snapshot, log string) string {
	if log == "" {
		return reviewText(s)
	}
	return "==> last output of the failed offline build <==\n" + log + "\n" + reviewText(s)
}

func (a *app) viewer(ctx context.Context, t *target) func() error {
	return func() error {
		return prompt.Page(a.Getenv("PAGER"), reviewText(t.snap), a.Stdout, a.Stderr)
	}
}

// saveApproval writes one approval, serializing local read-modify-write edits
// with a state-dir lock (never inside the synced approvals directory) and
// rereading the file first so a change synced in meanwhile isn't lost.
func (a *app) saveApproval(ap store.Approval) error {
	lock, err := a.acquireApprovalsLock()
	if err != nil {
		return err
	}
	defer lock.Close()
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return err
	}
	approvals.Set(ap)
	return approvals.Save()
}

func (a *app) acquireApprovalsLock() (*flock.Lock, error) {
	lockPath := filepath.Join(filepath.Dir(a.paths.installed), "approved.lock")
	lock, err := flock.AcquireBlocking(lockPath)
	if err != nil {
		return nil, fmt.Errorf("lock approvals: %w", err)
	}
	return lock, nil
}

func ownProvides(s *srcinfo.SRCINFO) map[string]bool {
	own := map[string]bool{}
	for _, p := range s.Packages {
		own[p.Name] = true
		for _, v := range s.Field(p, "provides") {
			own[depName(v)] = true
		}
	}
	return own
}

// buildDepends splits a base's dependencies into runtime and build ones,
// leaving out those the base satisfies itself.
func (a *app) buildDepends(s *srcinfo.SRCINFO) (runtime, makedeps []string) {
	own := ownProvides(s)
	keep := func(deps []string) []string {
		var out []string
		for _, d := range deps {
			if !own[depName(d)] {
				out = append(out, d)
			}
		}
		return out
	}
	r, m := s.Depends(a.arch)
	return keep(r), keep(m)
}

// checkDeps refuses a package that depends on AUR packages that aren't
// installed: aurlock doesn't resolve AUR dependencies.
func (a *app) checkDeps(ctx context.Context, s *srcinfo.SRCINFO) error {
	r, m := a.buildDepends(s)
	missing, err := pacmanMissing(ctx, append(r, m...))
	if err != nil {
		return err
	}
	var fromAUR []string
	for _, d := range missing {
		if !pacmanResolvable(ctx, d) {
			fromAUR = append(fromAUR, depName(d))
		}
	}
	if len(fromAUR) > 0 {
		return fmt.Errorf("needs AUR package %s: install it with aurlock first", strings.Join(fromAUR, ", "))
	}
	return nil
}

// readHint returns the commit whose offline build failed on the network,
// and the end of that build's output ("" in hints from before 0.5.0).
func (a *app) readHint(base string) (commit, log string) {
	data, err := os.ReadFile(filepath.Join(a.paths.hints, base))
	if err != nil {
		return "", ""
	}
	commit, log, _ = strings.Cut(string(data), "\n")
	return strings.TrimSpace(commit), log
}

func (a *app) writeHint(base, commit, log string) error {
	return atomicfile.Write(filepath.Join(a.paths.hints, base), []byte(commit+"\n"+log), 0o600)
}

func (a *app) build(ctx context.Context, opts options, t *target) (err error) {
	lock, err := acquireBuildLock(a.paths.cache, t.base)
	if err != nil {
		return err
	}
	defer lock.Close()

	info := t.snap.SRCINFO
	version := info.Version()
	out := a.msgOut(opts)
	fmt.Fprintf(out, ":: building %s %s\n", t.base, version)
	dirs := build.Dirs{
		Work:    filepath.Join(a.paths.cache, "build", t.base),
		SrcDest: filepath.Join(a.paths.cache, "src", t.base),
		PkgDest: filepath.Join(a.paths.cache, "pkg", t.base),
	}
	keys := info.Base["validpgpkeys"]
	if len(keys) > 0 {
		dirs.GnuPG = filepath.Join(a.paths.cache, "gnupg-build", t.base)
	}
	if err := build.Reset(dirs); err != nil {
		return err
	}
	if err := build.WriteTree(dirs.Work, t.snap.Files, t.snap.Modes); err != nil {
		return err
	}
	if len(keys) > 0 {
		// The keyring is only ever used outside the sandbox; the build gets
		// a copy. Not the old cache/gnupg, which earlier versions mounted
		// into builds, so it may hold a planted gpg.conf.
		keyring := filepath.Join(a.paths.cache, "keyring")
		if err := os.MkdirAll(keyring, 0o700); err != nil {
			return err
		}
		if err := build.ImportKeys(ctx, keyring, keys, a.Stderr); err != nil {
			return err
		}
		if err := build.CopyKeyring(keyring, dirs.GnuPG); err != nil {
			return err
		}
	}

	runDeps, makeDeps := a.buildDepends(info)
	missing, err := pacmanMissing(ctx, runDeps)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		if err := a.installRepoDeps(ctx, opts, missing); err != nil {
			return err
		}
	}
	if missing, err = pacmanMissing(ctx, makeDeps); err != nil {
		return err
	}
	if len(missing) > 0 {
		before, err := pacmanInstalled(ctx)
		if err != nil {
			return err
		}
		if err := a.installRepoDeps(ctx, opts, missing); err != nil {
			return err
		}
		after, err := pacmanInstalled(ctx)
		if err != nil {
			return err
		}
		var added []string
		for _, name := range slices.Sorted(maps.Keys(after)) {
			if _, ok := before[name]; !ok {
				added = append(added, name)
			}
		}
		if opts.removemake && len(added) > 0 {
			defer func() {
				if rerr := a.removeMakeDeps(ctx, opts, added); rerr != nil && err == nil {
					err = rerr
				}
			}()
		}
	}

	cfg := build.Config{Dirs: dirs, Online: t.online, Getenv: a.Getenv, Stdout: out, Stderr: a.Stderr}
	if err := build.Fetch(ctx, cfg); err != nil {
		return err
	}
	if err := build.Build(ctx, cfg); err != nil {
		if nn, ok := errors.AsType[*build.NeedsNetwork](err); ok {
			if herr := a.writeHint(t.base, t.head, nn.Log); herr != nil {
				a.warnf("%v", herr)
			}
			return fmt.Errorf("%w\n  if it needs network to build, run aurlock install %s to grant it", err, t.label())
		}
		return err
	}

	built, err := build.Packages(dirs.PkgDest)
	if err != nil {
		return err
	}
	var files []string
	for _, n := range t.names {
		f, ok := built[n]
		if !ok {
			return fmt.Errorf("makepkg didn't build %s", n)
		}
		files = append(files, f)
	}
	requireExactVer := t.autoApproved || !check.HasPkgverFunc(t.snap.Files["PKGBUILD"])
	if err := verifyBuiltPackages(ctx, t.base, t.names, files, t.snap, requireExactVer); err != nil {
		return err
	}
	if err := a.installBuiltAUR(ctx, opts, t.base, files); err != nil {
		return err
	}
	if t.pendingApproval != nil {
		if err := a.saveApproval(*t.pendingApproval); err != nil {
			return err
		}
		t.pendingApproval = nil
	}

	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return err
	}
	var before []string // the commits this replaces
	today := a.Now().Format(time.DateOnly)
	for _, n := range t.names {
		if in, ok := log.Get(n); ok && in.PkgBase == t.base && in.Commit != t.head {
			before = append(before, in.Commit)
		}
		log.Set(store.Installed{PkgName: n, PkgBase: t.base, Commit: t.head, Version: version, Date: today})
	}
	if err := log.Save(); err != nil {
		return err
	}
	os.Remove(filepath.Join(a.paths.hints, t.base))
	a.cleanUp(ctx, opts, t, dirs, before)
	return nil
}

func acquireBuildLock(cacheDir, base string) (*flock.Lock, error) {
	lockPath := filepath.Join(cacheDir, "locks", base+".lock")
	lock, err := flock.Acquire(lockPath)
	if err != nil {
		if errors.Is(err, flock.ErrBusy) {
			return nil, fmt.Errorf("another aurlock build of %s is already running", base)
		}
		return nil, fmt.Errorf("lock %s: %w", base, err)
	}
	return lock, nil
}

// verifyBuiltPackages inspects every built .pkg.tar.* archive before pacman -U
// and verifies:
//  1. Each archive is a regular file (never a symlink) containing exactly one
//     regular canonical .PKGINFO whose pkgname (and pkgbase if present) matches
//     the expected split package rather than trusting only the filename, and
//     whose pkgver matches .SRCINFO when requireExactVer is true (always for
//     auto-approved and static builds; relaxed for manual pkgver() VCS builds).
//  2. Its canonical .INSTALL entry (which pacman runs as root) matches the
//     exact approved script bytes declared in .SRCINFO for that verified
//     pkgname (or is absent when .SRCINFO declares no install script).
//
// Running this unconditionally on every build covers initial auto-approvals,
// reused or synced auto-approvals on other machines, and manual builds alike.
func verifyBuiltPackages(ctx context.Context, base string, names, files []string, snap *check.Snapshot, requireExactVer bool) error {
	if snap == nil || snap.SRCINFO == nil {
		return errors.New("missing snapshot for built package verification")
	}
	if len(files) != len(names) {
		return fmt.Errorf("verify built packages: file count %d != package count %d", len(files), len(names))
	}
	if rawSI, ok := snap.Files[".SRCINFO"]; ok {
		if err := validateSRCINFOInstallDecls(rawSI); err != nil {
			return err
		}
	}
	if len(snap.SRCINFO.Base["install"]) > 1 {
		return fmt.Errorf("built package %s: multiple base install entries in .SRCINFO", base)
	}
	for _, p := range snap.SRCINFO.Packages {
		if len(p.Fields["install"]) > 1 {
			return fmt.Errorf("built package %s: multiple install entries in .SRCINFO", p.Name)
		}
	}
	expectedForPkg := func(pkgName string) (string, bool) {
		for _, p := range snap.SRCINFO.Packages {
			if p.Name == pkgName {
				if vals, has := p.Fields["install"]; has {
					if len(vals) == 1 && vals[0] != "" {
						return vals[0], true
					}
					return "", false
				}
				break
			}
		}
		if vals := snap.SRCINFO.Base["install"]; len(vals) == 1 && vals[0] != "" {
			return vals[0], true
		}
		return "", false
	}

	checkRegularArchiveEntry := func(pkgPath, pkgName, entry, label string) error {
		metaCmd := exec.CommandContext(ctx, "bsdtar", "-tvf", pkgPath, "--", entry)
		metaOut, err := metaCmd.Output()
		if err != nil {
			return fmt.Errorf("verify %s in %s: bsdtar -tvf failed: %w", label, pkgName, err)
		}
		metaLines := strings.Split(strings.TrimSpace(string(metaOut)), "\n")
		if len(metaLines) != 1 || !strings.HasPrefix(metaLines[0], "-") {
			return fmt.Errorf("built package %s %s is not a regular file", pkgName, label)
		}
		return nil
	}

	for i, pkgPath := range files {
		wantPkg := names[i]
		fi, err := os.Lstat(pkgPath)
		if err != nil {
			return fmt.Errorf("verify built package %s: %w", wantPkg, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("verify built package %s: archive is not a regular file", wantPkg)
		}
		listCmd := exec.CommandContext(ctx, "bsdtar", "-tf", pkgPath)
		listOut, err := listCmd.Output()
		if err != nil {
			return fmt.Errorf("verify built package %s: bsdtar -tf failed: %w", wantPkg, err)
		}
		var pkginfoEntry, installEntry string
		pkginfoCount, installCount := 0, 0
		for _, raw := range strings.Split(string(listOut), "\n") {
			entry := strings.TrimRight(raw, "\r")
			if entry == "" {
				continue
			}
			norm := path.Clean(strings.TrimPrefix(entry, "/"))
			switch {
			case entry == ".PKGINFO":
				pkginfoEntry = entry
				pkginfoCount++
			case norm == ".PKGINFO":
				return fmt.Errorf("built package %s has non-canonical .PKGINFO entry %q", wantPkg, entry)
			case entry == ".INSTALL":
				installEntry = entry
				installCount++
			case norm == ".INSTALL":
				return fmt.Errorf("built package %s has non-canonical .INSTALL entry %q", wantPkg, entry)
			}
		}
		if pkginfoCount == 0 {
			return fmt.Errorf("built package %s missing .PKGINFO", wantPkg)
		}
		if pkginfoCount > 1 {
			return fmt.Errorf("built package %s has duplicate .PKGINFO archive entries", wantPkg)
		}
		if err := checkRegularArchiveEntry(pkgPath, wantPkg, pkginfoEntry, ".PKGINFO"); err != nil {
			return err
		}
		pkginfoBytes, err := exec.CommandContext(ctx, "bsdtar", "-xOf", pkgPath, "--", pkginfoEntry).Output()
		if err != nil {
			return fmt.Errorf("verify .PKGINFO in %s: bsdtar extract failed: %w", wantPkg, err)
		}
		gotPkgName, gotPkgBase, hasBase, gotPkgVer, err := parsePKGINFOMeta(string(pkginfoBytes))
		if err != nil {
			return fmt.Errorf("verify .PKGINFO in %s: %w", wantPkg, err)
		}
		if gotPkgName != wantPkg {
			return fmt.Errorf("built package %s has .PKGINFO pkgname %q (want %q)", filepath.Base(pkgPath), gotPkgName, wantPkg)
		}
		if base != "" && hasBase && gotPkgBase != base {
			return fmt.Errorf("built package %s has .PKGINFO pkgbase %q (want %q)", wantPkg, gotPkgBase, base)
		}
		if requireExactVer {
			if wantVer := snap.SRCINFO.Version(); wantVer != "" && gotPkgVer != wantVer {
				return fmt.Errorf("built package %s has .PKGINFO pkgver %q (want %q)", wantPkg, gotPkgVer, wantVer)
			}
		}

		if installCount > 1 {
			return fmt.Errorf("verify .INSTALL in %s: duplicate .INSTALL archive entries", gotPkgName)
		}
		wantName, wantInstall := expectedForPkg(gotPkgName)
		if !wantInstall {
			if installCount > 0 {
				return fmt.Errorf("built package %s unexpectedly contains .INSTALL script", gotPkgName)
			}
			continue
		}
		if strings.HasPrefix(wantName, "/") {
			return fmt.Errorf("built package %s: invalid absolute install script path %q", gotPkgName, wantName)
		}
		wantKey := path.Clean(strings.TrimPrefix(wantName, "./"))
		if wantKey == "." || wantKey == ".." || strings.HasPrefix(wantKey, "../") {
			return fmt.Errorf("built package %s: invalid install script path %q", gotPkgName, wantName)
		}
		wantBytes, ok := snap.Files[wantKey]
		if !ok {
			return fmt.Errorf("built package %s: approved install script %q missing from snapshot", gotPkgName, wantName)
		}
		if installCount == 0 {
			return fmt.Errorf("built package %s missing expected .INSTALL script %q", gotPkgName, wantName)
		}
		if err := checkRegularArchiveEntry(pkgPath, gotPkgName, installEntry, ".INSTALL"); err != nil {
			return err
		}
		extCmd := exec.CommandContext(ctx, "bsdtar", "-xOf", pkgPath, "--", installEntry)
		gotBytes, err := extCmd.Output()
		if err != nil {
			return fmt.Errorf("verify .INSTALL in %s: bsdtar extract failed: %w", gotPkgName, err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			return fmt.Errorf("built package %s .INSTALL bytes differ from approved %q", gotPkgName, wantName)
		}
	}
	return nil
}

func validateSRCINFOInstallDecls(raw []byte) error {
	section := "pkgbase"
	counts := map[string]int{}
	for _, r := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(strings.TrimRight(r, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key, val := strings.TrimSpace(k), strings.TrimSpace(v)
		switch key {
		case "pkgbase":
			section = "pkgbase:" + val
		case "pkgname":
			section = "pkgname:" + val
		case "install":
			counts[section]++
			if counts[section] > 1 {
				return fmt.Errorf(".SRCINFO %s declares install more than once", section)
			}
		}
	}
	return nil
}

func parsePKGINFOMeta(text string) (pkgName, pkgBase string, hasBase bool, pkgVer string, err error) {
	nameCount, baseCount, verCount := 0, 0, 0
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch key {
		case "pkgname":
			nameCount++
			pkgName = val
		case "pkgbase":
			baseCount++
			hasBase = true
			pkgBase = val
		case "pkgver":
			verCount++
			pkgVer = val
		}
	}
	if nameCount != 1 || pkgName == "" {
		return "", "", false, "", fmt.Errorf("expected exactly one non-empty pkgname (got %d)", nameCount)
	}
	if baseCount > 1 {
		return "", "", false, "", fmt.Errorf("duplicate pkgbase entries (%d)", baseCount)
	}
	if hasBase && pkgBase == "" {
		return "", "", false, "", errors.New("empty pkgbase entry")
	}
	if verCount != 1 || pkgVer == "" {
		return "", "", false, "", fmt.Errorf("expected exactly one non-empty pkgver (got %d)", verCount)
	}
	return pkgName, pkgBase, hasBase, pkgVer, nil
}
