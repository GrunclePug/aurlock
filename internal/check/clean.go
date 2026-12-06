package check

import (
	"bytes"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/grunclepug/aurlock/internal/srcinfo"
)

var (
	pkgverCleanRe       = regexp.MustCompile(`^[A-Za-z0-9._+]+$`)
	commitSHARe         = regexp.MustCompile(`^[0-9a-fA-F]{4,}$`)
	pkgrelCleanRe       = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	epochCleanRe        = regexp.MustCompile(`^[0-9]+$`)
	hexDigestRe         = regexp.MustCompile(`^[0-9a-fA-F]{32,128}$`)
	identCleanRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerFuncRe        = regexp.MustCompile(`^(?:function[ \t]+)?([A-Za-z_][\w-]*)[ \t]*\([ \t]*\)`)
	headerArrayRe       = regexp.MustCompile(`^([A-Za-z_]\w*)(\+?)=\(`)
	headerScalarRe      = regexp.MustCompile(`^([A-Za-z_]\w*)(\+?)=`)
	pkgverFuncRe        = regexp.MustCompile(`(?m)(?:^[ \t]*|[;&|][ \t]*)(?:(?:function[ \t]+)?pkgver[ \t]*\([ \t]*\)|function[ \t]+pkgver(?:[ \t({]|\r?$))`)
	pkgverFuncStrictRe  = regexp.MustCompile(`(?m)(?:^|[^\w-])(?:(?:function[ \t]+)?pkgver[ \t]*\([ \t]*\)|function[ \t]+pkgver(?:[ \t({]|\r?$))`)
	pkgverFuncAtStartRe = regexp.MustCompile(`^ ?(?:(?:function )?pkgver ?\( ?\)|function pkgver(?:[ ({]|\r?$))`)
	verifyFuncAtStartRe = regexp.MustCompile(`^ ?(?:(?:function )?verify ?\( ?\)|function verify(?:[ ({]|\r?$))`)
	bareWordRe          = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
)

const maxContinuationRestarts = 8

// joinContinuationRange joins lines[start..end] by stripping the single
// trailing backslash from lines[start..end-1] and keeping lines[end] intact.
func joinContinuationRange(lines []string, start, end int) string {
	total := 0
	for k := start; k < end; k++ {
		total += len(lines[k]) - 1
	}
	total += len(lines[end])
	var b strings.Builder
	b.Grow(total)
	for k := start; k < end; k++ {
		b.WriteString(lines[k][:len(lines[k])-1])
	}
	b.WriteString(lines[end])
	return b.String()
}

// isHeredocWordChar reports whether c is allowed in a simple allowlisted
// heredoc delimiter word (`[A-Za-z0-9_.+-]`).
func isHeredocWordChar(c byte) bool {
	return isASCIIAlnum(c) || c == '_' || c == '.' || c == '+' || c == '-'
}

// isBenignHeredocDelim reports whether s[p:] starts with a standard allowlisted
// heredoc delimiter (`WORD`, `\WORD`, `'WORD'`, or `"WORD"` with WORD matching
// `[A-Za-z0-9_.+-]+`), followed by EOL or a safe command separator (excluding
// `<(` / `>(` process substitutions and extglob `(`).
func isBenignHeredocDelim(s string, p int) bool {
	if p >= len(s) {
		return false
	}
	end := p
	switch s[p] {
	case '\'', '"':
		quote := s[p]
		end++
		wordStart := end
		for end < len(s) && isHeredocWordChar(s[end]) {
			end++
		}
		if end == wordStart || end >= len(s) || s[end] != quote {
			return false
		}
		end++
	case '\\':
		end++
		wordStart := end
		for end < len(s) && isHeredocWordChar(s[end]) {
			end++
		}
		if end == wordStart {
			return false
		}
	default:
		wordStart := end
		for end < len(s) && isHeredocWordChar(s[end]) {
			end++
		}
		if end == wordStart {
			return false
		}
	}
	if end == len(s) {
		return true
	}
	switch s[end] {
	case ' ', '\t', ';', '&', '|', ')':
		return true
	case '<', '>':
		return end+1 >= len(s) || (s[end+1] != '(' && s[end+1] != '\\')
	default:
		return false
	}
}

// firstSuspiciousHeredocLine scans physical lines in strictly O(len(pb)) for:
//  1. a line-continuation split right after '<' (e.g. `<\` or `<<\`), or
//  2. a heredoc operator (`<<` / `<<-`, excluding unescaped physical `<<<`)
//     whose delimiter fails the strict benign allowlist and has a '\' later
//     on the line.
//
// Allowlisting standard `WORD`, `\WORD`, `'WORD'`, and `"WORD"` forms keeps
// `<<\EOF`, `<<-\EOF`, `<<'EOF'`, `<<"EOF"`, `<<<`, and `(( a << 1 ))` accepted
// while catching every single-line Bash delimiter form that can produce a
// trailing '\' (including `$(...)`, `${...}`, `<(...)`, `>(...)`, `@(...)`,
// backticks, `$'...'`, `\<<<`, `<<EOF>\`, and split `<\`).
func firstSuspiciousHeredocLine(lines []string) int {
	for i, raw := range lines {
		lastBS := strings.LastIndexByte(raw, '\\')
		if lastBS < 0 {
			continue
		}
		if endsWithLineContinuation(raw) && strings.HasSuffix(raw[:len(raw)-1], "<") {
			return i + 1
		}
		for j := 0; j < len(raw); {
			if raw[j] != '<' {
				j++
				continue
			}
			// An odd number of backslashes immediately before '<' escapes this
			// '<' as a literal argument character, so `\<<<'EOF\'` is `\<`
			// followed by a real `<<` heredoc, not a `<<<` here-string.
			if j > 0 && endsWithLineContinuation(raw[:j]) {
				j++
				continue
			}
			runEnd := j + 1
			for runEnd < len(raw) && raw[runEnd] == '<' {
				runEnd++
			}
			if runEnd-j == 2 {
				p := runEnd
				if p < len(raw) && raw[p] == '-' {
					p++
				}
				for p < len(raw) && (raw[p] == ' ' || raw[p] == '\t') {
					p++
				}
				if lastBS >= p && !isBenignHeredocDelim(raw, p) {
					return i + 1
				}
			}
			j = runEnd
		}
	}
	return 0
}

// FirstSuspiciousHeredocLine reports the 1-based line number of the first
// suspicious or backslash-terminated heredoc operator/delimiter, or 0 if none.
func FirstSuspiciousHeredocLine(pb []byte) int {
	if !bytes.Contains(pb, []byte("<<")) && !bytes.Contains(pb, []byte("<\\")) {
		return 0
	}
	norm := strings.ReplaceAll(string(pb), "\r\n", "\n")
	return firstSuspiciousHeredocLine(strings.Split(norm, "\n"))
}

// matchWithContinuations evaluates re against raw pb and against each maximal
// contiguous continuation block in strictly O(len(pb)) time. Pass 1 tests the
// collapsed full block join against re; Pass 2 tests a fixed 32-byte window at
// every continued physical line offset against atStartRe so no preceding line
// (`# note\`, `# "; ver\`, `EOF\`, `$(a)x\`, etc.) can hide a split definition.
func matchWithContinuations(re, atStartRe *regexp.Regexp, pb []byte) bool {
	if re.Match(pb) {
		return true
	}
	return matchSplitContinuations(re, atStartRe, pb)
}

func matchSplitContinuations(re, atStartRe *regexp.Regexp, pb []byte) bool {
	norm := strings.ReplaceAll(string(pb), "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	for i := 0; i < len(lines); i++ {
		if !endsWithLineContinuation(lines[i]) {
			continue
		}
		a := i
		b := i
		for b+1 < len(lines) && endsWithLineContinuation(lines[b]) {
			b++
		}
		i = b
		if b == a {
			continue
		}
		// Build a whitespace-collapsed single join of [a..b] while recording
		// each line's starting byte offset inside normFull (strictly O(block)).
		total := 0
		for k := a; k < b; k++ {
			total += len(lines[k]) - 1
		}
		total += len(lines[b])
		var sb strings.Builder
		sb.Grow(total)
		offsets := make([]int, b-a)
		lastSpace := false
		for k := a; k <= b; k++ {
			if k < b {
				offsets[k-a] = sb.Len()
			}
			part := lines[k]
			if k < b {
				part = part[:len(part)-1]
			}
			for j := 0; j < len(part); j++ {
				c := part[j]
				if c == ' ' || c == '\t' {
					if !lastSpace {
						sb.WriteByte(' ')
						lastSpace = true
					}
					continue
				}
				sb.WriteByte(c)
				lastSpace = false
			}
		}
		normFull := sb.String()
		if re.MatchString(normFull) {
			return true
		}
		// Because runs of [ \t] are collapsed to a single space, any valid
		// `function verify()` / `verify()` / `pkgver()` definition starting at
		// offsets[k] fits well within 32 bytes (O(1) per line, O(block) total).
		for _, off := range offsets {
			end := min(off+32, len(normFull))
			if atStartRe.MatchString(normFull[off:end]) {
				return true
			}
		}
	}
	return false
}

