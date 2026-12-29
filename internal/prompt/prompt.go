// Package prompt asks the owner to approve a package: it shows the flags,
// opens views on request and reads the answer. Enter does what the owner
// most likely wants, and the end of input is always a no.
package prompt

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/grunclepug/aurlock/internal/check"
)

// Input reads answers from the terminal. A read in progress gives way to
// a cancelled context, so Ctrl-C at a prompt stops at once. It reads only
// when asked, never ahead: pacman reads its own answers from stdin too.
type Input struct {
	r       *bufio.Reader
	file    *os.File // nil if the input isn't a file
	pending chan result
}

type result struct {
	line string
	err  error
}

func NewInput(r io.Reader) *Input {
	f, _ := r.(*os.File)
	return &Input{r: bufio.NewReader(r), file: f}
}

// dropTyped throws away what was typed on a terminal before a question is
// shown: an Enter from before it, such as during a download, isn't an
// answer to it.
func (in *Input) dropTyped() {
	if in.file == nil || in.pending != nil {
		return
	}
	const tcflsh, tciflush = 0x540b, 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, in.file.Fd(), tcflsh, tciflush); errno == 0 {
		in.r.Discard(in.r.Buffered())
	}
}

// ReadLine returns the next line, trimmed. A last line without a newline
// counts; after it comes io.EOF.
func (in *Input) ReadLine(ctx context.Context) (string, error) {
	if in.pending == nil {
		ch := make(chan result, 1)
		in.pending = ch
		go func() {
			s, err := in.r.ReadString('\n')
			if err != nil && s != "" && errors.Is(err, io.EOF) {
				err = nil
			}
			ch <- result{strings.TrimSpace(s), err}
		}()
	}
	select {
	case res := <-in.pending:
		in.pending = nil
		return res.line, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Confirm asks a yes/no question until the answer is clear. Enter gives
// def; the end of input is a no.
func Confirm(ctx context.Context, in *Input, out io.Writer, question string, def bool) (bool, error) {
	keys := "[y/N]"
	if def {
		keys = "[Y/n]"
	}
	for {
		in.dropTyped()
		fmt.Fprintf(out, "%s %s ", question, keys)
		ans, err := in.ReadLine(ctx)
		if err != nil {
			fmt.Fprintln(out)
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
		switch strings.ToLower(ans) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
}

type Review struct {
	PkgBase    string
	OldVersion string // "" on a first install
	NewVersion string
	Flags      []check.Flag
	Notes      []string
	OfferGrant bool // offer [g]rant network
	// Grant: the commit is approved, and the question is whether its build
	// may use the network after an offline build failed.
	Grant bool
	// Refused: an earlier second opinion on this wasn't an OK.
	Refused bool

	View func() error // PKGBUILD and install scripts in a pager
	Diff func() error // nil on a first install
	// Opinion asks for a second opinion on the flags; nil hides [a].
	Opinion func(flags []check.Flag) (Opinion, error)
}

type Decision struct {
	Approve bool
	Online  bool // build with network
}

// enter is what Enter does at a review's question, and with it what else
// approves.
type enter int

const (
	enterNo      enter = iota // only the typed name approves
	enterAsk                  // asks for a second opinion; only the typed name approves
	enterApprove              // so does y
)

// Ask shows a review and reads answers until it has a decision. Without
// flags Enter approves. With flags it asks for the second opinion, and
// approves only after one that is an OK. The end of input is a no.
func Ask(ctx context.Context, in *Input, out io.Writer, r Review) (Decision, error) {
	flags := slices.Clone(r.Flags)
	online := r.Grant
	if r.Grant {
		flags = append(flags, check.NetworkFlag())
	}
	// Once a second opinion was read and wasn't an OK, asking again can't overturn
	// that.
	refused := r.Refused
	// The name to type. A package called like a key takes more than the key.
	name := r.PkgBase
	if slices.Contains([]string{"a", "c", "d", "g", "n", "no", "v", "y", "yes"}, strings.ToLower(name)) {
		name = "approve " + name
	}
	first := func() enter {
		switch {
		case refused:
			return enterNo
		case len(flags) == 0:
			return enterApprove
		case r.Opinion != nil:
			return enterAsk
		}
		return enterNo
	}
	onEnter := first()
	header(out, r, flags)
	for {
		in.dropTyped()
		fmt.Fprint(out, question(r, name, onEnter, online))
		ans, err := in.ReadLine(ctx)
		if err != nil {
			fmt.Fprintln(out)
			if errors.Is(err, io.EOF) {
				skipped(out, r)
				return Decision{}, nil
			}
			return Decision{}, err
		}

		key := strings.ToLower(ans)
		if key == "" {
			key = map[enter]string{enterNo: "n", enterAsk: "a", enterApprove: "y"}[onEnter]
		}
		switch {
		case key == "n" || key == "no":
			skipped(out, r)
			return Decision{}, nil
		case key == "y" || key == "yes":
			if onEnter == enterApprove {
				return Decision{Approve: true, Online: online}, nil
			}
			fmt.Fprintf(out, "approving takes %q typed\n", name)
		case key == "v":
			if err := r.View(); err != nil {
				fmt.Fprintf(out, "view: %v\n", err)
			}
		case key == "d" && r.Diff != nil:
			if err := r.Diff(); err != nil {
				fmt.Fprintf(out, "diff: %v\n", err)
			}
		case (key == "a" || key == "c") && r.Opinion != nil:
			fmt.Fprintln(out, "asking for a second opinion...")
			op, err := r.Opinion(slices.Clone(flags))
			if ctx.Err() != nil {
				return Decision{}, ctx.Err()
			}
			header(out, r, flags)
			if err != nil {
				fmt.Fprintf(out, "second opinion failed: %s\n", printable(err.Error()))
			} else {
				fmt.Fprintf(out, "\nsecond opinion:\n%s\n\n", indent(op.Text))
			}
			refused = refused || op.Read && !op.OK
			onEnter = enterNo
			if err == nil && op.OK && !refused {
				onEnter = enterApprove
			}
		case key == "g" && r.OfferGrant && !online:
			online = true
			flags = append(flags, check.NetworkFlag())
			onEnter = first()
			header(out, r, flags)
		case ans == name:
			return Decision{Approve: true, Online: online}, nil
		default:
			fmt.Fprintf(out, "%q isn't one of the answers\n", ans)
		}
	}
}

func skipped(out io.Writer, r Review) {
	if r.Grant {
		fmt.Fprintf(out, "no network for %s\n", r.PkgBase)
	} else {
		fmt.Fprintf(out, "skipped %s\n", r.PkgBase)
	}
}

func header(out io.Writer, r Review, flags []check.Flag) {
	version := r.NewVersion + " (new)"
	if r.OldVersion != "" {
		version = r.OldVersion + " → " + r.NewVersion
	}
	status := "no flags"
	switch len(flags) {
	case 0:
	case 1:
		status = "1 flag"
	default:
		status = fmt.Sprintf("%d flags", len(flags))
	}
	if r.Grant {
		version = r.NewVersion
		status = "its last offline build failed with what looks like a network error"
	}
	fmt.Fprintf(out, "%s %s   %s\n", r.PkgBase, Line(version), status)
	fmt.Fprint(out, FormatFlags(flags))
	if r.Refused {
		fmt.Fprintln(out, "  · an earlier second opinion on this was not an OK")
	}
	for _, n := range r.Notes {
		fmt.Fprintf(out, "  · %s\n", Line(n))
	}
}

func FormatFlags(flags []check.Flag) string {
	var b strings.Builder
	for _, g := range check.Groups {
		for _, f := range flags {
			if f.Group == g {
				fmt.Fprintf(&b, "  ! %-6s %s\n", string(g)+":", Line(f.String()))
			}
		}
	}
	return b.String()
}

func question(r Review, name string, onEnter enter, online bool) string {
	var opts []string
	if r.Opinion != nil && onEnter != enterAsk {
		opts = append(opts, "[a]i")
	}
	opts = append(opts, "[v]iew")
	if r.Diff != nil {
		opts = append(opts, "[d]iff")
	}
	if r.OfferGrant && !online {
		opts = append(opts, "[g]rant network")
	}
	if onEnter == enterApprove {
		what := "approve and install?"
		if r.Grant {
			what = "grant network for this commit?"
		}
		keys := []string{"Y", "n"}
		for _, o := range opts {
			keys = append(keys, o[1:2])
		}
		return fmt.Sprintf("%s [%s] ", what, strings.Join(keys, "/"))
	}
	what := "approve"
	if r.Grant {
		what = "grant network for this commit"
	}
	if onEnter == enterAsk {
		return fmt.Sprintf("Enter asks for a second opinion; type %q to %s, or %s / [n]o: ", name, what, strings.Join(opts, " / "))
	}
	return fmt.Sprintf("type %q to %s, or %s / [N]o: ", name, what, strings.Join(opts, " / "))
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}

// printable replaces what could move the cursor, recolor or reorder text:
// flags quote the package, and the package's author must not be able to
// draw over what aurlock shows.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || unicode.IsPrint(r) {
			return r
		}
		return unicode.ReplacementChar
	}, s)
}

// Line is printable for text that belongs on one line, such as a file name.
func Line(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return unicode.ReplacementChar
		}
		return r
	}, printable(s))
}
