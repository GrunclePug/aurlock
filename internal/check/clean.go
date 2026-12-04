package check

import (
	"bytes"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/grunclepug/aurlock/internal/srcinfo"
)

var (
	pkgverCleanRe  = regexp.MustCompile(`^[A-Za-z0-9._+]+$`)
	commitSHARe    = regexp.MustCompile(`^[0-9a-fA-F]{4,}$`)
	pkgrelCleanRe  = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	epochCleanRe   = regexp.MustCompile(`^[0-9]+$`)
	hexDigestRe    = regexp.MustCompile(`^[0-9a-fA-F]{32,128}$`)
	identCleanRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerFuncRe   = regexp.MustCompile(`^(?:function[ \t]+)?([A-Za-z_][\w-]*)[ \t]*\([ \t]*\)`)
	headerArrayRe  = regexp.MustCompile(`^([A-Za-z_]\w*)(\+?)=\(`)
	headerScalarRe = regexp.MustCompile(`^([A-Za-z_]\w*)(\+?)=`)
	pkgverFuncRe   = regexp.MustCompile(`(?m)(?:^[ \t]*|[;&|][ \t]*)(?:(?:function[ \t]+)?pkgver[ \t]*\([ \t]*\)|function[ \t]+pkgver(?:[ \t({]|\r?$))`)
	rawAssignRe    = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])([A-Za-z_][A-Za-z0-9_]*)(?:\[[^\]]*\])?\+?=`)
)

// HasPkgverFunc reports whether a PKGBUILD defines a dynamic pkgver() function.
func HasPkgverFunc(pb []byte) bool {
	return pkgverFuncRe.Match(pb)
}

// IsCleanBump reports whether an update qualifies for unattended --approve-clean.
// It fails closed on any ambiguity: only an existing offline ancestor update with
// zero red flags, zero NUL bytes / binary diffs, unchanged file modes, pure
// top-level literal pkgver/pkgrel/epoch and checksum changes (with the new
// version strictly newer than the old under Arch vercmp, and never swapping a
// checksum on an unchanged source URL), byte-identical function tail, and full
// .SRCINFO parity passes.
func IsCleanBump(in Input, flags []Flag, isAncestor bool, onlineGrant bool) bool {
	if !in.Update() || !isAncestor || onlineGrant || len(flags) > 0 {
		return false
	}
	if len(in.Diffs) == 0 {
		return false
	}
	for f, d := range in.Diffs {
		if f != "PKGBUILD" && f != ".SRCINFO" {
			return false
		}
		if d.Binary || (len(d.Added) == 0 && len(d.Removed) == 0) {
			return false
		}
	}
	if !sameFilesAndModes(in.Old, in.New) {
		return false
	}
	oldPBBytes, okOldPB := in.Old.Files["PKGBUILD"]
	newPBBytes, okNewPB := in.New.Files["PKGBUILD"]
	oldSIBytes, okOldSI := in.Old.Files[".SRCINFO"]
	newSIBytes, okNewSI := in.New.Files[".SRCINFO"]
	if !okOldPB || !okNewPB || !okOldSI || !okNewSI {
		return false
	}
	if bytes.IndexByte(oldPBBytes, 0) >= 0 || bytes.IndexByte(newPBBytes, 0) >= 0 ||
		bytes.IndexByte(oldSIBytes, 0) >= 0 || bytes.IndexByte(newSIBytes, 0) >= 0 {
		return false
	}
	if HasPkgverFunc(oldPBBytes) || HasPkgverFunc(newPBBytes) {
		return false
	}

	oldPB, ok := parseCleanPKGBUILD(string(oldPBBytes))
	if !ok {
		return false
	}
	newPB, ok := parseCleanPKGBUILD(string(newPBBytes))
	if !ok {
		return false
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
		return false
	}
	if !validCleanScalar("pkgver", oldPkgver) || !validCleanScalar("pkgver", newPkgver) ||
		!validCleanScalar("pkgrel", oldPkgrel) || !validCleanScalar("pkgrel", newPkgrel) {
		return false
	}
	if oldEpoch != "" && !validCleanScalar("epoch", oldEpoch) {
		return false
	}
	if newEpoch != "" && !validCleanScalar("epoch", newEpoch) {
		return false
	}
	if oldPB.scalars["pkgver"] != oldPkgver || newPB.scalars["pkgver"] != newPkgver {
		return false
	}
	if oldPB.scalars["pkgrel"] != oldPkgrel || newPB.scalars["pkgrel"] != newPkgrel {
		return false
	}
	if oldPB.scalars["epoch"] != oldEpoch || newPB.scalars["epoch"] != newEpoch {
		return false
	}
	if oldPkgver == newPkgver && oldEpoch == newEpoch {
		return false
	}
	if VerCmp(in.New.SRCINFO.Version(), in.Old.SRCINFO.Version()) <= 0 {
		return false
	}

	// Every changed PKGBUILD line must belong to a verified literal pkgver,
	// pkgrel, epoch, or *sums* header assignment.
	if d, ok := in.Diffs["PKGBUILD"]; ok {
		for _, c := range d.Removed {
			if !oldPB.cleanMetaLines[c.Num] {
				return false
			}
		}
		for _, c := range d.Added {
			if !newPB.cleanMetaLines[c.Num] {
				return false
			}
		}
	}

	if !pbSumsMatchSRCINFO(oldPB.sums, in.Old.SRCINFO) || !pbSumsMatchSRCINFO(newPB.sums, in.New.SRCINFO) {
		return false
	}
	if !pbSourcesMatchSRCINFO(oldPB.sources, in.Old.SRCINFO) || !pbSourcesMatchSRCINFO(newPB.sources, in.New.SRCINFO) {
		return false
	}
	if (oldPB.firstFuncLine == 0) != (newPB.firstFuncLine == 0) || oldPB.tail != newPB.tail {
		return false
	}
	if !rawTextCleanGuards(string(oldPBBytes), oldPB.defLines, oldPB.usedVars) {
		return false
	}
	if !rawTextCleanGuards(string(newPBBytes), newPB.defLines, newPB.usedVars) {
		return false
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

func parseCleanPKGBUILD(raw string) (*cleanPKGBUILD, bool) {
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
			spanLines, nextIdx, ok := consumeCleanArraySpan(lines, i)
			if !ok {
				return nil, false
			}
			i = nextIdx
			switch {
			case isSumArrayName(name):
				if isAppend || seen[name] {
					return nil, false
				}
				digests, ok := validateLiteralSumsSpan(name, spanLines)
				if !ok {
					return nil, false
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
					return nil, false
				}
				srcs, ok := parseSourceSpan(name, spanLines, vars, ambiguous, pb.usedVars)
				if !ok {
					return nil, false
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
			if isSourceKey(name) || isSumArrayName(name) || !headerScalarLineSafe(rawLine) {
				return nil, false
			}
			switch name {
			case "install":
				if seen["install"] || isAppend || referencesVersionVar(rawLine) {
					return nil, false
				}
				pb.defLines["install"] = lineNum
				seen["install"] = true
				ambiguous["install"] = true
			case "pkgver", "pkgrel", "epoch":
				if seen[name] || isAppend {
					return nil, false
				}
				k, val, ok := parseLiteralScalar(rawLine)
				if !ok || k != name {
					return nil, false
				}
				pb.scalars[name] = val
				vars[name] = val
				pb.defLines[name] = lineNum
				seen[name] = true
				pb.cleanMetaLines[lineNum] = true
			default:
				if seen[name] || isAppend || hasForbiddenChars(rawLine, true) {
					ambiguous[name] = true
					delete(vars, name)
					seen[name] = true
				} else {
					seen[name] = true
					_, rhs, _ := strings.Cut(trimmed, "=")
					if val, ok := unwrapPairedQuotes(rhs); ok {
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
		return nil, false
	}
	return pb, true
}

// consumeCleanArraySpan reads a single- or multi-line top-level array assignment
// starting at lines[start], checking headerLineSafe on every line and ensuring
// only whitespace or a '#' comment follows the closing ')'.
func consumeCleanArraySpan(lines []string, start int) ([]string, int, bool) {
	depth := 0
	for i := start; i < len(lines); i++ {
		raw := lines[i]
		if !headerLineSafe(raw, true) {
			return nil, 0, false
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
					j++
					continue
				}
				if c == '"' {
					inDouble = false
				}
				continue
			}
			switch c {
			case '#':
				if j == 0 || raw[j-1] == ' ' || raw[j-1] == '\t' || raw[j-1] == '(' {
					j = len(raw) // rest of line is comment
				}
			case '\'':
				inSingle = true
			case '"':
				inDouble = true
			case '(':
				depth++
				if depth > 1 {
					return nil, 0, false
				}
			case ')':
				depth--
				if depth != 0 {
					return nil, 0, false
				}
				rest := trimASCII(raw[j+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return nil, 0, false
				}
				return lines[start : i+1], i + 1, true
			}
		}
		if depth == 0 {
			return nil, 0, false
		}
	}
	return nil, 0, false
}

// headerLineSafe enforces a zero-side-effect subset of Bash for every top-level
// header line: no control chars, no backticks, no unquoted backslashes or shell
// operators, every '$' outside single quotes strictly $IDENT or ${IDENT}, and
// no unquoted '[' inside array spans.
func headerLineSafe(raw string, isArray bool) bool {
	inSingle, inDouble := false, false
	for j := 0; j < len(raw); j++ {
		c := raw[j]
		if (c < 0x20 && c != '\t' && c != '\r') || c == 0x7f {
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
				if j+1 >= len(raw) {
					return false
				}
				j++
			case '"':
				inDouble = false
			case '`':
				return false
			case '$':
				_, end, ok := parsePlainVarRef(raw, j)
				if !ok {
					return false
				}
				j = end
			}
			continue
		}
		switch {
		case c == '#' && (j == 0 || strings.IndexByte(" \t;|&(", raw[j-1]) >= 0):
			return true
		case c == '\'':
			inSingle = true
		case c == '"':
			inDouble = true
		case c == '\\' || c == '`':
			return false
		case c == '$':
			_, end, ok := parsePlainVarRef(raw, j)
			if !ok {
				return false
			}
			j = end
		case strings.IndexByte(";|&<>", c) >= 0:
			return false
		case isArray && c == '[':
			return false
		}
	}
	return !inSingle && !inDouble
}