// HasPkgverFunc reports whether a PKGBUILD defines a dynamic pkgver() function.
// Kept statement-anchored so quoted text cannot disable exact built-version
// verification on manually approved static builds.
func HasPkgverFunc(pb []byte) bool {
	return matchWithContinuations(pkgverFuncRe, pkgverFuncAtStartRe, pb)
}

func hasStrictPkgverFunc(pb []byte) bool {
	return matchWithContinuations(pkgverFuncStrictRe, pkgverFuncAtStartRe, pb)
}

// HasVerifyFunc reports whether a PKGBUILD defines a verify() function.
// makepkg --verifysource executes verify() with network access.
func HasVerifyFunc(pb []byte) bool {
	return matchWithContinuations(verifyFuncRe, verifyFuncAtStartRe, pb)
}

func hasSplitVerifyFunc(pb []byte) bool {
	return matchSplitContinuations(verifyFuncRe, verifyFuncAtStartRe, pb)
}

// IsCleanBump reports whether an update qualifies for unattended --approve-clean.
// It fails closed on any ambiguity: only an existing offline ancestor update with
// zero red flags, zero NUL/CR bytes / binary diffs, unchanged file modes, pure
// top-level literal pkgver/pkgrel/epoch and checksum changes (with the new
// version strictly newer than the old under Arch vercmp, and never swapping a
// checksum on an unchanged source URL), byte-identical function tail, and full
// .SRCINFO parity passes.
//
// Threat model: IsCleanBump assumes the previously human-approved commit (in.Old)
// was benign and proves that in.New changes only verified version and checksum
// metadata without altering function bodies or download origins. The tail guard
// provides best-effort defense-in-depth against direct, attached-flag, quote-split,
// backslash-split, and bare-word references to protected metadata variables in the
// tail; runtime-constructed names (e.g. "${_n}rce"), brace-expanded names (e.g.
// s{ource,}), and conditional logic inside already-approved function bodies remain
// governed by the initial human review of in.Old.
func IsCleanBump(in Input, flags []Flag, isAncestor bool, onlineGrant bool) bool {
	ok, _ := CheckCleanBump(in, flags, isAncestor, onlineGrant)
	return ok
}

// CheckCleanBump evaluates whether an update qualifies for unattended
// --approve-clean and returns a fixed, static diagnostic reason (never raw
// PKGBUILD content) when it returns false without red flags.
func CheckCleanBump(in Input, flags []Flag, isAncestor bool, onlineGrant bool) (bool, string) {
	if len(flags) > 0 {
		return false, ""
	}
	if !in.Update() {
		return false, "initial install requires manual review"
	}
	if !isAncestor {
		return false, "approved commit is not an ancestor of HEAD"
	}
	if onlineGrant {
		return false, "package has an online build grant"
	}
	if len(in.Diffs) == 0 {
		return false, "no file diff between approved and candidate commits"
	}
	for f, d := range in.Diffs {
		if f != "PKGBUILD" && f != ".SRCINFO" {
			return false, "files other than PKGBUILD and .SRCINFO changed"
		}
		if d.Binary || (len(d.Added) == 0 && len(d.Removed) == 0) {
			return false, "binary or empty diff in PKGBUILD or .SRCINFO"
		}
	}
	if !sameFilesAndModes(in.Old, in.New) {
		return false, "repository file list or file modes changed"
	}
	oldPBBytes, okOldPB := in.Old.Files["PKGBUILD"]
	newPBBytes, okNewPB := in.New.Files["PKGBUILD"]
	oldSIBytes, okOldSI := in.Old.Files[".SRCINFO"]
	newSIBytes, okNewSI := in.New.Files[".SRCINFO"]
	if !okOldPB || !okNewPB || !okOldSI || !okNewSI {
		return false, "missing PKGBUILD or .SRCINFO"
	}
	if bytes.IndexByte(oldPBBytes, 0) >= 0 || bytes.IndexByte(newPBBytes, 0) >= 0 ||
		bytes.IndexByte(oldSIBytes, 0) >= 0 || bytes.IndexByte(newSIBytes, 0) >= 0 {
		return false, "NUL byte in PKGBUILD or .SRCINFO"
	}
	if bytes.IndexByte(oldPBBytes, '\r') >= 0 || bytes.IndexByte(newPBBytes, '\r') >= 0 ||
		bytes.IndexByte(oldSIBytes, '\r') >= 0 || bytes.IndexByte(newSIBytes, '\r') >= 0 {
		return false, "carriage return (CR) in PKGBUILD or .SRCINFO"
	}
	if hasStrictPkgverFunc(oldPBBytes) || hasStrictPkgverFunc(newPBBytes) {
		return false, "PKGBUILD defines a dynamic pkgver() function"
	}
	if HasVerifyFunc(oldPBBytes) || HasVerifyFunc(newPBBytes) {
		return false, "PKGBUILD defines a verify() function"
	}

	oldPB, reason := parseCleanPKGBUILD(string(oldPBBytes))
	if reason != "" {
		return false, reason
	}
	newPB, reason := parseCleanPKGBUILD(string(newPBBytes))
	if reason != "" {
		return false, reason
	}

	// Verify literal PKGBUILD pkgver, pkgrel & epoch match .SRCINFO exactly,
	// pkgver or epoch changed, and the new version is strictly newer under Arch vercmp.
	oldPkgver := in.Old.SRCINFO.Get("pkgver")
	newPkgver := in.New.SRCINFO.Get("pkgver")
	oldPkgrel := in.Old.SRCINFO.Get("pkgrel")
	newPkgrel := in.New.SRCINFO.Get("pkgrel")
	oldEpoch := in.Old.SRCINFO.Get("epoch")
	newEpoch := in.New.SRCINFO.Get("epoch")
	if oldPkgver == "" || newPkgver == "" || oldPkgrel == "" || newPkgrel == "" {
		return false, "missing pkgver or pkgrel in .SRCINFO"
	}
	if !validCleanScalar("pkgver", oldPkgver) || !validCleanScalar("pkgver", newPkgver) ||
		!validCleanScalar("pkgrel", oldPkgrel) || !validCleanScalar("pkgrel", newPkgrel) {
		return false, "unsupported pkgver or pkgrel format"
	}
	if oldEpoch != "" && !validCleanScalar("epoch", oldEpoch) {
		return false, "unsupported epoch format"
	}
	if newEpoch != "" && !validCleanScalar("epoch", newEpoch) {
		return false, "unsupported epoch format"
	}
	if oldPB.scalars["pkgver"] != oldPkgver || newPB.scalars["pkgver"] != newPkgver {
		return false, "PKGBUILD pkgver does not match .SRCINFO"
	}
	if oldPB.scalars["pkgrel"] != oldPkgrel || newPB.scalars["pkgrel"] != newPkgrel {
		return false, "PKGBUILD pkgrel does not match .SRCINFO"
	}
	if oldPB.scalars["epoch"] != oldEpoch || newPB.scalars["epoch"] != newEpoch {
		return false, "PKGBUILD epoch does not match .SRCINFO"
	}
	if oldPkgver == newPkgver && oldEpoch == newEpoch {
		return false, "pkgver and epoch did not change"
	}
	if VerCmp(in.New.SRCINFO.Version(), in.Old.SRCINFO.Version()) <= 0 {
		return false, "candidate version is not newer than approved version"
	}

	// Every changed PKGBUILD line must belong to a verified literal pkgver,
	// pkgrel, epoch, or *sums* header assignment.
	if d, ok := in.Diffs["PKGBUILD"]; ok {
		for _, c := range d.Removed {
			if !oldPB.cleanMetaLines[c.Num] {
				return false, fmt.Sprintf("PKGBUILD:%d: change outside pkgver, pkgrel, epoch, or checksums", c.Num)
			}
		}
		for _, c := range d.Added {
			if !newPB.cleanMetaLines[c.Num] {
				return false, fmt.Sprintf("PKGBUILD:%d: change outside pkgver, pkgrel, epoch, or checksums", c.Num)
			}
		}
	}

	if !pbSumsMatchSRCINFO(oldPB.sums, in.Old.SRCINFO) || !pbSumsMatchSRCINFO(newPB.sums, in.New.SRCINFO) {
		return false, "PKGBUILD checksums do not match .SRCINFO"
	}
	if !pbSourcesMatchSRCINFO(oldPB.sources, in.Old.SRCINFO) || !pbSourcesMatchSRCINFO(newPB.sources, in.New.SRCINFO) {
		return false, "PKGBUILD sources do not match .SRCINFO"
	}
	if (oldPB.firstFuncLine == 0) != (newPB.firstFuncLine == 0) || oldPB.tail != newPB.tail {
		return false, "PKGBUILD functions or tail changed"
	}
	if ok, r := rawTextCleanGuards(string(oldPBBytes), oldPB.firstFuncLine, oldPB.defLines, oldPB.usedVars); !ok {
		return false, r
	}
	if ok, r := rawTextCleanGuards(string(newPBBytes), newPB.firstFuncLine, newPB.defLines, newPB.usedVars); !ok {
		return false, r
	}

	return srcinfoParity(in.Old.SRCINFO, in.New.SRCINFO, oldPkgver, newPkgver)
}

