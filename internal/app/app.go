// Package app is aurlock's command line: the subcommands, the pacman-style
// calls arcus makes, and the install flow that ties the other packages
// together.
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/prompt"
	"github.com/grunclepug/aurlock/internal/store"
	"github.com/grunclepug/rig/flexflag"
	"github.com/grunclepug/rig/xdg"
)

// Env is everything aurlock takes from its surroundings.
type Env struct {
	Args    []string // without the program name
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	TTY     bool // stdin is a terminal
	Getenv  func(string) string
	AURURL  string
	TendBin string // override /usr/local/bin/tend for tests
	Now     func() time.Time
	Version string
}

const (
	exitOK          = 0
	exitFail        = 1
	exitError       = 2
	exitInterrupted = 130
)

const usage = `usage: aurlock <command> [args]

commands:
  install <pkg>...     check, prompt, build and install AUR packages
  upgrade [flags]      upgrade installed packages with a newer AUR commit or approval
  outdated [--json]    list installed packages with a newer AUR commit or approval;
                       exit 1 if any (text mode), 0 if none, 2 on error
  diff <base> <sha>    show diff since approval (or package files for new packages)
  advise <base> <sha>  ask the configured AI reviewer for a second opinion
  approve <base> <sha> record an approval for the fetched AUR HEAD commit
  list                 approvals, and what's installed here
  forget <pkg>...      drop approvals (doesn't uninstall)
  clean                delete what the cache holds and nothing needs, after asking
  --version            print the version

Run "aurlock <command> --help" for command flags and details.

pacman-style calls, for arcus:
  aurlock --removemake -S --needed [--noconfirm] <pkg>...
  aurlock -R... [--noconfirm] <pkg>...   (runs sudo pacman)
  aurlock -D --asdeps <pkg>...           (runs sudo pacman)
`

type app struct {
	Env
	in    *prompt.Input
	paths paths
	cfg   store.Config
	rpc   *aur.Client
	arch  string
}

type paths struct {
	approved  string
	config    string // optional user config (~/.config/aurlock/config.toml)
	local     string // packages built locally, not from the AUR
	installed string
	hints     string // packages whose offline build looked like a network failure
	refused   string // commits whose second opinion was not an OK
	cache     string
}

func newPaths(getenv func(string) string) (paths, error) {
	r := xdg.Resolver{Getenv: getenv}
	config, err := r.ConfigDir("aurlock")
	if err != nil {
		return paths{}, err
	}
	state, err := r.StateDir("aurlock")
	if err != nil {
		return paths{}, err
	}
	cache, err := r.CacheDir("aurlock")
	if err != nil {
		return paths{}, err
	}
	return paths{
		approved:  filepath.Join(config, "approved"),
		config:    filepath.Join(config, "config.toml"),
		local:     filepath.Join(config, "local"),
		installed: filepath.Join(state, "installed"),
		hints:     filepath.Join(state, "needs-network"),
		refused:   filepath.Join(state, "refused"),
		cache:     cache,
	}, nil
}

func (a *app) initState() error {
	var err error
	if a.paths, err = newPaths(a.Getenv); err != nil {
		return err
	}
	if a.cfg, err = store.LoadConfig(a.paths.config, a.warnf); err != nil {
		return err
	}
	a.warnConflicts()
	return nil
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

func writeSubcommandUsage(w io.Writer, synopsis, summary string, fs *flag.FlagSet) {
	fmt.Fprintf(w, "usage: %s\n", synopsis)
	if summary != "" {
		fmt.Fprintf(w, "\n%s\n", summary)
	}
	var flags []*flag.Flag
	fs.VisitAll(func(f *flag.Flag) {
		flags = append(flags, f)
	})
	if len(flags) == 0 {
		return
	}
	fmt.Fprintln(w, "\nflags:")
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	for _, f := range flags {
		prefix := "--"
		if len(f.Name) == 1 {
			prefix = "-"
		}
		argName, desc := flag.UnquoteUsage(f)
		spec := prefix + f.Name
		if argName != "" {
			spec += " " + argName
		}
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" {
			desc = fmt.Sprintf("%s (default %s)", desc, f.DefValue)
		}
		fmt.Fprintf(tw, "  %s\t%s\n", spec, desc)
	}
	tw.Flush()
}

