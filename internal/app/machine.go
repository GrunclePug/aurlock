package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/check"
	"github.com/grunclepug/aurlock/internal/prompt"
	"github.com/grunclepug/aurlock/internal/store"
)

const defaultDiffMaxBytes = 256 << 10

type flagJSON struct {
	Group string `json:"group"`
	Text  string `json:"text"`
	At    string `json:"at,omitempty"`
}

func flagsToJSON(flags []check.Flag) []flagJSON {
	if len(flags) == 0 {
		return nil
	}
	out := make([]flagJSON, 0, len(flags))
	for _, f := range flags {
		out = append(out, flagJSON{Group: string(f.Group), Text: f.Text, At: f.At})
	}
	return out
}

type upgradedPkgJSON struct {
	PkgBase    string   `json:"pkgbase"`
	Names      []string `json:"names"`
	OldVersion string   `json:"old_version,omitempty"`
	NewVersion string   `json:"new_version"`
	Commit     string   `json:"commit"`
}

type pendingApprovalJSON struct {
	PkgBase    string     `json:"pkgbase"`
	Names      []string   `json:"names"`
	OldVersion string     `json:"old_version,omitempty"`
	NewVersion string     `json:"new_version"`
	Commit     string     `json:"commit"`
	Maintainer string     `json:"maintainer,omitempty"`
	Flags      []flagJSON `json:"flags,omitempty"`
	Notes      []string   `json:"notes,omitempty"`
	CleanBump  bool       `json:"clean_bump"`
}

type upgradeFailureJSON struct {
	PkgBase string   `json:"pkgbase"`
	Names   []string `json:"names,omitempty"`
	Commit  string   `json:"commit,omitempty"`
	Error   string   `json:"error"`
}

type upgradeJSONReport struct {
	SchemaVersion int                   `json:"schema_version"`
	Upgraded      []upgradedPkgJSON     `json:"upgraded,omitempty"`
	AutoApproved  []upgradedPkgJSON     `json:"auto_approved,omitempty"`
	NeedsApproval []pendingApprovalJSON `json:"needs_approval,omitempty"`
	UpToDate      []string              `json:"up_to_date,omitempty"`
	Failed        []upgradeFailureJSON  `json:"failed,omitempty"`
}

type outdatedPkgJSON struct {
	PkgBase         string     `json:"pkgbase"`
	Names           []string   `json:"names"`
	InstalledVer    string     `json:"installed_version"`
	AURVer          string     `json:"aur_version"`
	InstalledCommit string     `json:"installed_commit"`
	AURCommit       string     `json:"aur_commit"`
	Approved        bool       `json:"approved"`
	Maintainer      string     `json:"maintainer,omitempty"`
	Flags           []flagJSON `json:"flags,omitempty"`
	Notes           []string   `json:"notes,omitempty"`
	CleanBump       bool       `json:"clean_bump"`
}

type outdatedJSONReport struct {
	SchemaVersion     int               `json:"schema_version"`
	Packages          []outdatedPkgJSON `json:"packages"`
	UntrackedAURCount int               `json:"untracked_aur_count"`
}

type diffJSONReport struct {
	SchemaVersion int        `json:"schema_version"`
	PkgBase       string     `json:"pkgbase"`
	Commit        string     `json:"commit"`
	Head          string     `json:"head"`
	IsHead        bool       `json:"is_head"`
	OldVersion    string     `json:"old_version,omitempty"`
	NewVersion    string     `json:"new_version"`
	Maintainer    string     `json:"maintainer,omitempty"`
	OldMaintainer string     `json:"old_maintainer,omitempty"`
	Approved      bool       `json:"approved"`
	Flags         []flagJSON `json:"flags,omitempty"`
	Notes         []string   `json:"notes,omitempty"`
	CleanBump     bool       `json:"clean_bump"`
	Diff          string     `json:"diff"`
	Truncated     bool       `json:"truncated"`
}