// cleanPKGBUILD holds the parsed strict-subset header and raw function tail
// from a single top-down pass over a PKGBUILD.
type cleanPKGBUILD struct {
	scalars        map[string]string
	sums           map[string][]string
	sources        map[string][]string
	usedVars       map[string]bool
	defLines       map[string]int
	cleanMetaLines map[int]bool
	firstFuncLine  int
	tail           string
}

func parseCleanPKGBUILD(raw string) (*cleanPKGBUILD, string) {
	lines := strings.Split(raw, "\n")
	pb := &cleanPKGBUILD{
		scalars:        map[string]string{},
		sums:           map[string][]string{},
		sources:        map[string][]string{},
		usedVars:       map[string]bool{},
		defLines:       map[string]int{},
		cleanMetaLines: map[int]bool{},
	}
	vars := map[string]string{}
	ambiguous := map[string]bool{}
	seen := map[string]bool{}

	for i := 0; i < len(lines); {
		lineNum := i + 1
		rawLine := lines[i]
		trimmed := trimASCII(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			if _, _, ok := stripHeaderComment(rawLine); !ok {
				return nil, fmt.Sprintf("PKGBUILD:%d: control character in header comment", lineNum)
			}
			i++
			continue
		}
		if headerFuncRe.MatchString(trimmed) {
			pb.firstFuncLine = lineNum
			pb.tail = strings.Join(lines[i:], "\n")
			break
		}
		if m := headerArrayRe.FindStringSubmatch(trimmed); m != nil {
			name, isAppend := m[1], m[2] == "+"
			spanLines, rawLines, nextIdx, errLine := consumeCleanArraySpan(lines, i)
			if errLine > 0 {
				return nil, fmt.Sprintf("PKGBUILD:%d: unsupported header array syntax", errLine)
			}
			i = nextIdx
			switch {
			case isSumArrayName(name):
				if isAppend || seen[name] {
					return nil, fmt.Sprintf("PKGBUILD:%d: duplicate or append checksum array", lineNum)
				}
				digests, ok := validateLiteralSumsSpan(name, spanLines, rawLines)
				if !ok {
					return nil, fmt.Sprintf("PKGBUILD:%d: unsupported checksum syntax", lineNum)
				}
				pb.sums[name] = digests
				pb.defLines[name] = lineNum
				seen[name] = true
				ambiguous[name] = true
				for k := range spanLines {
					pb.cleanMetaLines[lineNum+k] = true
				}
			case isSourceKey(name):
				if isAppend || seen[name] {
					return nil, fmt.Sprintf("PKGBUILD:%d: duplicate or append source array", lineNum)
				}
				srcs, ok := parseSourceSpan(name, spanLines, vars, ambiguous, pb.usedVars)
				if !ok {
					return nil, fmt.Sprintf("PKGBUILD:%d: unsupported source array syntax", lineNum)
				}
				pb.sources[name] = srcs
				pb.defLines[name] = lineNum
				seen[name] = true
				ambiguous[name] = true
			case name == "pkgname" && !isAppend && !seen["pkgname"]:
				seen["pkgname"] = true
				if elems, ok := parseSourceSpan(name, spanLines, map[string]string{}, map[string]bool{}, nil); ok && len(elems) == 1 {
					vars["pkgname"] = elems[0]
					pb.defLines["pkgname"] = lineNum
				} else {
					ambiguous["pkgname"] = true
				}
			default:
				ambiguous[name] = true
				delete(vars, name)
				seen[name] = true
			}
			continue
		}
		if m := headerScalarRe.FindStringSubmatch(trimmed); m != nil {
			name, isAppend := m[1], m[2] == "+"
			if isSourceKey(name) || isSumArrayName(name) {
				return nil, fmt.Sprintf("PKGBUILD:%d: scalar assignment to array variable", lineNum)
			}
			if name == "IFS" {
				return nil, fmt.Sprintf("PKGBUILD:%d: IFS assignment in header", lineNum)
			}
			code, _, ok := stripHeaderComment(rawLine)
			if !ok {
				return nil, fmt.Sprintf("PKGBUILD:%d: invalid quote or control character in header", lineNum)
			}
			// Allow literal ${IDENT/pat/rep} ONLY on fresh, private _-prefixed scalar helpers
			// so it cannot mutate makepkg metadata or overwrite element 0 of an existing array.
			allowScalarSub := strings.HasPrefix(name, "_") && !seen[name] && !isAppend
			if !headerScalarLineSafe(code, allowScalarSub) {
				return nil, fmt.Sprintf("PKGBUILD:%d: unsupported expression in header assignment", lineNum)
			}
			switch name {
			case "install":
				if seen["install"] || isAppend || referencesVersionVar(code) || !parseCleanInstall(code, vars, ambiguous, pb.usedVars) {
					return nil, fmt.Sprintf("PKGBUILD:%d: dynamic or ambiguous install= assignment", lineNum)
				}
				pb.defLines["install"] = lineNum
				seen["install"] = true
				ambiguous["install"] = true
			case "pkgver", "pkgrel", "epoch":
				if seen[name] || isAppend {
					return nil, fmt.Sprintf("PKGBUILD:%d: duplicate or append version assignment", lineNum)
				}
				k, val, ok := parseLiteralScalar(rawLine)
				if !ok || k != name {
					return nil, fmt.Sprintf("PKGBUILD:%d: non-literal pkgver/pkgrel/epoch assignment", lineNum)
				}
				pb.scalars[name] = val
				vars[name] = val
				pb.defLines[name] = lineNum
				seen[name] = true
				pb.cleanMetaLines[lineNum] = true
			default:
				if isDynamicBashVar(name) || seen[name] || isAppend || hasForbiddenChars(code, true) {
					ambiguous[name] = true
					delete(vars, name)
					seen[name] = true
				} else {
					seen[name] = true
					_, rhs, _ := strings.Cut(trimASCII(code), "=")
					if val, ok := unwrapPairedQuotes(rhs); ok && !hasUnquotedTilde(rhs) {
						vars[name] = val
						pb.defLines[name] = lineNum
					} else {
						ambiguous[name] = true
					}
				}
			}
			i++
			continue
		}
		// Any bare top-level command, builtin, or control block in the header fails closed.
		return nil, fmt.Sprintf("PKGBUILD:%d: unsupported top-level statement in header", lineNum)
	}
	return pb, ""
}

