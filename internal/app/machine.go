package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/check"
	"github.com/grunclepug/aurlock/internal/prompt"
	"github.com/grunclepug/aurlock/internal/store"
	"github.com/grunclepug/rig/flexflag"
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
	PkgBase         string     `json:"pkgbase"`
	Names           []string   `json:"names"`
	OldVersion      string     `json:"old_version,omitempty"`
	NewVersion      string     `json:"new_version"`
	Commit          string     `json:"commit"`
	Maintainer      string     `json:"maintainer,omitempty"`
	Flags           []flagJSON `json:"flags,omitempty"`
	Notes           []string   `json:"notes,omitempty"`
	CleanBump       bool       `json:"clean_bump"`
	CleanBumpReason string     `json:"clean_bump_reason,omitempty"`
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
	CleanBumpReason string     `json:"clean_bump_reason,omitempty"`
}

type outdatedJSONReport struct {
	SchemaVersion     int               `json:"schema_version"`
	Packages          []outdatedPkgJSON `json:"packages"`
	UntrackedAURCount int               `json:"untracked_aur_count"`
}

type diffJSONReport struct {
	SchemaVersion   int        `json:"schema_version"`
	PkgBase         string     `json:"pkgbase"`
	Commit          string     `json:"commit"`
	Head            string     `json:"head"`
	IsHead          bool       `json:"is_head"`
	OldVersion      string     `json:"old_version,omitempty"`
	NewVersion      string     `json:"new_version"`
	Maintainer      string     `json:"maintainer,omitempty"`
	OldMaintainer   string     `json:"old_maintainer,omitempty"`
	Approved        bool       `json:"approved"`
	Flags           []flagJSON `json:"flags,omitempty"`
	Notes           []string   `json:"notes,omitempty"`
	CleanBump       bool       `json:"clean_bump"`
	CleanBumpReason string     `json:"clean_bump_reason,omitempty"`
	Diff            string     `json:"diff"`
	Truncated       bool       `json:"truncated"`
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
	fs := newFlagSet("upgrade")
	var opts options
	fs.BoolVar(&opts.jsonOut, "json", false, "emit structured JSON report on stdout (progress on stderr)")
	fs.BoolVar(&opts.nonInteractive, "non-interactive", false, "never prompt stdin; skip unapproved updates")
	fs.BoolVar(&opts.approveClean, "approve-clean", false, "with --non-interactive, auto-approve strict offline ancestor version bumps")
	fs.BoolVar(&opts.tendHelper, "tend-helper", false, "auto-select /usr/local/bin/tend or /usr/bin/tend for tend exec-system")
	fs.StringVar(&opts.tendBin, "tend-bin", "", "delegate root pacman calls to allowlisted `path` (/usr/bin/tend or /usr/local/bin/tend)")
	fs.BoolVar(&opts.removemake, "removemake", false, "remove make dependencies installed for the build")
	fs.StringVar(&opts.onlyBase, "only", "", "restrict upgrade to one `pkgbase`")
	fs.StringVar(&opts.pinCommit, "commit", "", "require AUR HEAD to match exact `sha` (requires --only)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock upgrade [flags]", "Upgrade installed AUR packages with a newer AUR commit or approval.", fs)
			return exitOK
		}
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
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.upgrade(ctx, opts)
}

