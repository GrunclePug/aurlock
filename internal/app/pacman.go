package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/rig/tty"
)

func pacmanInstalled(ctx context.Context) (map[string]string, error) {
	return pacmanQuery(ctx, "-Q")
}

// pacmanForeign lists installed packages that aren't in the sync
// repositories: AUR packages, and locally built ones.
func pacmanForeign(ctx context.Context) (map[string]string, error) {
	return pacmanQuery(ctx, "-Qm")
}

func pacmanQuery(ctx context.Context, op string) (map[string]string, error) {
	out, err := exec.CommandContext(ctx, "pacman", op).Output()
	var exit *exec.ExitError
	// A filter that matches nothing exits 1 without output. -Q has no
	// filter, so there it's an error, not an empty system.
	if err != nil && !(op != "-Q" && errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0) {
		return nil, fmt.Errorf("pacman %s: %w", op, err)
	}
	have := map[string]string{}
	for line := range strings.Lines(string(out)) {
		if name, version, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			have[name] = version
		}
	}
	return have, nil
}

// pacmanMissing returns the dependencies no installed package satisfies.
func pacmanMissing(ctx context.Context, deps []string) ([]string, error) {
	if len(deps) == 0 {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "pacman", append([]string{"-T", "--"}, deps...)...)
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil, nil
	case errors.As(err, &exit) && exit.ExitCode() == 127:
		return strings.Fields(string(out)), nil
	}
	return nil, fmt.Errorf("pacman -T: %w", err)
}

// pacmanResolvable reports whether the sync repositories satisfy a
// dependency, by name or through provides.
func pacmanResolvable(ctx context.Context, dep string) bool {
	cmd := exec.CommandContext(ctx, "pacman", "-Sp", "--noconfirm", "--print-format", "%n", "--", dep)
	return cmd.Run() == nil
}

// sudoPacman runs pacman as root, attached to the terminal (or stderr in JSON
// mode). A cancelled context stops it from starting but never kills it: pacman
// gets Ctrl-C from the terminal itself and stops safely.
func (a *app) sudoPacman(ctx context.Context, args ...string) error {
	return a.sudoPacmanOut(ctx, options{}, args...)
}