// stripHeaderComment validates that raw has no ASCII control characters
// (including CR, NUL, DEL) anywhere on the line — including inside trailing
// comments — and splits off any unquoted '#' comment strictly preceded by a
// literal space or tab (or at index 0). Never treats ')', quotes, or CR as
// comment delimiters so `sha256sums=('...')#x cmd` fails closed.
func stripHeaderComment(raw string) (code string, comment string, ok bool) {
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return "", "", false
		}
	}
	inSingle, inDouble := false, false
	for j := 0; j < len(raw); j++ {
		c := raw[j]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				if j+1 >= len(raw) {
					return "", "", false
				}
				j++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '#':
			if j == 0 || raw[j-1] == ' ' || raw[j-1] == '\t' {
				return raw[:j], raw[j:], true
			}
		}
	}
	if inSingle || inDouble {
		return "", "", false
	}
	return raw, "", true
}

// consumeCleanArraySpan reads a single- or multi-line top-level array assignment
// starting at lines[start], stripping only strict space/tab-preceded '#'
// comments via stripHeaderComment, checking headerLineSafe on every line, and
// ensuring nothing follows the closing ')' in the comment-stripped code.
func consumeCleanArraySpan(lines []string, start int) (codeLines []string, rawLines []string, nextIdx int, errLine int) {
	depth := 0
	for i := start; i < len(lines); i++ {
		raw := lines[i]
		code, _, ok := stripHeaderComment(raw)
		if !ok || !headerLineSafe(code, true, false) {
			return nil, nil, 0, i + 1
		}
		codeLines = append(codeLines, code)
		rawLines = append(rawLines, raw)
		inSingle, inDouble := false, false
		for j := 0; j < len(code); j++ {
			c := code[j]
			if inSingle {
				if c == '\'' {
					inSingle = false
				}
				continue
			}
			if inDouble {
				if c == '\\' {
					j++
					continue
				}
				if c == '"' {
					inDouble = false
				}
				continue
			}
			switch c {
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '(':
				depth++
				if depth > 1 {
					return nil, nil, 0, i + 1
				}
			case ')':
				depth--
				if depth != 0 {
					return nil, nil, 0, i + 1
				}
				if trimASCII(code[j+1:]) != "" {
					return nil, nil, 0, i + 1
				}
				return codeLines, rawLines, i + 1, 0
			}
		}
		if depth == 0 {
			return nil, nil, 0, i + 1
		}
	}
	return nil, nil, 0, start + 1
}

// headerLineSafe enforces a zero-side-effect subset of Bash for every top-level
// header code line (after stripHeaderComment has removed valid '#' comments):
// no control chars, no backticks, no unquoted '#' or backslashes or shell
// operators, every '$' outside single quotes strictly $IDENT/${IDENT} (or, on
// non-meta scalar lines only when allowScalarSub is true, literal
// ${IDENT/pat/rep}), and no unquoted '[' inside array spans.
func headerLineSafe(code string, isArray bool, allowScalarSub bool) bool {
	inSingle, inDouble := false, false
	for j := 0; j < len(code); j++ {
		c := code[j]
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			switch c {
			case '\\':
				if j+1 >= len(code) {
					return false
				}
				j++
			case '"':
				inDouble = false
			case '`':
				return false
			case '$':
				_, end, ok := parsePlainVarRef(code, j)
				if !ok && !isArray && allowScalarSub {
					end, ok = parseSafeScalarSub(code, j)
				}
				if !ok {
					return false
				}
				j = end
			}
			continue
		}
		switch {
		case c == '#':
			// Valid space/tab-preceded comments were already stripped; any
			// remaining unquoted '#' (e.g. )#x or '#x) is not a Bash comment.
			return false
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '\\' || c == '`':
			return false
		case c == '$':
			_, end, ok := parsePlainVarRef(code, j)
			if !ok && !isArray && allowScalarSub {
				end, ok = parseSafeScalarSub(code, j)
			}
			if !ok {
				return false
			}
			j = end
		case strings.IndexByte(";|&<>", c) >= 0:
			return false
		case !isArray && (c == '(' || c == ')'):
			return false
		case isArray && c == '[':
			return false
		}
	}
	return !inSingle && !inDouble
}

// headerScalarLineSafe verifies headerLineSafe and rejects unquoted whitespace
// after the RHS (e.g. prefix assignments like `_a=1 _host=evil` or trailing commands).
func headerScalarLineSafe(code string, allowScalarSub bool) bool {
	if !headerLineSafe(code, false, allowScalarSub) {
		return false
	}
	eq := strings.IndexByte(code, '=')
	if eq < 0 {
		return false
	}
	inSingle, inDouble := false, false
	for j := eq + 1; j < len(code); j++ {
		c := code[j]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				j++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case ' ', '\t':
			return trimASCII(code[j:]) == ""
		}
	}
	return !inSingle && !inDouble
}

// parseSafeScalarSub parses strictly ${IDENT/pat}, ${IDENT/pat/rep},
// ${IDENT//pat}, or ${IDENT//pat/rep} where IDENT matches identCleanRe, pat is
// non-empty [A-Za-z0-9._+-]+, and rep is [A-Za-z0-9._+-]* (no quotes,
// backslashes, $, subscripts, !, @, &, ~, =, globs, or whitespace).
// Used ONLY on default-branch header scalars, never in source*, install=, or arrays.
func parseSafeScalarSub(raw string, j int) (int, bool) {
	if j+4 >= len(raw) || raw[j] != '$' || raw[j+1] != '{' {
		return 0, false
	}
	closeIdx := strings.IndexByte(raw[j+2:], '}')
	if closeIdx <= 0 {
		return 0, false
	}
	inner := raw[j+2 : j+2+closeIdx]
	slash := strings.IndexByte(inner, '/')
	if slash <= 0 {
		return 0, false
	}
	ident := inner[:slash]
	if !identCleanRe.MatchString(ident) {
		return 0, false
	}
	rest := strings.TrimPrefix(inner[slash+1:], "/")
	pat, rep, hasRep := strings.Cut(rest, "/")
	if pat == "" || !isSafeSubToken(pat) {
		return 0, false
	}
	if hasRep && !isSafeSubToken(rep) {
		return 0, false
	}
	return j + 2 + closeIdx, true
}

func isSafeSubToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isASCIIAlnum(c) && c != '.' && c != '_' && c != '+' && c != '-' {
			return false
		}
	}
	return true
}

func hasUnquotedTilde(rhs string) bool {
	if len(rhs) == 0 {
		return false
	}
	if rhs[0] == '\'' || rhs[0] == '"' {
		return false
	}
	return strings.IndexByte(rhs, '~') >= 0
}

// isDynamicBashVar reports whether name is a Bash special or dynamic variable
// whose expansion differs from a literal string assigned to it (e.g. RANDOM
// treats assignment as seeding the PRNG rather than storing a fixed value).
func isDynamicBashVar(name string) bool {
	switch name {
	case "_", "RANDOM", "SRANDOM", "SECONDS", "LINENO",
		"EPOCHSECONDS", "EPOCHREALTIME", "BASHPID", "SHLVL",
		"PPID", "UID", "EUID", "OPTIND", "OPTARG",
		"PWD", "OLDPWD", "HISTCMD", "COMP_WORDBREAKS",
		"GROUPS", "BASH_COMMAND", "FUNCNAME", "DIRSTACK":
		return true
	}
	return false
}

// parseCleanInstall verifies that an `install=` header assignment expands
// strictly through non-ambiguous, non-version literal header variables,
// preventing transitive indirection like `_x="a-$pkgver"; install=$_x.install`.
func parseCleanInstall(code string, vars map[string]string, ambiguous map[string]bool, used map[string]bool) bool {
	trimmed := trimASCII(code)
	_, rhs, found := strings.Cut(trimmed, "=")
	if !found || rhs == "" {
		return false
	}
	rhs = trimASCII(rhs)
	if rhs == "" {
		return false
	}
	nonVerVars := make(map[string]string, len(vars))
	for k, v := range vars {
		if k == "pkgver" || k == "pkgrel" || k == "epoch" {
			continue
		}
		nonVerVars[k] = v
	}
	var out strings.Builder
	for i := 0; i < len(rhs); {
		switch rhs[i] {
		case ' ', '\t':
			return false
		case '\'':
			i++
			start := i
			for i < len(rhs) && rhs[i] != '\'' {
				i++
			}
			if i >= len(rhs) {
				return false
			}
			out.WriteString(rhs[start:i])
			i++
		case '"':
			i++
			start := i
			for i < len(rhs) && rhs[i] != '"' {
				if rhs[i] == '\\' {
					return false
				}
				i++
			}
			if i >= len(rhs) {
				return false
			}
			exp, ok := expandStrictVars(rhs[start:i], nonVerVars, ambiguous, used)
			if !ok {
				return false
			}
			out.WriteString(exp)
			i++
		default:
			if rhs[i] == '$' {
				name, end, ok := parsePlainVarRef(rhs, i)
				if !ok || ambiguous[name] {
					return false
				}
				val, ok := nonVerVars[name]
				if !ok || val == "" || strings.ContainsAny(val, " \t\n*?[]{}~") {
					return false
				}
				if used != nil {
					used[name] = true
				}
				out.WriteString(val)
				i = end + 1
				continue
			}
			if strings.IndexByte("*?[()\\`#;|&<>{}~", rhs[i]) >= 0 {
				return false
			}
			out.WriteByte(rhs[i])
			i++
		}
	}
	return out.Len() > 0
}