// headerScalarLineSafe verifies headerLineSafe and rejects unquoted whitespace
// after the RHS (e.g. prefix assignments like `_a=1 _host=evil` or trailing commands).
func headerScalarLineSafe(raw string) bool {
	if !headerLineSafe(raw, false) {
		return false
	}
	eq := strings.IndexByte(raw, '=')
	if eq < 0 {
		return false
	}
	inSingle, inDouble := false, false
	for j := eq + 1; j < len(raw); j++ {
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
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case ' ', '\t', '\r':
			rest := trimASCII(raw[j:])
			return rest == "" || strings.HasPrefix(rest, "#")
		}
	}
	return !inSingle && !inDouble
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
	return strings.Trim(s, " \t\r")
}

func isSumArrayName(name string) bool {
	if name == "" {
		return false
	}
	base, _, _ := strings.Cut(name, "_")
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
		if (b < 0x20 && b != '\t' && b != '\r') || b >= 0x7f {
			return true
		}
	}
	return false
}

func splitASCIIFields(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\r'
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

func validateLiteralSumsSpan(name string, spanLines []string) ([]string, bool) {
	var parts []string
	for _, raw := range spanLines {
		if hasForbiddenChars(raw, true) {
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
		for i < len(inner) && (inner[i] == ' ' || inner[i] == '\t' || inner[i] == '\r') {
			i++
		}
		if i >= len(inner) {
			break
		}
		var word strings.Builder
		for i < len(inner) && inner[i] != ' ' && inner[i] != '\t' && inner[i] != '\r' {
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
				start := i
				for i < len(inner) && inner[i] != ' ' && inner[i] != '\t' && inner[i] != '\r' && inner[i] != '\'' && inner[i] != '"' {
					if strings.IndexByte("*?[()", inner[i]) >= 0 {
						return nil, false
					}
					i++
				}
				exp, ok := expandStrictVars(inner[start:i], vars, ambiguous, used)
				if !ok {
					return nil, false
				}
				word.WriteString(exp)
			}
		}
		out = append(out, word.String())
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// rawTextCleanGuards rejects heredocs (<<), ANSI-C quotes ($'), and backticks
// (`) anywhere in the PKGBUILD, and verifies every assignment in the raw file
// to pkgver/pkgrel/epoch/install, any variable expanded in source*, any
// source* key, or any *sums* key occurs only on its single verified header line.
func rawTextCleanGuards(pbText string, allowed map[string]int, usedVars map[string]bool) bool {
	if strings.Contains(pbText, "<<") || strings.Contains(pbText, "$'") || strings.Contains(pbText, "`") {
		return false
	}
	watched := map[string]bool{
		"pkgver":  true,
		"pkgrel":  true,
		"epoch":   true,
		"install": true,
	}
	for k := range usedVars {
		watched[k] = true
	}
	for i, raw := range strings.Split(pbText, "\n") {
		lineNum := i + 1
		seenOnLine := map[string]int{}
		for _, m := range rawAssignRe.FindAllStringSubmatch(raw, -1) {
			name := m[1]
			if !watched[name] && !isSourceKey(name) && !isSumArrayName(name) {
				continue
			}
			seenOnLine[name]++
			defLine, ok := allowed[name]
			if !ok || defLine != lineNum || seenOnLine[name] > 1 {
				return false
			}
		}
	}
	return true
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

func srcinfoParity(oldS, newS *srcinfo.SRCINFO, oldPkgver, newPkgver string) bool {
	if oldS == nil || newS == nil || oldS.PkgBase != newS.PkgBase || len(oldS.Packages) != len(newS.Packages) {
		return false
	}
	if !fieldMapsEqualExcludingMeta(oldS.Base, newS.Base, oldPkgver, newPkgver) {
		return false
	}
	for i := range oldS.Packages {
		if oldS.Packages[i].Name != newS.Packages[i].Name || !fieldMapsEqualExact(oldS.Packages[i].Fields, newS.Packages[i].Fields) {
			return false
		}
	}

	oldSumKeys := sumKeys(oldS.Base)
	newSumKeys := sumKeys(newS.Base)
	if !slices.Equal(oldSumKeys, newSumKeys) {
		return false
	}
	for _, sk := range newSumKeys {
		ov, nv := oldS.Base[sk], newS.Base[sk]
		if len(nv) == 0 || len(ov) != len(nv) {
			return false
		}
		for _, v := range nv {
			if !hexDigestRe.MatchString(v) {
				return false
			}
		}
		if len(newS.Base[correspondingSourceKey(sk)]) != len(nv) {
			return false
		}
	}

	oldSrcKeys := sourceKeys(oldS.Base)
	newSrcKeys := sourceKeys(newS.Base)
	if !slices.Equal(oldSrcKeys, newSrcKeys) {
		return false
	}
	for _, srcKey := range oldSrcKeys {
		ov, nv := oldS.Base[srcKey], newS.Base[srcKey]
		if len(ov) != len(nv) {
			return false
		}
		archSuffix := strings.TrimPrefix(srcKey, "source")
		for i := range ov {
			if !cleanSourceSubst(ov[i], nv[i], oldPkgver, newPkgver) {
				return false
			}
			if ov[i] == nv[i] {
				for _, sk := range newSumKeys {
					if correspondingSourceKey(sk) == "source"+archSuffix && oldS.Base[sk][i] != newS.Base[sk][i] {
						return false
					}
				}
			}
		}
	}
	return true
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
	if !strings.EqualFold(ou.Scheme, nu.Scheme) || !strings.EqualFold(ou.Host, nu.Host) {
		return false
	}
	if ou.Opaque != nu.Opaque || ou.User.String() != nu.User.String() {
		return false
	}
	if nu.Path != strings.ReplaceAll(ou.Path, oldPkgver, newPkgver) {
		return false
	}
	return nu.RawQuery == ou.RawQuery && nu.Fragment == ou.Fragment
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