func Run(ctx context.Context, env Env) int {
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.AURURL == "" {
		env.AURURL = aur.DefaultURL
	}
	a := &app{Env: env, in: prompt.NewInput(env.Stdin), rpc: aur.NewClient(env.AURURL), arch: archName()}
	args := env.Args
	if len(args) == 0 {
		fmt.Fprint(env.Stderr, usage)
		return exitError
	}
	switch args[0] {
	case "-version", "--version":
		fmt.Fprintln(env.Stdout, "aurlock", env.Version)
		return exitOK
	case "-h", "-help", "--help":
		fmt.Fprint(env.Stdout, usage)
		return exitOK
	case "help":
		if len(args) == 1 {
			fmt.Fprint(env.Stdout, usage)
			return exitOK
		}
		if len(args) == 2 && !strings.HasPrefix(args[1], "-") && args[1] != "help" {
			return a.dispatch(ctx, []string{args[1], "--help"})
		}
		fmt.Fprintf(env.Stderr, "aurlock: unknown help topic %q\n%s", strings.Join(args[1:], " "), usage)
		return exitError
	}
	code := a.dispatch(ctx, args)
	if ctx.Err() != nil {
		fmt.Fprintln(env.Stderr, "\naurlock: interrupted")
		return exitInterrupted
	}
	return code
}

func (a *app) dispatch(ctx context.Context, args []string) int {
	switch args[0] {
	case "install":
		return a.installCmd(ctx, args[1:])
	case "upgrade":
		return a.upgradeCmd(ctx, args[1:])
	case "outdated":
		return a.outdatedCmd(ctx, args[1:])
	case "diff":
		return a.diffCmd(ctx, args[1:])
	case "advise":
		return a.adviseCmd(ctx, args[1:])
	case "approve":
		return a.approveCmd(ctx, args[1:])
	case "list":
		return a.listCmd(ctx, args[1:])
	case "forget":
		return a.forgetCmd(args[1:])
	case "clean":
		return a.cleanCmd(ctx, args[1:])
	}
	if strings.HasPrefix(args[0], "-") {
		return a.pacmanStyle(ctx, args)
	}
	fmt.Fprintf(a.Stderr, "aurlock: unknown command %q\n%s", args[0], usage)
	return exitError
}

func (a *app) installCmd(ctx context.Context, args []string) int {
	fs := newFlagSet("install")
	pos, err := flexflag.Parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock install <pkg>...", "Check, prompt, build and install AUR packages.", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("install: %w", err))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.install(ctx, options{}, pos)
}

func (a *app) listCmd(ctx context.Context, args []string) int {
	fs := newFlagSet("list")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock list", "Print approvals, installed AUR packages, and untracked foreign packages.", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("list: %w", err))
	}
	if fs.NArg() > 0 {
		return a.fail(errors.New("list takes no arguments"))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.list(ctx)
}

func (a *app) forgetCmd(args []string) int {
	fs := newFlagSet("forget")
	pos, err := flexflag.Parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeSubcommandUsage(a.Stdout, "aurlock forget <pkg>...", "Drop approvals by package base or package name (does not uninstall).", fs)
			return exitOK
		}
		return a.fail(fmt.Errorf("forget: %w", err))
	}
	if err := a.initState(); err != nil {
		return a.fail(err)
	}
	return a.forget(pos)
}

func (a *app) msgOut(opts options) io.Writer {
	if opts.jsonOut {
		return a.Stderr
	}
	return a.Stdout
}

func (a *app) fail(err error) int {
	fmt.Fprintf(a.Stderr, "aurlock: %v\n", err)
	return exitError
}

func (a *app) warnf(format string, args ...any) {
	fmt.Fprintf(a.Stderr, "aurlock: "+format+"\n", args...)
}

// warnConflicts warns about Syncthing conflict copies of the approvals,
// which are never merged automatically.
func (a *app) warnConflicts() {
	files, err := store.ConflictFiles(a.paths.approved)
	if err != nil {
		a.warnf("warning: %v", err)
		return
	}
	for _, f := range files {
		a.warnf("warning: approvals conflict %s: merge it into the approvals file by hand and delete it", f)
	}
}