// parsePlainVarRef parses strictly $IDENT or ${IDENT} at raw[j:], returning
// the identifier name and the last consumed byte index.
func parsePlainVarRef(raw string, j int) (string, int, bool) {
	if j+1 >= len(raw) {
		return "", 0, false
	}
	if raw[j+1] == '{' {
		end := strings.IndexByte(raw[j+2:], '}')
		if end <= 0 {
			return "", 0, false
		}
		name := raw[j+2 : j+2+end]
		if !identCleanRe.MatchString(name) {
			return "", 0, false
		}
		return name, j + 2 + end, true
	}
	c := raw[j+1]
	if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
		return "", 0, false
	}
	k := j + 2
	for k < len(raw) {
		ch := raw[k]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_') {
			break
		}
		k++
	}
	return raw[j+1 : k], k - 1, true
}

// referencesVersionVar reports whether raw contains a $IDENT or ${IDENT}
// reference to pkgver, pkgrel, or epoch (outside single quotes).
func referencesVersionVar(raw string) bool {
	inSingle, inDouble := false, false
	for j := 0; j < len(raw); j++ {
		c := raw[j]
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				j++
				continue
			}
			if c == '"' {
				inDouble = false
				continue
			}
		} else {
			switch c {
			case '\'':
				inSingle = true
				continue
			case '"':
				inDouble = true
				continue
			case '#':
				if j == 0 || raw[j-1] == ' ' || raw[j-1] == '\t' {
					return false
				}
			}
		}
		if c == '$' {
			name, end, ok := parsePlainVarRef(raw, j)
			if !ok || name == "pkgver" || name == "pkgrel" || name == "epoch" {
				return true
			}
			j = end
		}
	}
	return false
}

func sameFilesAndModes(oldSnap, newSnap *Snapshot) bool {
	if oldSnap == nil || newSnap == nil || len(oldSnap.Modes) != len(newSnap.Modes) {
		return false
	}
	for p, mode := range oldSnap.Modes {
		newMode, ok := newSnap.Modes[p]
		if !ok || newMode != mode || mode == "120000" {
			return false
		}
	}
	return true
}

func trimASCII(s string) string {
	return strings.Trim(s, " \t")
}

func isSumArrayName(name string) bool {
	if name == "" {
		return false
	}
	// Every entry in srcinfo.SumKeys is at most 10 bytes ("sha512sums"), so
	// bounding the '_' scan keeps isSumArrayName strictly O(1) on huge tokens.
	limit := min(len(name), 11)
	base := name
	if idx := strings.IndexByte(name[:limit], '_'); idx >= 0 {
		base = name[:idx]
	} else if len(name) > 10 {
		return false
	}
	return slices.Contains(srcinfo.SumKeys, base)
}

func isSourceKey(key string) bool {
	return key == "source" || strings.HasPrefix(key, "source_")
}

func isCleanMetaKey(key string) bool {
	return key == "pkgver" || key == "pkgrel" || key == "epoch" || isSourceKey(key) || isSumArrayName(key)
}

func validCleanScalar(key, val string) bool {
	switch key {
	case "pkgver":
		// Reject commit-SHA-like pkgver values (all-hex >= 4 chars) so fork-only
		// commits cannot auto-approve via archive/$pkgver URLs.
		return pkgverCleanRe.MatchString(val) && !strings.Contains(val, "..") && !commitSHARe.MatchString(val)
	case "pkgrel":
		return pkgrelCleanRe.MatchString(val)
	case "epoch":
		return epochCleanRe.MatchString(val)
	default:
		return false
	}
}

func hasForbiddenChars(s string, forbidDollar bool) bool {
	chars := "#`\\;|&<>"
	if forbidDollar {
		chars = "#$`\\;|&<>"
	}
	if strings.ContainsAny(s, chars) {
		return true
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\t') || b >= 0x7f {
			return true
		}
	}
	return false
}

func splitASCIIFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t'
	})
}

// parseLiteralScalar parses a strict top-level assignment of pkgver, pkgrel, or
// epoch using paired quotes only (V, 'V', or "V") with no comments or shell chars.
func parseLiteralScalar(raw string) (key, val string, ok bool) {
	if hasForbiddenChars(raw, true) {
		return "", "", false
	}
	s := trimASCII(raw)
	k, rhs, found := strings.Cut(s, "=")
	if !found || (k != "pkgver" && k != "pkgrel" && k != "epoch") {
		return "", "", false
	}
	if rhs == "" || strings.ContainsAny(rhs, " \t") {
		return "", "", false
	}
	val, ok = unwrapPairedQuotes(rhs)
	if !ok || !validCleanScalar(k, val) {
		return "", "", false
	}
	return k, val, true
}

func unwrapPairedQuotes(s string) (string, bool) {
	if len(s) == 0 {
		return "", false
	}
	first := s[0]
	if first == '\'' || first == '"' {
		if len(s) < 2 || s[len(s)-1] != first {
			return "", false
		}
		inner := s[1 : len(s)-1]
		if strings.IndexByte(inner, first) >= 0 {
			return "", false
		}
		return inner, true
	}
	if strings.ContainsAny(s, `'"`) {
		return "", false
	}
	return s, true
}

func validateLiteralSumsSpan(name string, spanLines []string, rawLines []string) ([]string, bool) {
	// Require pure printable ASCII on any trailing/inline '#' comments inside
	// *sums* spans (the lines permitted to change during a clean bump).
	for _, raw := range rawLines {
		_, comment, ok := stripHeaderComment(raw)
		if !ok {
			return nil, false
		}
		for i := 0; i < len(comment); i++ {
			b := comment[i]
			if (b < 0x20 && b != '\t') || b >= 0x7f {
				return nil, false
			}
		}
	}
	var parts []string
	for _, code := range spanLines {
		if hasForbiddenChars(code, true) {
			return nil, false
		}
		if c := trimASCII(code); c != "" {
			parts = append(parts, c)
		}
	}
	joined := strings.Join(parts, " ")
	prefix := name + "=("
	if !strings.HasPrefix(joined, prefix) || !strings.HasSuffix(joined, ")") {
		return nil, false
	}
	inner := trimASCII(joined[len(prefix) : len(joined)-1])
	fields := splitASCIIFields(inner)
	if len(fields) == 0 {
		return nil, false
	}
	digests := make([]string, 0, len(fields))
	for _, tok := range fields {
		if len(tok) < 3 || (tok[0] != '\'' && tok[0] != '"') {
			return nil, false
		}
		val, ok := unwrapPairedQuotes(tok)
		if !ok || !hexDigestRe.MatchString(val) {
			return nil, false
		}
		digests = append(digests, val)
	}
	return digests, true
}

func expandStrictVars(seg string, vars map[string]string, ambiguous map[string]bool, used map[string]bool) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(seg); i++ {
		if seg[i] != '$' {
			b.WriteByte(seg[i])
			continue
		}
		name, end, ok := parsePlainVarRef(seg, i)
		if !ok || ambiguous[name] {
			return "", false
		}
		val, ok := vars[name]
		if !ok {
			return "", false
		}
		if used != nil {
			used[name] = true
		}
		b.WriteString(val)
		i = end
	}
	return b.String(), true
}