func (a *app) sudoPacmanOut(ctx context.Context, opts options, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command("sudo", append([]string{"pacman"}, args...)...)
	if opts.nonInteractive || opts.jsonOut {
		cmd.Stdin = nil
	} else {
		cmd.Stdin = a.Stdin
	}
	cmd.Stdout, cmd.Stderr = a.msgOut(opts), a.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sudo pacman %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// pacmanApproved runs a pacman operation that belongs to a package the owner
// approved, so pacman doesn't ask for confirmation again. The exception is an
// operation that has to remove an installed package that conflicts: with
// --noconfirm pacman refuses that before it changes anything, and then it
// runs again and asks.
func (a *app) pacmanApproved(ctx context.Context, opts options, op, targets []string) error {
	args := func(extra ...string) []string {
		return slices.Concat(op, extra, []string{"--"}, targets)
	}
	if !a.TTY || opts.noconfirm || opts.nonInteractive || opts.jsonOut {
		return a.sudoPacmanOut(ctx, opts, args("--noconfirm")...)
	}
	conflict, err := a.sudoPacmanConflict(ctx, args("--noconfirm"))
	if !conflict {
		return err
	}
	fmt.Fprintln(a.Stdout, ":: this replaces an installed package, so pacman asks:")
	return a.sudoPacman(ctx, args()...)
}

// sudoPacmanConflict is sudoPacman that also reports whether pacman refused
// because of conflicting packages.
func (a *app) sudoPacmanConflict(ctx context.Context, args []string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	cmd := exec.Command("sudo", append([]string{"pacman"}, args...)...)
	// pacman's exit code doesn't tell why it failed, and its messages are
	// translated.
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")
	cmd.Stdin, cmd.Stdout = a.Stdin, a.Stdout
	stderr, err := a.runShowingErrors(cmd)
	if err != nil {
		return strings.Contains(stderr, "(conflicting dependencies)"), fmt.Errorf("sudo pacman %s: %w", strings.Join(args, " "), err)
	}
	return false, nil
}

// runShowingErrors runs a command that installs or removes packages, shows what
// it writes to stderr and returns that. The command writes to a file, not to a
// pipe. A pipe breaks when the terminal closes or a second Ctrl-C ends aurlock,
// and the next message would then kill pacman in the middle of a transaction.
func (a *app) runShowingErrors(cmd *exec.Cmd) (string, error) {
	if err := os.MkdirAll(a.paths.cache, 0o755); err != nil {
		return "", err
	}
	stderr, err := os.CreateTemp(a.paths.cache, "stderr-")
	if err != nil {
		return "", fmt.Errorf("a file for its errors: %w", err)
	}
	defer stderr.Close()
	if err := os.Remove(stderr.Name()); err != nil {
		return "", err
	}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	terminal, _ := a.Stderr.(*os.File)
	onTerminal := terminal != nil && tty.IsTerminal(terminal)
	var seen bytes.Buffer
	for running := true; running; {
		select {
		case err = <-exited:
			running = false
		case <-time.After(100 * time.Millisecond):
		}
		news, _ := io.ReadAll(io.NewSectionReader(stderr, int64(seen.Len()), math.MaxInt64))
		seen.Write(news)
		if onTerminal { // sudo may have turned off that a line break goes back to the left
			news = bytes.ReplaceAll(news, []byte("\n"), []byte("\r\n"))
		}
		_, _ = a.Stderr.Write(news)
	}
	return seen.String(), err
}

func isAllowedTendBin(p string) bool {
	return p == "/usr/bin/tend" || p == "/usr/local/bin/tend"
}

func verifyRootOwnedTendBin(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("stat %s: %w", p, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s has unsafe permissions %04o", p, fi.Mode().Perm())
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", p)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		return fmt.Errorf("%s is owned by uid %d (must be root-owned)", p, st.Uid)
	}
	return nil
}

func (a *app) resolveTendBin(opts options) (string, error) {
	if a.TendBin != "" {
		return a.TendBin, nil
	}
	if opts.tendBin != "" {
		if !isAllowedTendBin(opts.tendBin) {
			return "", fmt.Errorf("invalid --tend-bin %q", opts.tendBin)
		}
		if err := verifyRootOwnedTendBin(opts.tendBin); err != nil {
			return "", err
		}
		return opts.tendBin, nil
	}
	// Legacy --tend-helper (without explicit --tend-bin) is used by tend <=0.1.0
	// installed at /usr/local/bin/tend; prefer /usr/local/bin/tend first so
	// existing Arch hosts don't mismatch legacy sudoers before migrating.
	for _, cand := range []string{"/usr/local/bin/tend", "/usr/bin/tend"} {
		if err := verifyRootOwnedTendBin(cand); err == nil {
			return cand, nil
		}
	}
	return "", errors.New("no root-owned tend binary found at /usr/bin/tend or /usr/local/bin/tend")
}

func (a *app) runTendExecSystem(ctx context.Context, opts options, op string, operands []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tendBin, err := a.resolveTendBin(opts)
	if err != nil {
		return fmt.Errorf("tend exec-system %s: %w", op, err)
	}
	argv := []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", op, "--"}
	argv = append(argv, operands...)
	cmd := exec.Command("sudo", argv...)
	cmd.Stdin = nil
	cmd.Stdout = a.msgOut(opts)
	if stderr, err := a.runShowingErrors(cmd); err != nil {
		for line := range strings.Lines(stderr) {
			if msg := strings.TrimSpace(line); msg != "" {
				return fmt.Errorf("tend exec-system %s: %s (%w)", op, msg, err)
			}
		}
		return fmt.Errorf("tend exec-system %s: %w", op, err)
	}
	return nil
}

func (a *app) installRepoDeps(ctx context.Context, opts options, deps []string) error {
	if len(deps) == 0 {
		return nil
	}
	if opts.tendHelper {
		return a.runTendExecSystem(ctx, opts, "pacman-deps", deps)
	}
	return a.pacmanApproved(ctx, opts, []string{"-S", "--needed", "--asdeps"}, deps)
}

// removeMakeDeps removes the packages a build added. They're all of what the
// build added, so there's no -s: that would also take older packages nothing
// needs any more, which the owner wasn't asked about.
func (a *app) removeMakeDeps(ctx context.Context, opts options, pkgs []string) error {
	// Something the owner installed meanwhile, such as while sudo waited for
	// the password or during the build, isn't a dependency.
	deps, err := pacmanQuery(ctx, "-Qd")
	if err != nil {
		return err
	}
	pkgs = slices.DeleteFunc(pkgs, func(p string) bool { _, ok := deps[p]; return !ok })
	if len(pkgs) == 0 {
		return nil
	}
	if opts.tendHelper {
		return a.runTendExecSystem(ctx, opts, "pacman-remove", pkgs)
	}
	return a.sudoPacmanOut(ctx, opts, slices.Concat([]string{"-Rn", "--noconfirm", "--"}, pkgs)...)
}

func (a *app) installBuiltAUR(ctx context.Context, opts options, pkgbase string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	if opts.tendHelper {
		defaultCache := filepath.Join(a.Getenv("HOME"), ".cache", "aurlock")
		if filepath.Clean(a.paths.cache) != filepath.Clean(defaultCache) {
			return fmt.Errorf("--tend-bin/--tend-helper requires default cache dir %s (got %s)", defaultCache, a.paths.cache)
		}
		rels := make([]string, 0, len(files))
		for _, f := range files {
			rels = append(rels, pkgbase+"/"+filepath.Base(f))
		}
		return a.runTendExecSystem(ctx, opts, "pacman-install-aur", rels)
	}
	return a.pacmanApproved(ctx, opts, []string{"-U"}, files)
}

func depName(dep string) string {
	if i := strings.IndexAny(dep, "<>="); i >= 0 {
		return dep[:i]
	}
	return dep
}
