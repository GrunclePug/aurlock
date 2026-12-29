// Package testaur is a fake AUR and fake system commands for tests. The
// AUR serves git over HTTP with git http-backend and the RPC from memory,
// both under one URL like the real one. The commands (pacman, sudo, bwrap,
// claude, gpg) record their arguments and never touch the system.
package testaur

import (
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/grunclepug/rig/teststub"
)

type AUR struct {
	t         testing.TB
	Dir       string
	URL       string
	mu        sync.Mutex
	info      map[string]map[string]any
	infoCalls int
}

// Isolate keeps git in tests away from the user's configuration.
func Isolate(t testing.TB) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func New(t testing.TB) *AUR {
	Isolate(t)
	a := &AUR{t: t, Dir: t.TempDir(), info: map[string]map[string]any{}}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /rpc/v5/info", a.serveInfo)
	mux.Handle("/", &cgi.Handler{
		Path:       git,
		Args:       []string{"http-backend"},
		Env:        []string{"GIT_PROJECT_ROOT=" + filepath.Join(a.Dir, "repos"), "GIT_HTTP_EXPORT_ALL=1"},
		InheritEnv: []string{"PATH", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM"},
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a.URL = srv.URL
	return a
}

func (a *AUR) serveInfo(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.infoCalls++
	results := []map[string]any{}
	for _, name := range r.URL.Query()["arg[]"] {
		if p, ok := a.info[name]; ok {
			results = append(results, p)
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"version": 5, "type": "multiinfo", "resultcount": len(results), "results": results})
}

func (a *AUR) InfoCalls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.infoCalls
}

type Package struct {
	Name, Base, Version string
	Maintainer          string // "" for orphaned
	FirstSubmitted      int64
}

func (a *AUR) SetInfo(p Package) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var m any
	if p.Maintainer != "" {
		m = p.Maintainer
	}
	a.info[p.Name] = map[string]any{
		"Name": p.Name, "PackageBase": p.Base, "Version": p.Version, "Maintainer": m,
		"FirstSubmitted": p.FirstSubmitted, "OutOfDate": nil,
	}
}

func (a *AUR) git(dir string, args ...string) string {
	a.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_NAME=aur", "GIT_COMMITTER_EMAIL=aur@aur.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		a.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Commit changes files of a package base (an empty content deletes the
// file), commits them as author ("Name <email>") and pushes. It returns
// the new commit.
func (a *AUR) Commit(base, author string, files map[string]string) string {
	a.t.Helper()
	work := filepath.Join(a.Dir, "work", base)
	bare := filepath.Join(a.Dir, "repos", base+".git")
	if _, err := os.Stat(bare); err != nil {
		os.MkdirAll(work, 0o755)
		a.git("", "init", "-q", "-b", "master", work)
		a.git("", "init", "-q", "--bare", "-b", "master", bare)
	}
	for name, content := range files {
		path := filepath.Join(work, name)
		if content == "" {
			os.Remove(path)
			continue
		}
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			a.t.Fatal(err)
		}
	}
	a.git(work, "add", "-A")
	a.git(work, "commit", "-q", "--allow-empty", "--author", author, "-m", "update")
	a.git(work, "push", "-q", bare, "HEAD:master")
	return a.git(work, "rev-parse", "HEAD")
}

// Fakes installs the fake commands into a teststub.Env, prepends its BinDir
// to PATH via t.Setenv, and points FAKE_STATE at its StateDir. Logged commands
// record invocations in LogPath; pacman's database lives in StateDir/installed
// ("name version" lines) and StateDir/repo (one name per line). Build failures
// are simulated by StateDir/fetch-fails or StateDir/build-fails, whose content
// becomes the output; a build copies its PKGBUILD to StateDir/built. pacman
// -U fails if StateDir/install-fails exists, and refuses to replace the
// packages in StateDir/conflicts unless it may ask, which it does on stdin.
// StateDir/explicit names packages that aren't dependencies (explicit-in-build
// takes its place during a build), and -Q fails if
// StateDir/query-fails exists. claude answers with StateDir/claude-answer, or else that all is well.
func Fakes(t testing.TB) *teststub.Env {
	t.Helper()
	stubs := teststub.New(t)
	for name, body := range loggedScripts {
		stubs.WriteLogged(name, body)
	}
	for name, body := range rawScripts {
		stubs.Write(name, body)
	}
	t.Setenv("FAKE_STATE", stubs.StateDir)
	stubs.PrependPATH()
	return stubs
}

var loggedScripts = map[string]string{
	"sudo": `while [ "$1" = "-n" ] || [ "$1" = "--" ]; do shift; done
if [ -f "$FAKE_STATE/sudo-says" ]; then
	cat "$FAKE_STATE/sudo-says" >&2
	if [ -p /proc/self/fd/2 ]; then kind="a pipe"; else kind="a file"; fi
	for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
		[ -f "$FAKE_STATE/sudo-seen" ] && { kind="$kind, seen while it ran"; break; }
		sleep 0.1
	done
	echo "$kind" > "$FAKE_STATE/sudo-stderr"
fi
exec "$@"
`,
	"pacman": `s=$FAKE_STATE
touch "$s/installed" "$s/repo"
op=$1
shift
[ "$1" = -- ] && shift
remove() {
	grep -v "^$1 " "$s/installed" > "$s/installed.new"
	mv "$s/installed.new" "$s/installed"
}
case "$op" in
-Q)
	[ -f "$s/query-fails" ] && { echo "error: could not open database" >&2; exit 1; }
	cat "$s/installed" ;;
-Qm)
	rc=1
	while read -r n v; do
		grep -qx "$n" "$s/repo" || { echo "$n $v"; rc=0; }
	done < "$s/installed"
	exit $rc ;;
-Qd)
	rc=1
	while read -r n v; do
		grep -qx "$n" "$s/explicit" 2>/dev/null || { echo "$n $v"; rc=0; }
	done < "$s/installed"
	exit $rc ;;
-T)
	rc=0
	for d; do
		n=${d%%[<>=]*}
		grep -q "^$n " "$s/installed" || { echo "$d"; rc=127; }
	done
	exit $rc ;;
-Sp)
	for d; do :; done
	grep -qx "${d%%[<>=]*}" "$s/repo" || { echo "error: target not found: $d" >&2; exit 1; } ;;
-S)
	for a; do
		case "$a" in -*) ;; *) n=${a%%[<>=]*}; remove "$n"; echo "$n 1.0-1" >> "$s/installed" ;; esac
	done ;;
-U)
	[ -f "$s/install-fails" ] && { cat "$s/install-fails" >&2; exit 1; }
	if [ -f "$s/conflicts" ]; then
		c=$(cat "$s/conflicts")
		case " $* " in *" --noconfirm "*)
			echo "error: failed to prepare transaction (conflicting dependencies)" >&2
			echo ":: new and $c are in conflict" >&2
			exit 1 ;;
		esac
		printf ':: new and %s are in conflict. Remove %s? [y/N] ' "$c" "$c"
		read -r answer
		[ "$answer" = y ] || { echo "error: unresolvable package conflicts detected" >&2; exit 1; }
		remove "$c"
	fi
	for a; do
		case "$a" in -*) continue ;; esac
		f=$(basename "$a" | sed 's/\.pkg\.tar.*//')
		n=$(echo "$f" | sed -E 's/-[^-]+-[^-]+-[^-]+$//')
		v=$(echo "$f" | sed -E 's/^.*-([^-]+-[^-]+)-[^-]+$/\1/')
		remove "$n"
		echo "$n $v" >> "$s/installed"
	done ;;
-R*)
	for a; do
		case "$a" in -*) ;; *) remove "$a" ;; esac
	done ;;
-D) ;;
*)
	echo "fake pacman: unsupported $op" >&2
	exit 1 ;;
esac
`,
	"bwrap": `s=$FAKE_STATE
while [ $# -gt 0 ]; do
	case "$1" in
	--setenv) [ "$2" = PKGDEST ] && pkgdest=$3; shift 3; continue ;;
	--chdir) work=$2; shift 2; continue ;;
	--) shift; break ;;
	esac
	shift
done
echo "$*" >> "$s/makepkg"
case " $* " in
*" --verifysource "*)
	[ -f "$s/fetch-fails" ] && { cat "$s/fetch-fails" >&2; exit 1; }
	exit 0 ;;
esac
[ -f "$s/build-fails" ] && { cat "$s/build-fails" >&2; exit 4; }
cd "$work" || exit 1
[ -f PKGBUILD ] || { echo "no PKGBUILD in $work" >&2; exit 1; }
cp PKGBUILD "$s/built"
[ -f "$s/explicit-in-build" ] && cp "$s/explicit-in-build" "$s/explicit"
base=$(awk -F' = ' '/^pkgbase = /{print $2; exit}' .SRCINFO)
v=$(awk -F' = ' '/^\tpkgver = /{v=$2} /^\tpkgrel = /{r=$2} /^\tepoch = /{e=$2} END{if (e+0 > 0) print e ":" v "-" r; else print v "-" r}' .SRCINFO)
base_inst=$(awk '/^pkgname = /{exit} /^\tinstall =/{sub(/^\tinstall =[ \t]*/, ""); print; exit}' .SRCINFO)
for n in $(awk -F' = ' '/^pkgname = /{print $2}' .SRCINFO); do
	stage=$(mktemp -d)
	printf 'pkgname = %s\npkgbase = %s\npkgver = %s\n' "$n" "$base" "$v" > "$stage/.PKGINFO"
	inst=$(awk -v target="$n" -v def="$base_inst" '
		/^pkgname = / { sub(/^pkgname = /, ""); found=($0==target); has=0; val="" }
		found && /^\tinstall =/ { has=1; sub(/^\tinstall =[ \t]*/, ""); val=$0 }
		END { if (has) print val; else print def }
	' .SRCINFO)
	if [ -n "$inst" ] && [ -f "$inst" ]; then
		cp "$inst" "$stage/.INSTALL"
		bsdtar -cf "$pkgdest/$n-$v-x86_64.pkg.tar.zst" -C "$stage" .PKGINFO .INSTALL
	else
		bsdtar -cf "$pkgdest/$n-$v-x86_64.pkg.tar.zst" -C "$stage" .PKGINFO
	fi
	rm -rf "$stage"
done
`,
	"gpg": `s=$FAKE_STATE
case " $* " in
*" --list-keys "*)
	for k; do :; done
	grep -qx "$k" "$s/keys" 2>/dev/null ;;
*" --recv-keys "*)
	seen=
	for k; do
		[ -n "$seen" ] && echo "$k" >> "$s/keys" && echo "$k" >> "$2/pubring.kbx"
		[ "$k" = --recv-keys ] && seen=1
	done
	exit 0 ;;
esac
`,
	"gpgconf": "",
}

var rawScripts = map[string]string{
	"claude": `#!/bin/sh
s=$FAKE_STATE
printf '%s\n' "$@" > "$s/claude-args"
pwd > "$s/claude-dir"
cat > "$s/claude-prompt"
echo asked >> "$s/claude-calls"
[ -f "$s/claude-answer" ] && exec cat "$s/claude-answer"
n=$(sed -n 's/.* with \([0-9]*\) entries in flags\.$/\1/p' "$s/claude-prompt" | tail -n 1)
flags=
i=1
while [ "$i" -le "$n" ]; do
	flags="$flags${flags:+, }{\"id\": $i, \"verdict\": \"benign\", \"why\": \"reason $i\"}"
	i=$((i + 1))
done
echo "{\"flags\": [$flags], \"concerns\": [], \"unchecked\": [], \"addresses_reviewer\": false, \"risk\": \"low\", \"recommendation\": \"approve\"}"
`,
}