func parseSourceSpan(name string, spanLines []string, vars map[string]string, ambiguous map[string]bool, used map[string]bool) ([]string, bool) {
	var parts []string
	for _, raw := range spanLines {
		if hasForbiddenChars(raw, false) {
			return nil, false
		}
		if c := trimASCII(raw); c != "" {
			parts = append(parts, c)
		}
	}
	joined := strings.Join(parts, " ")
	prefix := name + "=("
	if !strings.HasPrefix(joined, prefix) || !strings.HasSuffix(joined, ")") {
		return nil, false
	}
	inner := trimASCII(joined[len(prefix) : len(joined)-1])
	if inner == "" {
		return nil, false
	}
	var out []string
	for i := 0; i < len(inner); {
		for i < len(inner) && (inner[i] == ' ' || inner[i] == '\t') {
			i++
		}
		if i >= len(inner) {
			break
		}
		var word strings.Builder
		for i < len(inner) && inner[i] != ' ' && inner[i] != '\t' {
			switch inner[i] {
			case '\'':
				i++
				start := i
				for i < len(inner) && inner[i] != '\'' {
					i++
				}
				if i >= len(inner) {
					return nil, false
				}
				word.WriteString(inner[start:i])
				i++
			case '"':
				i++
				start := i
				for i < len(inner) && inner[i] != '"' {
					i++
				}
				if i >= len(inner) {
					return nil, false
				}
				exp, ok := expandStrictVars(inner[start:i], vars, ambiguous, used)
				if !ok {
					return nil, false
				}
				word.WriteString(exp)
				i++
			default:
				if inner[i] == '$' {
					name, end, ok := parsePlainVarRef(inner, i)
					if !ok || ambiguous[name] {
						return nil, false
					}
					val, ok := vars[name]
					// Unquoted expansions in Bash undergo word splitting and pathname/brace
					// expansion (and empty values vanish, shifting array indices); fail closed.
					if !ok || val == "" || strings.ContainsAny(val, " \t\n*?[]{}~") {
						return nil, false
					}
					if used != nil {
						used[name] = true
					}
					word.WriteString(val)
					i = end + 1
					continue
				}
				if strings.IndexByte("*?[(){}\x7e", inner[i]) >= 0 {
					return nil, false
				}
				word.WriteByte(inner[i])
				i++
			}
		}
		out = append(out, word.String())
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// rawTextCleanGuards rejects ANSI-C quotes ($'), locale quotes ($"), and
// backticks (`) anywhere in the PKGBUILD, rejects heredocs (<<) in the header
// (before firstFuncLine), verifies every direct assignment across the raw file
// (with \<newline> continuations joined in the tail) to
// pkgver/pkgrel/epoch/install/source*/*sums*/usedVars occurs only on its single
// verified header line, and applies a best-effort bare-word guard in the tail
// (deleting quotes and backslashes, without comment stripping) against
// unprotected references to protected metadata variables (excluding bare
// `install`, which is a standard packaging command, while still catching
// attached option suffixes like `-vsource` or `-vinstall`).
//
// Runtime-constructed variable names (e.g. "${_n}rce") and brace-expanded names
// (e.g. s{ource,}) remain governed by the initial human review of in.Old.
func rawTextCleanGuards(pbText string, firstFuncLine int, allowed map[string]int, usedVars map[string]bool) (bool, string) {
	watched := map[string]bool{
		"pkgver":  true,
		"pkgrel":  true,
		"epoch":   true,
		"install": true,
	}
	for k := range usedVars {
		watched[k] = true
	}
	isIdentStart := func(c byte) bool { return isASCIIAlpha(c) || c == '_' }
	isIdentCont := func(c byte) bool { return isASCIIAlnum(c) || c == '_' }
	isProtectedAssign := func(name string) bool {
		return watched[name] || isSourceKey(name) || isSumArrayName(name)
	}
	// scanProtectedAssigns finds name=, name+=, name[...]=, and name[...]+=
	// in a single O(len(s)) pass (avoiding regexp FindAll EOF rescans on
	// unclosed '[' followed by later '=' tokens).
	scanProtectedAssigns := func(s string, onAssign func(name string) bool) bool {
		var stack []string
		var sinceClose []string
		var inSinceClose map[string]bool
		emitClosed := func(popped string) bool {
			emittedPopped := false
			for _, name := range sinceClose {
				if name == popped {
					emittedPopped = true
				}
				if !onAssign(name) {
					return false
				}
			}
			if popped != "" && !emittedPopped {
				return onAssign(popped)
			}
			return true
		}
		for i := 0; i < len(s); {
			c := s[i]
			if c == '[' {
				stack = append(stack, "")
				i++
				continue
			}
			if c == ']' {
				popped := ""
				if len(stack) > 0 {
					popped = stack[len(stack)-1]
					stack = stack[:len(stack)-1]
				}
				isAssign := (i+1 < len(s) && s[i+1] == '=') || (i+2 < len(s) && s[i+1] == '+' && s[i+2] == '=')
				if isAssign && (len(sinceClose) > 0 || popped != "") {
					if !emitClosed(popped) {
						return false
					}
				}
				if len(sinceClose) > 0 {
					for _, name := range sinceClose {
						delete(inSinceClose, name)
					}
					sinceClose = sinceClose[:0]
				}
				i++
				continue
			}
			if isIdentStart(c) && (i == 0 || !isIdentCont(s[i-1])) {
				start := i
				i++
				for i < len(s) && isIdentCont(s[i]) {
					i++
				}
				name := s[start:i]
				if !isProtectedAssign(name) {
					continue
				}
				if i < len(s) && s[i] == '[' {
					stack = append(stack, name)
					if inSinceClose == nil {
						inSinceClose = map[string]bool{}
					}
					if !inSinceClose[name] {
						inSinceClose[name] = true
						sinceClose = append(sinceClose, name)
					}
					i++
					continue
				}
				if (i < len(s) && s[i] == '=') || (i+1 < len(s) && s[i] == '+' && s[i+1] == '=') {
					if !onAssign(name) {
						return false
					}
				}
				continue
			}
			i++
		}
		return true
	}
	watchedSuffixes := buildSuffixTrie(watched)
	checkTailLine := func(s string, ln int) (bool, string) {
		if strings.Contains(s, "$'") || strings.Contains(s, "$\"") || strings.Contains(s, "`") {
			return false, fmt.Sprintf("PKGBUILD:%d: forbidden shell syntax", ln)
		}
		var assignErr string
		scanProtectedAssigns(s, func(name string) bool {
			defLine, ok := allowed[name]
			if !ok || defLine != ln {
				assignErr = fmt.Sprintf("PKGBUILD:%d: unexpected assignment to protected variable", ln)
				return false
			}
			return true
		})
		if assignErr != "" {
			return false, assignErr
		}
		if tailMentionsBareProtectedVar(s, watched, watchedSuffixes) {
			return false, fmt.Sprintf("PKGBUILD:%d: protected variable referenced without $ in function tail", ln)
		}
		return true, ""
	}
	lines := strings.Split(pbText, "\n")
	if strings.Contains(pbText, "<<") || strings.Contains(pbText, "<\\") {
		if delimLine := firstSuspiciousHeredocLine(lines); delimLine > 0 {
			return false, fmt.Sprintf("PKGBUILD:%d: unsupported or backslash-terminated heredoc delimiter", delimLine)
		}
	}
	for i := 0; i < len(lines); i++ {
		lineNum := i + 1
		raw := lines[i]
		if strings.Contains(raw, "$'") || strings.Contains(raw, "$\"") || strings.Contains(raw, "`") {
			return false, fmt.Sprintf("PKGBUILD:%d: forbidden shell syntax", lineNum)
		}
		if firstFuncLine == 0 || lineNum < firstFuncLine {
			if strings.Contains(raw, "<<") {
				return false, fmt.Sprintf("PKGBUILD:%d: forbidden shell syntax in header", lineNum)
			}
			seenOnLine := map[string]int{}
			var assignErr string
			scanProtectedAssigns(raw, func(name string) bool {
				seenOnLine[name]++
				defLine, ok := allowed[name]
				if !ok || defLine != lineNum || seenOnLine[name] > 1 {
					assignErr = fmt.Sprintf("PKGBUILD:%d: unexpected assignment to protected variable", lineNum)
					return false
				}
				return true
			})
			if assignErr != "" {
				return false, assignErr
			}
			continue
		}

		// Check EVERY physical line in the tail individually AND also check
		// each maximal contiguous continuation block once (always joining from
		// the block start — never skipping '#' lines like `# "; sou\` — and
		// from each line following a '#'-containing continuation line, up to
		// maxContinuationRestarts). Keeps runtime strictly O(len(pbText)).
		if ok, reason := checkTailLine(raw, lineNum); !ok {
			return false, reason
		}
		if endsWithLineContinuation(raw) && (i == firstFuncLine-1 || !endsWithLineContinuation(lines[i-1])) {
			b := i
			for b+1 < len(lines) && endsWithLineContinuation(lines[b]) {
				b++
			}
			if b > i {
				starts := make([]int, 0, maxContinuationRestarts+1)
				starts = append(starts, i)
				for k := i; k < b; k++ {
					if strings.Contains(lines[k], "#") && k+1 < b {
						starts = append(starts, k+1)
						if len(starts) > maxContinuationRestarts {
							return false, fmt.Sprintf("PKGBUILD:%d: excessive comment-continuation chain in function tail", lineNum)
						}
					}
				}
				for _, s := range starts {
					if ok, reason := checkTailLine(joinContinuationRange(lines, s, b), s+1); !ok {
						return false, reason
					}
				}
			}
		}
	}
	return true, ""
}

type suffixTrieNode struct {
	children map[byte]*suffixTrieNode
	terminal bool
}

func buildSuffixTrie(words map[string]bool) *suffixTrieNode {
	root := &suffixTrieNode{}
	for w := range words {
		if w == "" {
			continue
		}
		cur := root
		for i := len(w) - 1; i >= 0; i-- {
			c := w[i]
			if cur.children == nil {
				cur.children = map[byte]*suffixTrieNode{}
			}
			next := cur.children[c]
			if next == nil {
				next = &suffixTrieNode{}
				cur.children[c] = next
			}
			cur = next
		}
		cur.terminal = true
	}
	return root
}

// hasProperSuffix reports whether word[k:] is in the trie for any 1 <= k < len(word),
// running in strictly O(len(word)) time regardless of trie entry lengths.
func (n *suffixTrieNode) hasProperSuffix(word string) bool {
	cur := n
	for i := len(word) - 1; i >= 1 && cur != nil; i-- {
		cur = cur.children[word[i]]
		if cur != nil && cur.terminal {
			return true
		}
	}
	return false
}

// tailMentionsBareProtectedVar is a best-effort defense-in-depth scan over a
// logical tail line (without comment stripping so cross-line quotes, escaped
// blanks, or `#` inside `${...}` cannot hide code). It deletes `'`, `"`, and
// `\` so quote-split or backslash-split tokens collapse into plain words, then
// rejects any protected variable not preceded by `$`, `${`, `${#`, or `${!`
// (excluding bare `install`, while also checking suffixes of `-`-prefixed
// option tokens such as `-vsource`, `-rasource`, or `-vinstall`).
func tailMentionsBareProtectedVar(logical string, watched map[string]bool, watchedSuffixes *suffixTrieNode) bool {
	var b strings.Builder
	b.Grow(len(logical))
	for i := 0; i < len(logical); i++ {
		switch logical[i] {
		case '\'', '"', '\\':
			continue
		default:
			b.WriteByte(logical[i])
		}
	}
	collapsed := b.String()
	for _, loc := range bareWordRe.FindAllStringIndex(collapsed, -1) {
		word := collapsed[loc[0]:loc[1]]
		if word != "install" && (watched[word] || isSourceKey(word) || isSumArrayName(word)) && !precededByDollarRef(collapsed, loc[0]) {
			return true
		}
		// Attached single-dash option forms like `printf -vsource` or
		// `read -rasource` glue option letters onto the variable name directly
		// after a standalone '-'. Skip '--long' flags and hyphenated words like
		// 'pre-uninstall'.
		if loc[0] >= 1 && collapsed[loc[0]-1] == '-' && (loc[0] == 1 || (!isASCIIAlnum(collapsed[loc[0]-2]) && collapsed[loc[0]-2] != '_' && collapsed[loc[0]-2] != '-')) {
			if watchedSuffixes.hasProperSuffix(word) {
				return true
			}
			for k := 1; k < len(word); k++ {
				if isSourceKey(word[k:]) || isSumArrayName(word[k:]) {
					return true
				}
			}
		}
	}
	return false
}

func endsWithLineContinuation(s string) bool {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

func precededByDollarRef(s string, start int) bool {
	if start >= 1 && s[start-1] == '$' {
		return true
	}
	if start >= 2 && s[start-2] == '$' && s[start-1] == '{' {
		return true
	}
	if start >= 3 && s[start-3] == '$' && s[start-2] == '{' && (s[start-1] == '#' || s[start-1] == '!') {
		return true
	}
	return false
}

func pbSumsMatchSRCINFO(pbSums map[string][]string, si *srcinfo.SRCINFO) bool {
	if si == nil {
		return false
	}
	siKeys := sumKeys(si.Base)
	if len(pbSums) != len(siKeys) {
		return false
	}
	for _, k := range siKeys {
		pbVals, ok := pbSums[k]
		if !ok || !slices.Equal(pbVals, si.Base[k]) {
			return false
		}
	}
	return true
}

func pbSourcesMatchSRCINFO(pbSrcs map[string][]string, si *srcinfo.SRCINFO) bool {
	if si == nil {
		return false
	}
	siKeys := sourceKeys(si.Base)
	if len(pbSrcs) != len(siKeys) {
		return false
	}
	for _, k := range siKeys {
		pbVals, ok := pbSrcs[k]
		if !ok || !slices.Equal(pbVals, si.Base[k]) {
			return false
		}
	}
	return true
}

func srcinfoParity(oldS, newS *srcinfo.SRCINFO, oldPkgver, newPkgver string) (bool, string) {
	if oldS == nil || newS == nil || oldS.PkgBase != newS.PkgBase || len(oldS.Packages) != len(newS.Packages) {
		return false, ".SRCINFO pkgbase or split package list changed"
	}
	if !fieldMapsEqualExcludingMeta(oldS.Base, newS.Base, oldPkgver, newPkgver) {
		return false, ".SRCINFO metadata changed outside version, sources, and checksums"
	}
	for i := range oldS.Packages {
		if oldS.Packages[i].Name != newS.Packages[i].Name || !fieldMapsEqualExact(oldS.Packages[i].Fields, newS.Packages[i].Fields) {
			return false, ".SRCINFO split package metadata changed"
		}
	}

	oldSumKeys := sumKeys(oldS.Base)
	newSumKeys := sumKeys(newS.Base)
	if !slices.Equal(oldSumKeys, newSumKeys) {
		return false, ".SRCINFO checksum array keys changed"
	}
	for _, sk := range newSumKeys {
		ov, nv := oldS.Base[sk], newS.Base[sk]
		if len(nv) == 0 || len(ov) != len(nv) {
			return false, ".SRCINFO checksum array length changed"
		}
		for _, v := range nv {
			if !hexDigestRe.MatchString(v) {
				return false, ".SRCINFO contains a non-hex checksum"
			}
		}
		if len(newS.Base[correspondingSourceKey(sk)]) != len(nv) {
			return false, ".SRCINFO checksum count does not match source count"
		}
	}

	oldSrcKeys := sourceKeys(oldS.Base)
	newSrcKeys := sourceKeys(newS.Base)
	if !slices.Equal(oldSrcKeys, newSrcKeys) {
		return false, ".SRCINFO source array keys changed"
	}
	for _, srcKey := range oldSrcKeys {
		ov, nv := oldS.Base[srcKey], newS.Base[srcKey]
		if len(ov) != len(nv) {
			return false, ".SRCINFO source array length changed"
		}
		archSuffix := strings.TrimPrefix(srcKey, "source")
		for i := range ov {
			if !cleanSourceSubst(ov[i], nv[i], oldPkgver, newPkgver) {
				return false, ".SRCINFO source URL changed beyond pkgver substitution"
			}
			// Compare both raw and decoded URL components (ignoring any local
			// filename:: prefix) so renaming filename-$pkgver::https://same-url
			// or alternating percent-escape spellings cannot swap a digest for an
			// unchanged remote URL.
			if sourceURLPart(ov[i]) == sourceURLPart(nv[i]) || sourceURLDecodedEqual(ov[i], nv[i]) {
				for _, sk := range newSumKeys {
					if correspondingSourceKey(sk) == "source"+archSuffix && oldS.Base[sk][i] != newS.Base[sk][i] {
						return false, ".SRCINFO checksum changed for an unchanged source URL"
					}
				}
			}
		}
	}
	return true, ""
}

func sourceURLPart(raw string) string {
	if _, u, ok := strings.Cut(raw, "::"); ok {
		return u
	}
	return raw
}

func sourceURLDecodedEqual(oldRaw, newRaw string) bool {
	ou, err1 := url.Parse(sourceURLPart(oldRaw))
	nu, err2 := url.Parse(sourceURLPart(newRaw))
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(ou.Scheme, nu.Scheme) &&
		strings.EqualFold(ou.Host, nu.Host) &&
		ou.Opaque == nu.Opaque &&
		ou.User.String() == nu.User.String() &&
		ou.Path == nu.Path &&
		ou.RawQuery == nu.RawQuery &&
		ou.Fragment == nu.Fragment
}

func correspondingSourceKey(sumKey string) string {
	if _, arch, hasArch := strings.Cut(sumKey, "_"); hasArch {
		return "source_" + arch
	}
	return "source"
}

func fieldMapsEqualExact(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if bv, ok := b[k]; !ok || !slices.Equal(av, bv) {
			return false
		}
	}
	return true
}

func providesCleanMatch(oldVals, newVals []string, oldPkgver, newPkgver string) bool {
	if len(oldVals) != len(newVals) {
		return false
	}
	for i := range oldVals {
		if oldVals[i] == newVals[i] {
			continue
		}
		oldName, oldVer, oldOK := strings.Cut(oldVals[i], "=")
		newName, newVer, newOK := strings.Cut(newVals[i], "=")
		if !oldOK || !newOK || oldName == "" || oldName != newName || oldVer != oldPkgver || newVer != newPkgver {
			return false
		}
	}
	return true
}

func fieldMapsEqualExcludingMeta(a, b map[string][]string, oldPkgver, newPkgver string) bool {
	for k, av := range a {
		if isCleanMetaKey(k) {
			continue
		}
		bv, ok := b[k]
		if !ok {
			return false
		}
		if k == "provides" {
			if !providesCleanMatch(av, bv, oldPkgver, newPkgver) {
				return false
			}
			continue
		}
		if !slices.Equal(av, bv) {
			return false
		}
	}
	for k := range b {
		if isCleanMetaKey(k) {
			continue
		}
		if _, ok := a[k]; !ok {
			return false
		}
	}
	return true
}

func sourceKeys(m map[string][]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if isSourceKey(k) {
			out = append(out, k)
		}
	}
	return out
}

func sumKeys(m map[string][]string) []string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if isSumArrayName(k) {
			out = append(out, k)
		}
	}
	return out
}