func archName() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "i686"
	}
	return runtime.GOARCH
}

// pacmanStyle handles the yay-style calls arcus makes.
func (a *app) pacmanStyle(ctx context.Context, args []string) int {
	var op string
	for _, arg := range args {
		switch {
		case arg == "-S", strings.HasPrefix(arg, "-R") && !strings.HasPrefix(arg, "--"), strings.HasPrefix(arg, "-D") && !strings.HasPrefix(arg, "--"):
			if op != "" {
				return a.fail(fmt.Errorf("more than one operation: %s and %s", op, arg))
			}
			op = arg
		}
	}
	switch {
	case op == "":
		return a.fail(fmt.Errorf("unsupported arguments: %s", strings.Join(args, " ")))
	case op == "-S":
		var opts options
		var pkgs []string
		for _, arg := range args {
			switch arg {
			case "-S":
			case "--needed":
				opts.needed = true
			case "--noconfirm":
				opts.noconfirm = true
			case "--removemake":
				opts.removemake = true
			default:
				if strings.HasPrefix(arg, "-") {
					return a.fail(fmt.Errorf("unsupported option %s", arg))
				}
				pkgs = append(pkgs, arg)
			}
		}
		if err := a.initState(); err != nil {
			return a.fail(err)
		}
		return a.install(ctx, opts, pkgs)
	case strings.HasPrefix(op, "-R"), strings.HasPrefix(op, "-D"):
		if err := a.initState(); err != nil {
			return a.fail(err)
		}
		if err := a.sudoPacman(ctx, args...); err != nil {
			return a.fail(err)
		}
		if strings.HasPrefix(op, "-R") {
			if err := a.pruneInstalled(ctx); err != nil {
				return a.fail(err)
			}
		}
		return exitOK
	}
	return a.fail(fmt.Errorf("unsupported operation %s", op))
}

// pruneInstalled drops install records of packages no longer installed.
func (a *app) pruneInstalled(ctx context.Context) error {
	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return err
	}
	have, err := pacmanInstalled(ctx)
	if err != nil {
		return err
	}
	changed := false
	for _, in := range log.List() {
		if _, ok := have[in.PkgName]; !ok {
			log.Delete(in.PkgName)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return log.Save()
}

// installedHere returns the install records of packages pacman still has.
func (a *app) installedHere(ctx context.Context) ([]store.Installed, error) {
	out, _, err := a.installedHereWithLive(ctx)
	return out, err
}

// installedHereWithLive returns the install records of packages pacman still
// has along with pacman's live installed version map (pkgname -> version).
func (a *app) installedHereWithLive(ctx context.Context) ([]store.Installed, map[string]string, error) {
	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return nil, nil, err
	}
	have, err := pacmanInstalled(ctx)
	if err != nil {
		return nil, nil, err
	}
	var out []store.Installed
	for _, in := range log.List() {
		if _, ok := have[in.PkgName]; ok {
			out = append(out, in)
		}
	}
	return out, have, nil
}

func short(commit string) string {
	return commit[:min(len(commit), 12)]
}

func (a *app) list(ctx context.Context) int {
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}
	installed, err := a.installedHere(ctx)
	if err != nil {
		return a.fail(err)
	}
	w := a.Stdout
	fmt.Fprintln(w, "approved:")
	list := approvals.List()
	if len(list) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, ap := range list {
		network := ""
		if ap.Online {
			network = "  network"
		}
		fmt.Fprintf(w, "  %s %s  %s  %s %s%s\n", ap.PkgBase, ap.Version, short(ap.Commit), ap.Maintainer, ap.Date, network)
	}
	fmt.Fprintln(w, "installed here:")
	if len(installed) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, in := range installed {
		note := ""
		if ap, ok := approvals.Get(in.PkgBase); !ok {
			note = "  (no approval)"
		} else if ap.Commit != in.Commit {
			note = "  (approved " + ap.Version + ")"
		}
		fmt.Fprintf(w, "  %s %s  %s  %s%s\n", in.PkgName, in.Version, short(in.Commit), in.Date, note)
	}

	untracked, err := a.untracked(ctx)
	if err != nil {
		return a.fail(err)
	}
	if len(untracked) == 0 {
		return exitOK
	}
	fmt.Fprintln(w, "untracked foreign packages (aurlock didn't install these):")
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	var inAUR []string
	for _, u := range untracked {
		where := "not in the AUR"
		switch {
		case u.local:
			where = "local build"
		case u.aur == unknown:
			where = "AUR unreachable"
		case u.aur != "":
			where = "AUR has " + u.aur
			inAUR = append(inAUR, u.name)
		}
		fmt.Fprintf(tw, "  %s %s\t%s\n", u.name, u.version, where)
	}
	tw.Flush()
	if len(inAUR) > 0 {
		fmt.Fprintln(w, "adopt them with: aurlock install <pkg>...")
	}
	return exitOK
}

