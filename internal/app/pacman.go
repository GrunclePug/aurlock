package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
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
	// A filter that matches nothing exits 1 without output.
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0) {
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

func (a *app) runTendExecSystem(ctx context.Context, opts options, op string, operands []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tendBin := a.TendBin
	if tendBin == "" {
		tendBin = "/usr/local/bin/tend"
	}
	argv := []string{"-n", tendBin, "exec-system", "-proto", "1", "-op", op, "--"}
	argv = append(argv, operands...)
	cmd := exec.Command("sudo", argv...)
	cmd.Stdin = nil
	var errBuf bytes.Buffer
	cmd.Stdout = a.msgOut(opts)
	cmd.Stderr = io.MultiWriter(a.Stderr, &errBuf)
	if err := cmd.Run(); err != nil {
		for line := range strings.Lines(errBuf.String()) {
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
	args := []string{"-S", "--needed", "--asdeps"}
	if opts.noconfirm || opts.nonInteractive {
		args = append(args, "--noconfirm")
	}
	args = append(args, "--")
	args = append(args, deps...)
	return a.sudoPacmanOut(ctx, opts, args...)
}

func (a *app) removeMakeDeps(ctx context.Context, opts options, pkgs []string) error {
	if len(pkgs) == 0 {
		return nil
	}
	if opts.tendHelper {
		return a.runTendExecSystem(ctx, opts, "pacman-remove", pkgs)
	}
	args := []string{"-Rns"}
	if opts.noconfirm || opts.nonInteractive {
		args = append(args, "--noconfirm")
	}
	args = append(args, "--")
	args = append(args, pkgs...)
	return a.sudoPacmanOut(ctx, opts, args...)
}

func (a *app) installBuiltAUR(ctx context.Context, opts options, pkgbase string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	if opts.tendHelper {
		defaultCache := filepath.Join(a.Getenv("HOME"), ".cache", "aurlock")
		if filepath.Clean(a.paths.cache) != filepath.Clean(defaultCache) {
			return fmt.Errorf("--tend-helper requires default cache dir %s (got %s)", defaultCache, a.paths.cache)
		}
		rels := make([]string, 0, len(files))
		for _, f := range files {
			rels = append(rels, pkgbase+"/"+filepath.Base(f))
		}
		return a.runTendExecSystem(ctx, opts, "pacman-install-aur", rels)
	}
	args := []string{"-U"}
	if opts.noconfirm || opts.nonInteractive {
		args = append(args, "--noconfirm")
	}
	args = append(args, "--")
	args = append(args, files...)
	return a.sudoPacmanOut(ctx, opts, args...)
}

func depName(dep string) string {
	if i := strings.IndexAny(dep, "<>="); i >= 0 {
		return dep[:i]
	}
	return dep
}