type adviseJSONReport struct {
	SchemaVersion int        `json:"schema_version"`
	PkgBase       string     `json:"pkgbase"`
	Commit        string     `json:"commit"`
	Command       string     `json:"command"`
	Advice        string     `json:"advice"`
	Flags         []flagJSON `json:"flags,omitempty"`
}

type approveJSONReport struct {
	SchemaVersion int    `json:"schema_version"`
	PkgBase       string `json:"pkgbase"`
	Commit        string `json:"commit"`
	Version       string `json:"version"`
	Maintainer    string `json:"maintainer"`
	Date          string `json:"date"`
	Online        bool   `json:"online"`
}

func (a *app) writeJSON(v any) int {
	enc := json.NewEncoder(a.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return a.fail(err)
	}
	return exitOK
}

func (a *app) upgradeCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts options
	fs.BoolVar(&opts.jsonOut, "json", false, "")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "")
	fs.BoolVar(&opts.approveClean, "approve-clean", false, "")
	fs.BoolVar(&opts.tendHelper, "tend-helper", false, "")
	fs.StringVar(&opts.tendBin, "tend-bin", "", "")
	fs.BoolVar(&opts.removemake, "removemake", false, "")
	fs.StringVar(&opts.onlyBase, "only", "", "")
	fs.StringVar(&opts.pinCommit, "commit", "", "")
	if err := fs.Parse(args); err != nil {
		return a.fail(fmt.Errorf("upgrade: %w", err))
	}
	if fs.NArg() > 0 {
		return a.fail(errors.New("upgrade takes no positional arguments"))
	}
	if opts.onlyBase != "" && !store.ValidName(opts.onlyBase) {
		return a.fail(fmt.Errorf("upgrade: invalid --only package base %q", opts.onlyBase))
	}
	if opts.pinCommit != "" && !store.ValidCommit(opts.pinCommit) {
		return a.fail(fmt.Errorf("upgrade: invalid --commit %q", opts.pinCommit))
	}
	if opts.pinCommit != "" && opts.onlyBase == "" {
		return a.fail(errors.New("upgrade: --commit requires --only <pkgbase>"))
	}
	if opts.approveClean && !opts.nonInteractive {
		return a.fail(errors.New("upgrade: --approve-clean requires --non-interactive"))
	}
	tendBinSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tend-bin" {
			tendBinSet = true
		}
	})
	if tendBinSet || opts.tendBin != "" {
		if !isAllowedTendBin(opts.tendBin) {
			return a.fail(fmt.Errorf("upgrade: --tend-bin must be /usr/bin/tend or /usr/local/bin/tend (got %q)", opts.tendBin))
		}
		opts.tendHelper = true
	}
	return a.upgrade(ctx, opts)
}

func (a *app) outdatedCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("outdated", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "")
	if err := fs.Parse(args); err != nil {
		return a.fail(fmt.Errorf("outdated: %w", err))
	}
	if fs.NArg() > 0 {
		return a.fail(errors.New("outdated takes no positional arguments"))
	}
	return a.outdated(ctx, jsonOut)
}

func (a *app) fetchHeadsParallel(ctx context.Context, bases []string) (map[string]string, error) {
	if len(bases) == 0 {
		return map[string]string{}, nil
	}
	type res struct {
		base string
		head string
		err  error
	}
	const maxWorkers = 4
	workers := min(maxWorkers, len(bases))
	jobs := make(chan string, len(bases))
	results := make(chan res, len(bases))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for base := range jobs {
				if ctx.Err() != nil {
					return
				}
				head, err := aur.RemoteHead(ctx, aur.RepoURL(a.AURURL, base))
				results <- res{base: base, head: head, err: err}
			}
		}()
	}
	for _, b := range bases {
		jobs <- b
	}
	close(jobs)
	wg.Wait()
	close(results)

	heads := make(map[string]string, len(bases))
	for r := range results {
		if r.err != nil {
			return nil, r.err
		}
		heads[r.base] = r.head
	}
	return heads, nil
}