type untrackedPkg struct {
	name, version string
	aur           string // AUR version, "" if not in the AUR or local
	local         bool   // listed in the local file: never looked up
}

// unknown is the AUR version when the AUR can't be reached.
const unknown = "?"

// untrackedCandidates collects foreign packages aurlock didn't install and
// returns the subset needing AUR RPC lookup (excluding packages listed in local).
func (a *app) untrackedCandidates(ctx context.Context) (foreign map[string]string, local map[string]bool, names, lookup []string, err error) {
	foreign, err = pacmanForeign(ctx)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	local, err = store.LoadLocal(a.paths.local)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	for name := range foreign {
		if _, ok := log.Get(name); !ok {
			names = append(names, name)
			if !local[name] {
				lookup = append(lookup, name)
			}
		}
	}
	slices.Sort(names)
	slices.Sort(lookup)
	return foreign, local, names, lookup, nil
}

func classifyUntracked(foreign map[string]string, local map[string]bool, names []string, info map[string]aur.Package, rpcErr error) []untrackedPkg {
	if len(names) == 0 {
		return nil
	}
	out := make([]untrackedPkg, 0, len(names))
	for _, n := range names {
		u := untrackedPkg{name: n, version: foreign[n], local: local[n]}
		switch {
		case u.local: // never looked up
		case rpcErr != nil:
			u.aur = unknown
		default:
			if p, ok := info[n]; ok {
				u.aur = p.Version
			}
		}
		out = append(out, u)
	}
	return out
}

// untracked lists foreign packages aurlock didn't install: ones from
// before aurlock, and locally built ones. They're shown, never adopted
// automatically, since a local package can share an AUR package's name.
// Nothing in an installed package tells the two apart, so the local file
// names the local builds; they're never offered for adoption.
func (a *app) untracked(ctx context.Context) ([]untrackedPkg, error) {
	foreign, local, names, lookup, err := a.untrackedCandidates(ctx)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var info map[string]aur.Package
	var rpcErr error
	if len(lookup) > 0 {
		if info, rpcErr = a.rpc.Info(ctx, lookup); rpcErr != nil {
			a.warnf("%v", rpcErr)
		}
	}
	return classifyUntracked(foreign, local, names, info, rpcErr), nil
}

func (a *app) forget(names []string) int {
	if len(names) == 0 {
		return a.fail(errors.New("forget: no packages given"))
	}
	lock, err := a.acquireApprovalsLock()
	if err != nil {
		return a.fail(err)
	}
	defer lock.Close()
	approvals, err := store.LoadApprovals(a.paths.approved)
	if err != nil {
		return a.fail(err)
	}
	log, err := store.LoadInstalled(a.paths.installed)
	if err != nil {
		return a.fail(err)
	}
	code := exitOK
	for _, name := range names {
		base := name
		if _, ok := approvals.Get(base); !ok {
			if in, ok := log.Get(name); ok {
				base = in.PkgBase
			}
		}
		if !approvals.Delete(base) {
			a.warnf("%s: no approval", name)
			code = exitFail
			continue
		}
		fmt.Fprintf(a.Stdout, "forgot %s\n", base)
	}
	if err := approvals.Save(); err != nil {
		return a.fail(err)
	}
	return code
}