func (a *app) outdatedCmd(ctx context.Context, args []string) int {
	fs := newFlagSet("outdated")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report with flags and clean_bump status")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock outdated [--json]", "List installed packages whose AUR commit differs from the installed one.\nExit 1 if any (text mode), 0 if none, 2 on error.", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("outdated: %w", err))
	}
	if fs.NArg() > 0 {
		return a.fail(errors.New("outdated takes no positional arguments"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.outdated(ctx, jsonOut)
}

func firstWorkerErr(parentCtx context.Context, errs []error) error {
	var fallback error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if fallback == nil {
			fallback = err
		}
		if parentCtx.Err() != nil || !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return fallback
}

func (a *app) fetchHeadsParallel(ctx context.Context, bases []string) (map[string]string, map[string]error, error) {
	if len(bases) == 0 {
		return map[string]string{}, map[string]error{}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	const maxWorkers = 8
	workers := min(maxWorkers, len(bases))
	jobs := make(chan int, len(bases))
	headsSlice := make([]string, len(bases))
	noHeadErrs := make([]error, len(bases))
	errs := make([]error, len(bases))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if workCtx.Err() != nil {
					return
				}
				head, err := aur.RemoteHead(workCtx, aur.RepoURL(a.AURURL, bases[idx]))
				if err != nil {
					// Record empty/deleted repos per base without aborting the batch
					// so outdated can skip packages absent from RPC just like upgrade.
					if errors.Is(err, aur.ErrNoHead) {
						noHeadErrs[idx] = err
						continue
					}
					errs[idx] = err
					cancel()
					return
				}
				headsSlice[idx] = head
			}
		}()
	}
	for i := range bases {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	if err := firstWorkerErr(ctx, errs); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	heads := make(map[string]string, len(bases))
	missingHeads := make(map[string]error)
	for i, base := range bases {
		if noHeadErrs[i] != nil {
			missingHeads[base] = noHeadErrs[i]
			continue
		}
		heads[base] = headsSlice[i]
	}
	return heads, missingHeads, nil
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
	seenName := map[string]bool{}
	for _, in := range installed {
		names = append(names, in.PkgName)
		seenName[in.PkgName] = true
		if !seenBase[in.PkgBase] {
			seenBase[in.PkgBase] = true
			bases = append(bases, in.PkgBase)
		}
	}

	// Collect untracked foreign candidates locally so tracked and untracked
	// package names are queried in a single batched RPC call, overlapped with
	// RemoteHead discovery.
	foreign, local, uNames, uLookup, uErr := a.untrackedCandidates(ctx)
	if uErr != nil {
		a.warnf("can't list untracked packages: %v", uErr)
		uLookup = nil
	}
	allInfoNames := make([]string, 0, len(names)+len(uLookup))
	allInfoNames = append(allInfoNames, names...)
	for _, u := range uLookup {
		if !seenName[u] {
			seenName[u] = true
			allInfoNames = append(allInfoNames, u)
		}
	}

	netCtx, netCancel := context.WithCancel(ctx)
	defer netCancel()
	var (
		netWG        sync.WaitGroup
		info         map[string]aur.Package
		rpcErr       error
		uRPCErr      error
		heads        map[string]string
		missingHeads map[string]error
		headsErr     error
	)
	netWG.Add(2)
	go func() {
		defer netWG.Done()
		switch {
		case len(allInfoNames) == 0:
			info = map[string]aur.Package{}
		case len(names) == 0:
			// Only untracked lookups exist: keep RPC failure warning-only.
			info, uRPCErr = a.rpc.Info(netCtx, allInfoNames)
		default:
			info, rpcErr = a.rpc.Info(netCtx, allInfoNames)
			if rpcErr != nil && len(uLookup) > 0 && netCtx.Err() == nil {
				// Preserve warning-only semantics for untracked lookup failures
				// by retrying tracked names alone if the combined RPC failed.
				if retryInfo, rerr := a.rpc.Info(netCtx, names); rerr == nil {
					info = retryInfo
					uRPCErr = rpcErr
					rpcErr = nil
				}
			}
			if rpcErr != nil {
				netCancel()
			}
		}
	}()
	go func() {
		defer netWG.Done()
		heads, missingHeads, headsErr = a.fetchHeadsParallel(netCtx, bases)
		if headsErr != nil {
			netCancel()
		}
	}()
	netWG.Wait()

	// Report RPC errors first (matching historical order), unless RPC only
	// saw context.Canceled because fetchHeadsParallel failed first.
	if rpcErr != nil && !(headsErr != nil && errors.Is(rpcErr, context.Canceled) && ctx.Err() == nil) {
		return a.fail(rpcErr)
	}
	if headsErr != nil {
		return a.fail(headsErr)
	}
	if rpcErr != nil {
		return a.fail(rpcErr)
	}

	// Filter out packages removed from the AUR or reparented to another
	// pkgbase before inspecting remote HEADs, matching aurlock upgrade.
	eligible := make([]store.Installed, 0, len(installed))
	for _, in := range installed {
		p, ok := info[in.PkgName]
		if !ok {
			a.warnf("%s: no longer in the AUR, skipping", in.PkgName)
			continue
		}
		if p.PackageBase != in.PkgBase {
			a.warnf("%s: moved from package base %s to %s, skipping: reinstall it with aurlock install", in.PkgName, in.PkgBase, p.PackageBase)
			continue
		}
		if merr := missingHeads[in.PkgBase]; merr != nil {
			return a.fail(merr)
		}
		if heads[in.PkgBase] == "" {
			return a.fail(fmt.Errorf("%s: %w", aur.RepoURL(a.AURURL, in.PkgBase), aur.ErrNoHead))
		}
		eligible = append(eligible, in)
	}

	untrackedCount := 0
	if uErr == nil {
		if uRPCErr != nil && len(uLookup) > 0 {
			a.warnf("%v", uRPCErr)
		}
		for _, u := range classifyUntracked(foreign, local, uNames, info, uRPCErr) {
			if u.aur != "" && u.aur != unknown {
				untrackedCount++
			}
		}
	}

	if !jsonOut {
		found := false
		for _, in := range eligible {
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
	// (skipping fetch when the local bare mirror is already at RemoteHead) to
	// compute accurate flags and clean_bump status.
	rep := outdatedJSONReport{
		SchemaVersion:     1,
		Packages:          []outdatedPkgJSON{},
		UntrackedAURCount: untrackedCount,
	}
	byBase := map[string]*target{}
	var order []*target
	installedVer := map[string]string{}
	installedCommit := map[string]string{}
	for _, in := range eligible {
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
	for _, in := range eligible {
		if t, ok := byBase[in.PkgBase]; ok {
			t.addInstalledVersion(in.Version, live[in.PkgName])
		}
	}
	if len(order) > 0 {
		const maxEvalWorkers = 4
		workers := min(maxEvalWorkers, len(order))
		jobs := make(chan int, len(order))
		items := make([]outdatedPkgJSON, len(order))
		include := make([]bool, len(order))
		evalErrs := make([]error, len(order))
		evalCtx, evalCancel := context.WithCancel(ctx)
		defer evalCancel()

		var evalWG sync.WaitGroup
		for range workers {
			evalWG.Add(1)
			go func() {
				defer evalWG.Done()
				for idx := range jobs {
					if evalCtx.Err() != nil {
						return
					}
					t := order[idx]
					repo, head, err := aur.SyncIfNeeded(evalCtx, filepath.Join(a.paths.cache, "repos", t.base+".git"), aur.RepoURL(a.AURURL, t.base), heads[t.base])
					if err != nil {
						evalErrs[idx] = err
						evalCancel()
						return
					}
					t.repo = repo
					t.head = head
					// If remote HEAD moved back to the installed commit between
					// ls-remote and fetch, omit it from outdated.
					if t.head == installedCommit[t.base] {
						continue
					}
					if t.snap, err = snapshot(evalCtx, t.repo, t.head); err != nil {
						evalErrs[idx] = err
						evalCancel()
						return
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
						ev, err := a.evaluateTarget(evalCtx, t, approvals)
						if err != nil {
							evalErrs[idx] = err
							evalCancel()
							return
						}
						item.Flags = flagsToJSON(ev.flags)
						item.Notes = ev.notes
						item.CleanBump = ev.cleanBump
						item.CleanBumpReason = ev.cleanBumpReason
					}
					items[idx] = item
					include[idx] = true
				}
			}()
		}
		for i := range order {
			jobs <- i
		}
		close(jobs)
		evalWG.Wait()

		if err := firstWorkerErr(ctx, evalErrs); err != nil {
			return a.fail(err)
		}
		if err := ctx.Err(); err != nil {
			return a.fail(err)
		}
		for i, ok := range include {
			if ok {
				rep.Packages = append(rep.Packages, items[i])
			}
		}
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
	repo, head, err := aur.Sync(ctx, filepath.Join(a.paths.cache, "repos", pkgbase+".git"), aur.RepoURL(a.AURURL, pkgbase))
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

func (a *app) diffCmd(ctx context.Context, args []string) int {
	fs := newFlagSet("diff")
	var maxBytes int
	var jsonOut bool
	fs.IntVar(&maxBytes, "max-bytes", defaultDiffMaxBytes, "cap diff output size in `bytes`")
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report on stdout")
	pos, err := flexflag.Parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock diff [--max-bytes N] [--json] <pkgbase> <commit>", "Print the diff since the approved commit (or package files for new packages).", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("diff: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock diff [--max-bytes N] [--json] <pkgbase> <commit>"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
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
	approvedAtCommit := ev.approved && ev.ap.Commit == commit
	cleanReason := ev.cleanBumpReason
	if approvedAtCommit {
		cleanReason = ""
	}
	rep := diffJSONReport{
		SchemaVersion:   1,
		PkgBase:         t.base,
		Commit:          commit,
		Head:            head,
		IsHead:          commit == head,
		NewVersion:      t.snap.SRCINFO.Version(),
		Maintainer:      t.rpc.Maintainer,
		Approved:        approvedAtCommit,
		Flags:           flagsToJSON(ev.flags),
		Notes:           ev.notes,
		CleanBump:       ev.cleanBump,
		CleanBumpReason: cleanReason,
		Diff:            diffText,
		Truncated:       truncated,
	}
	if ev.update {
		rep.OldVersion = ev.ap.Version
		rep.OldMaintainer = ev.ap.Maintainer
	}
	return a.writeJSON(rep)
}

func (a *app) adviseCmd(ctx context.Context, args []string) int {
	fs := newFlagSet("advise")
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report on stdout")
	pos, err := flexflag.Parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock advise [--json] <pkgbase> <commit>", "Run the configured AI reviewer non-interactively and print its advice.", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("advise: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock advise [--json] <pkgbase> <commit>"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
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
	fs := newFlagSet("approve")
	var online, jsonOut bool
	fs.BoolVar(&online, "network", false, "grant the build network access for this commit")
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON report on stdout")
	pos, err := flexflag.Parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock approve [--network] [--json] <pkgbase> <commit>", "Verify AUR HEAD matches <commit> and record the approval atomically.", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("approve: %w", err))
	}
	if len(pos) != 2 {
		return a.fail(errors.New("usage: aurlock approve [--network] [--json] <pkgbase> <commit>"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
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