func (a *app) outdated(ctx context.Context, jsonOut bool) int {
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}
	installed, live, err := a.installedHereWithLive(ctx)
	if err != nil {
		return a.fail(err)
	}
	var names, bases []string
	seenBase := map[string]bool{}
	for _, in := range installed {
		names = append(names, in.PkgName)
		if !seenBase[in.PkgBase] {
			seenBase[in.PkgBase] = true
			bases = append(bases, in.PkgBase)
		}
	}
	info, err := a.rpc.Info(ctx, names)
	if err != nil {
		return a.fail(err)
	}
	heads, err := a.fetchHeadsParallel(ctx, bases)
	if err != nil {
		return a.fail(err)
	}

	untrackedCount := 0
	if untracked, err := a.untracked(ctx); err != nil {
		a.warnf("can't list untracked packages: %v", err)
	} else {
		for _, u := range untracked {
			if u.aur != "" && u.aur != unknown {
				untrackedCount++
			}
		}
	}

	if !jsonOut {
		found := false
		for _, in := range installed {
			head := heads[in.PkgBase]
			if head == in.Commit {
				continue
			}
			found = true
			state := "needs review"
			if ap, ok := approvals.Get(in.PkgBase); ok && ap.Commit == head {
				state = "approved"
			}
			version := "?"
			if p, ok := info[in.PkgName]; ok {
				version = p.Version
			}
			fmt.Fprintf(a.Stdout, "%s %s -> %s (%s)\n", in.PkgName, in.Version, version, state)
		}
		switch {
		case untrackedCount == 1:
			a.warnf("1 untracked AUR package, see aurlock list")
		case untrackedCount > 1:
			a.warnf("%d untracked AUR packages, see aurlock list", untrackedCount)
		}
		if found {
			return exitFail
		}
		return exitOK
	}

	// JSON mode: group outdated packages by pkgbase and sync each outdated mirror
	// to compute accurate flags and clean_bump status.
	rep := outdatedJSONReport{
		SchemaVersion:     1,
		Packages:          []outdatedPkgJSON{},
		UntrackedAURCount: untrackedCount,
	}
	byBase := map[string]*target{}
	var order []*target
	installedVer := map[string]string{}
	installedCommit := map[string]string{}
	for _, in := range installed {
		head := heads[in.PkgBase]
		if head == in.Commit {
			continue
		}
		if t, ok := byBase[in.PkgBase]; ok {
			t.names = append(t.names, in.PkgName)
			t.addInstalledVersion(in.Version, live[in.PkgName])
			continue
		}
		p := info[in.PkgName]
		t := &target{base: in.PkgBase, names: []string{in.PkgName}, rpc: p, oldVersion: in.Version}
		t.addInstalledVersion(in.Version, live[in.PkgName])
		byBase[in.PkgBase] = t
		order = append(order, t)
		installedVer[in.PkgBase] = in.Version
		installedCommit[in.PkgBase] = in.Commit
	}
	// Also include installed/live versions from sibling subpackages of any outdated base.
	for _, in := range installed {
		if t, ok := byBase[in.PkgBase]; ok {
			t.addInstalledVersion(in.Version, live[in.PkgName])
		}
	}
	for _, t := range order {
		repo, err := aur.Sync(ctx, filepath.Join(a.paths.cache, "repos", t.base+".git"), aur.RepoURL(a.AURURL, t.base))
		if err != nil {
			return a.fail(err)
		}
		t.repo = repo
		if t.head, err = repo.Head(ctx); err != nil {
			return a.fail(err)
		}
		if t.snap, err = snapshot(ctx, t.repo, t.head); err != nil {
			return a.fail(err)
		}
		ap, approved := approvals.Get(t.base)
		isApprovedAtHead := approved && ap.Commit == t.head
		item := outdatedPkgJSON{
			PkgBase:         t.base,
			Names:           t.names,
			InstalledVer:    installedVer[t.base],
			AURVer:          t.snap.SRCINFO.Version(),
			InstalledCommit: installedCommit[t.base],
			AURCommit:       t.head,
			Approved:        isApprovedAtHead,
			Maintainer:      t.rpc.Maintainer,
		}
		if !isApprovedAtHead {
			ev, err := a.evaluateTarget(ctx, t, approvals)
			if err != nil {
				return a.fail(err)
			}
			item.Flags = flagsToJSON(ev.flags)
			item.Notes = ev.notes
			item.CleanBump = ev.cleanBump
		}
		rep.Packages = append(rep.Packages, item)
	}
	return a.writeJSON(rep)
}