func cleanSourceSubst(oldRaw, newRaw, oldPkgver, newPkgver string) bool {
	if oldRaw == newRaw {
		return true
	}
	oldName, oldURL, oldHasName := strings.Cut(oldRaw, "::")
	newName, newURL, newHasName := strings.Cut(newRaw, "::")
	if oldHasName != newHasName {
		return false
	}
	if !oldHasName {
		oldURL, newURL = oldRaw, newRaw
	} else {
		if strings.Contains(newName, "/") || strings.Contains(newName, "..") {
			return false
		}
		if newName != strings.ReplaceAll(oldName, oldPkgver, newPkgver) {
			return false
		}
	}
	oldSrc := srcinfo.Source{URL: oldURL}
	newSrc := srcinfo.Source{URL: newURL}
	if !oldSrc.Remote() || !newSrc.Remote() || oldSrc.VCS() || newSrc.VCS() {
		return false
	}
	ou, err1 := url.Parse(oldURL)
	nu, err2 := url.Parse(newURL)
	if err1 != nil || err2 != nil || ou.Scheme == "" || ou.Host == "" {
		return false
	}
	if ou.Scheme != nu.Scheme || ou.Host != nu.Host {
		return false
	}
	if ou.Opaque != nu.Opaque || ou.User.String() != nu.User.String() {
		return false
	}
	if hasAmbiguousURLPath(ou) || hasAmbiguousURLPath(nu) {
		return false
	}
	if nu.EscapedPath() != strings.ReplaceAll(ou.EscapedPath(), oldPkgver, newPkgver) {
		return false
	}
	if nu.Path != strings.ReplaceAll(ou.Path, oldPkgver, newPkgver) {
		return false
	}
	return nu.RawQuery == ou.RawQuery && nu.Fragment == ou.Fragment
}