func (a *app) syncTargetForCommit(ctx context.Context, pkgbase, commit string) (*target, string, error) {
	if !store.ValidName(pkgbase) {
		return nil, "", fmt.Errorf("invalid package base %q", pkgbase)
	}
	if !store.ValidCommit(commit) {
		return nil, "", fmt.Errorf("invalid commit %q", commit)
	}
	repo, err := aur.Sync(ctx, filepath.Join(a.paths.cache, "repos", pkgbase+".git"), aur.RepoURL(a.AURURL, pkgbase))
	if err != nil {
		return nil, "", err
	}
	head, err := repo.Head(ctx)
	if err != nil {
		return nil, "", err
	}
	if !repo.HasCommit(ctx, commit) {
		return nil, head, fmt.Errorf("%s: commit %s not found in AUR repo", pkgbase, short(commit))
	}
	snap, err := snapshot(ctx, repo, commit)
	if err != nil {
		return nil, head, err
	}
	names := snap.SRCINFO.Names()
	info, err := a.rpc.Info(ctx, names)
	if err != nil {
		return nil, head, err
	}
	var rpcPkg aur.Package
	for _, n := range names {
		if p, ok := info[n]; ok {
			rpcPkg = p
			break
		}
	}
	t := &target{
		base:  pkgbase,
		names: names,
		rpc:   rpcPkg,
		repo:  repo,
		head:  commit,
		snap:  snap,
	}
	return t, head, nil
}

// parseFlexible parses flags appearing before OR after positional arguments,
// stopping flag scanning at "--".
func parseFlexible(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	cur := args
	for len(cur) > 0 {
		if err := fs.Parse(cur); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			break
		}
		// If "--" stopped parsing, everything remaining is strictly positional.
		if len(cur)-len(rest) > 0 && cur[len(cur)-len(rest)-1] == "--" {
			pos = append(pos, rest...)
			break
		}
		pos = append(pos, rest[0])
		cur = rest[1:]
	}
	return pos, nil
}

func (a *app) diffCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var maxBytes int
	var jsonOut bool
	fs.IntVar(&maxBytes, "max-bytes", defaultDiffMaxBytes, "")
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return a.fail(fmt.Errorf("diff: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock diff [--max-bytes N] [--json] <pkgbase> <commit>"))
	}
	if maxBytes <= 0 {
		maxBytes = defaultDiffMaxBytes
	}
	pkgbase, commit := pos[0], pos[1]
	t, head, err := a.syncTargetForCommit(ctx, pkgbase, commit)
	if err != nil {
		return a.fail(err)
	}
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}
	ev, err := a.evaluateTarget(ctx, t, approvals)
	if err != nil {
		return a.fail(err)
	}

	var diffText string
	truncated := false
	if ev.update {
		diffText, err = t.repo.DiffText(ctx, ev.ap.Commit, commit)
		if err != nil {
			return a.fail(err)
		}
		// Mark truncated if git emitted a binary patch or either the old or new
		// changed file is binary/oversized so callers never approve unseen content.
		if strings.Contains(diffText, "Binary files ") || strings.Contains(diffText, "GIT binary patch") {
			truncated = true
		}
		for f, d := range ev.input.Diffs {
			if d.Binary {
				truncated = true
				break
			}
			if data, ok := t.snap.Files[f]; ok {
				if len(data) > maxShown || bytes.IndexByte(data, 0) >= 0 {
					truncated = true
					break
				}
			}
			if ev.input.Old != nil {
				if data, ok := ev.input.Old.Files[f]; ok {
					if len(data) > maxShown || bytes.IndexByte(data, 0) >= 0 {
						truncated = true
						break
					}
				}
			}
		}
	} else {
		diffText, truncated = reviewTextInfo(t.snap)
	}
	if len(diffText) > maxBytes {
		diffText = diffText[:maxBytes] + "\n[truncated by aurlock]\n"
		truncated = true
	}

	if !jsonOut {
		fmt.Fprint(a.Stdout, diffText)
		return exitOK
	}
	rep := diffJSONReport{
		SchemaVersion: 1,
		PkgBase:       t.base,
		Commit:        commit,
		Head:          head,
		IsHead:        commit == head,
		NewVersion:    t.snap.SRCINFO.Version(),
		Maintainer:    t.rpc.Maintainer,
		Approved:      ev.approved && ev.ap.Commit == commit,
		Flags:         flagsToJSON(ev.flags),
		Notes:         ev.notes,
		CleanBump:     ev.cleanBump,
		Diff:          diffText,
		Truncated:     truncated,
	}
	if ev.update {
		rep.OldVersion = ev.ap.Version
		rep.OldMaintainer = ev.ap.Maintainer
	}
	return a.writeJSON(rep)
}

func (a *app) adviseCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("advise", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return a.fail(fmt.Errorf("advise: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock advise [--json] <pkgbase> <commit>"))
	}
	pkgbase, commit := pos[0], pos[1]
	t, _, err := a.syncTargetForCommit(ctx, pkgbase, commit)
	if err != nil {
		return a.fail(err)
	}
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}
	ev, err := a.evaluateTarget(ctx, t, approvals)
	if err != nil {
		return a.fail(err)
	}
	aiIn, err := a.buildAIInput(ctx, t, ev)
	if err != nil {
		return a.fail(err)
	}
	advice, cmdUsed, err := prompt.AdviseWithFallback(ctx, a.Getenv("AURLOCK_AI"), a.cfg.AICmds, prompt.AIPrompt(aiIn, a.Now()))
	if err != nil {
		return a.fail(err)
	}
	advice = strings.TrimSpace(advice)
	if !jsonOut {
		fmt.Fprintln(a.Stdout, advice)
		return exitOK
	}
	return a.writeJSON(adviseJSONReport{
		SchemaVersion: 1,
		PkgBase:       t.base,
		Commit:        commit,
		Command:       cmdUsed,
		Advice:        advice,
		Flags:         flagsToJSON(ev.flags),
	})
}

func (a *app) approveCmd(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var online, jsonOut bool
	fs.BoolVar(&online, "network", false, "")
	fs.BoolVar(&jsonOut, "json", false, "")
	pos, err := parseFlexible(fs, args)
	if err != nil {
		return a.fail(fmt.Errorf("approve: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock approve [--network] [--json] <pkgbase> <commit>"))
	}
	pkgbase, commit := pos[0], pos[1]
	t, head, err := a.syncTargetForCommit(ctx, pkgbase, commit)
	if err != nil {
		return a.fail(err)
	}
	if head != commit {
		return a.fail(fmt.Errorf("%s: AUR HEAD moved to %s (expected %s)", pkgbase, short(head), short(commit)))
	}
	maintainer := t.rpc.Maintainer
	if maintainer == "" {
		maintainer = "-"
	}
	ap := store.Approval{
		PkgBase:    t.base,
		Commit:     commit,
		Version:    t.snap.SRCINFO.Version(),
		Maintainer: maintainer,
		Date:       a.Now().Format(time.DateOnly),
		Online:     online,
	}
	if err := a.saveApproval(ap); err != nil {
		return a.fail(err)
	}
	if !jsonOut {
		fmt.Fprintf(a.Stdout, "approved %s %s (%s)\n", ap.PkgBase, ap.Version, short(ap.Commit))
		return exitOK
	}
	return a.writeJSON(approveJSONReport{
		SchemaVersion: 1,
		PkgBase:       ap.PkgBase,
		Commit:        ap.Commit,
		Version:       ap.Version,
		Maintainer:    ap.Maintainer,
		Date:          ap.Date,
		Online:        ap.Online,
	})
}