// hasAmbiguousURLPath rejects dot-segments ('.', '..'), percent-encoded dots
// (%2e), and backslashes in URL paths so libcurl path normalization (e.g.
// /v1.2.0/../item -> /item) cannot disguise an unchanged download URL as a
// version-dependent URL and permit a checksum swap.
func hasAmbiguousURLPath(u *url.URL) bool {
	esc := strings.ToLower(u.EscapedPath())
	if strings.Contains(esc, "%2e") || strings.Contains(esc, "%2f") || strings.Contains(esc, "%5c") || strings.Contains(u.Path, "\\") {
		return true
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// VerCmp compares two Arch Linux package versions ([epoch:]pkgver[-pkgrel])
// following libalpm's alpm_pkg_vercmp rules, returning -1, 0, or 1.
func VerCmp(a, b string) int {
	if a == b {
		return 0
	}
	ea, va, ra := parseEVR(a)
	eb, vb, rb := parseEVR(b)
	if c := rpmVerCmp(ea, eb); c != 0 {
		return c
	}
	if c := rpmVerCmp(va, vb); c != 0 {
		return c
	}
	if ra != "" && rb != "" {
		return rpmVerCmp(ra, rb)
	}
	return 0
}

func parseEVR(s string) (epoch, ver, rel string) {
	epoch = "0"
	i := 0
	for i < len(s) && isASCIIDigit(s[i]) {
		i++
	}
	if i > 0 && i < len(s) && s[i] == ':' {
		epoch = s[:i]
		s = s[i+1:]
	}
	if dash := strings.LastIndexByte(s, '-'); dash >= 0 {
		return epoch, s[:dash], s[dash+1:]
	}
	return epoch, s, ""
}

func rpmVerCmp(a, b string) int {
	if a == b {
		return 0
	}
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		i0, j0 := i, j
		for i < len(a) && !isASCIIAlnum(a[i]) {
			i++
		}
		for j < len(b) && !isASCIIAlnum(b[j]) {
			j++
		}
		if i == len(a) || j == len(b) {
			break
		}
		if i-i0 != j-j0 {
			if i-i0 < j-j0 {
				return -1
			}
			return 1
		}
		aNum := isASCIIDigit(a[i])
		bNum := isASCIIDigit(b[j])
		if aNum != bNum {
			if aNum {
				return 1
			}
			return -1
		}
		iEnd, jEnd := i, j
		if aNum {
			for iEnd < len(a) && isASCIIDigit(a[iEnd]) {
				iEnd++
			}
			for jEnd < len(b) && isASCIIDigit(b[jEnd]) {
				jEnd++
			}
			sa := strings.TrimLeft(a[i:iEnd], "0")
			sb := strings.TrimLeft(b[j:jEnd], "0")
			if len(sa) != len(sb) {
				if len(sa) > len(sb) {
					return 1
				}
				return -1
			}
			if c := strings.Compare(sa, sb); c != 0 {
				return c
			}
		} else {
			for iEnd < len(a) && isASCIIAlpha(a[iEnd]) {
				iEnd++
			}
			for jEnd < len(b) && isASCIIAlpha(b[jEnd]) {
				jEnd++
			}
			if c := strings.Compare(a[i:iEnd], b[j:jEnd]); c != 0 {
				return c
			}
		}
		i, j = iEnd, jEnd
	}
	if i == len(a) && j == len(b) {
		return 0
	}
	if (i == len(a) && !isASCIIAlpha(b[j])) || (i < len(a) && isASCIIAlpha(a[i])) {
		return -1
	}
	return 1
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
func isASCIIAlpha(c byte) bool { return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') }
func isASCIIAlnum(c byte) bool { return isASCIIDigit(c) || isASCIIAlpha(c) }
