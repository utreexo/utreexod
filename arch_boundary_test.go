// Copyright (c) 2026 The utreexo developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/utreexo/utreexod/"

// TestArchBoundary enforces package layering and btcd upstream migration
// boundaries across the repository. It parses Go imports directly so it runs
// in milliseconds without shelling out to go list.
func TestArchBoundary(t *testing.T) {
	// Skip non-source directories, generated bindings, and local caches that
	// may exist in a developer checkout.
	skipDirs := map[string]bool{
		".git":        true,
		".go":         true,
		".cargo":      true,
		".claude":     true,
		".opencode":   true,
		"target":      true,
		"vendor":      true,
		"testdata":    true,
		"bdkgo":       true,
		"bdkgo_crate": true,
	}

	// Forked btcd packages slated to be replaced by upstream modules. New
	// utreexo imports must not be added here. Existing transitional imports
	// are explicitly allowlisted and should only shrink as stages merge.
	// Subpackages inherit the most specific matching entry.
	forkedUtreexoAllowlist := map[string]map[string]bool{
		"btcutil":                 {},
		"btcutil/bloom":           {},
		"btcutil/coinset":         {},
		"btcutil/gcs":             {},
		"btcutil/gcs/builder":     {},
		"btcutil/txsort":          {},
		"txscript":                {},
		"btcjson":                 {},
		"addrmgr":                 {},
		"database":                {},
		"database/ffldb":          {},
		"database/internal/treap": {},
		"connmgr": {
			modulePrefix + "bip183": true,
		},
		"rpcclient": {
			modulePrefix + "bip183": true,
		},
		"peer": {
			modulePrefix + "bip183": true,
		},
		"mempool": {
			modulePrefix + "bip182": true,
			modulePrefix + "bip183": true,
		},
		"mining": {
			modulePrefix + "bip182":       true,
			modulePrefix + "bip183":       true,
			modulePrefix + "utreexoblock": true,
		},
		"mining/cpuminer": {
			modulePrefix + "utreexoblock": true,
		},
	}

	// Low-level utreexo extension packages must not pull in higher-level
	// consensus, networking, storage, or wallet packages.
	layerForbidden := map[string][]string{
		"bip182": {
			"bip183", "utreexoblock", "utreexoparams",
			"blockchain", "btcutil", "txscript", "database",
			"mempool", "netsync", "peer", "mining",
			"wallet", "electrum", "bdkwallet",
		},
		"bip183": {
			"utreexoblock", "utreexoparams",
			"blockchain", "btcutil", "txscript", "database",
			"mempool", "netsync", "peer", "mining",
			"wallet", "electrum", "bdkwallet",
		},
		"utreexoblock": {
			"blockchain", "txscript", "database",
			"mempool", "netsync", "peer", "mining",
			"wallet", "electrum", "bdkwallet",
		},
		"utreexoparams": {
			"bip182", "bip183", "utreexoblock",
			"blockchain", "btcutil", "txscript", "database",
			"mempool", "netsync", "peer", "mining",
			"wallet", "electrum", "bdkwallet",
		},
	}

	// Transitional btcd v1 imports in non-test files (excluding examples).
	// New code must use the btcd /v2 modules.
	btcdV1Allowlist := map[string]map[string]bool{
		"btcutil/gcs/gcs.go": {
			"github.com/btcsuite/btcd/wire": true,
		},
		"cmd/utreexoctl/httpclient.go": {
			"github.com/btcsuite/btcd/btcjson": true,
		},
		"integration/rpctest/memwallet.go": {
			"github.com/btcsuite/btcd/btcutil/hdkeychain": true,
			"github.com/btcsuite/btcd/chaincfg":           true,
		},
		"wallet/watchonly.go": {
			"github.com/btcsuite/btcd/btcutil/hdkeychain": true,
		},
	}

	// Production files must not import testify; mempool/mocks.go is the only
	// remaining legacy exception until upstream mempool replaces it.
	testifyProdAllowlist := map[string]bool{
		"mempool/mocks.go": true,
	}

	btcdV1Prefixes := []string{
		"github.com/btcsuite/btcd/wire",
		"github.com/btcsuite/btcd/chaincfg",
		"github.com/btcsuite/btcd/btcutil",
		"github.com/btcsuite/btcd/txscript",
		"github.com/btcsuite/btcd/btcjson",
		"github.com/btcsuite/btcd/rpcclient",
	}

	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path != "." && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}

		rel := filepath.ToSlash(path)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))
		isTest := strings.HasSuffix(rel, "_test.go")

		fileAST, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", rel, err)
			return nil
		}

		for _, spec := range fileAST.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Errorf("unquote import in %s: %v", rel, err)
				continue
			}

			// Rule 1: internal/btcdwire must remain pure upstream btcd wire
			// framing/helpers with zero utreexo or utreexod dependencies.
			if pkgDir == "internal/btcdwire" {
				if isUtreexoImport(imp) || strings.HasPrefix(imp, modulePrefix) {
					t.Errorf("%s imports %q: internal/btcdwire must stay pure btcd wire helpers with no utreexo/utreexod imports", rel, imp)
				}
			}

			if isTest {
				continue
			}

			// Rule 2: Low-level utreexo extension packages must not depend on
			// higher-level subsystems.
			if forbidden, ok := layerForbidden[pkgDir]; ok && strings.HasPrefix(imp, modulePrefix) {
				target := strings.TrimPrefix(imp, modulePrefix)
				for _, prefix := range forbidden {
					if target == prefix || strings.HasPrefix(target, prefix+"/") {
						t.Errorf("%s imports %q: package %s must not depend on %s", rel, imp, pkgDir, prefix)
					}
				}
			}

			// Rule 3: Upstream-bound btcd forks must not gain new utreexo
			// imports; put utreexo extensions in utreexod-owned packages.
			if allowed, isFork := forkAllowlist(pkgDir, forkedUtreexoAllowlist); isFork && isUtreexoImport(imp) {
				if !allowed[imp] {
					t.Errorf("%s imports %q: forked btcd package %s must not add new utreexo imports (add extensions in bip182/bip183/utreexoblock/utreexoparams or blockchain)", rel, imp, pkgDir)
				}
			}

			// Rule 4: Do not regress to btcd v1 packages where /v2 exists.
			if !strings.HasPrefix(rel, "rpcclient/examples/") && isBtcdV1Import(imp, btcdV1Prefixes) {
				if !btcdV1Allowlist[rel][imp] {
					t.Errorf("%s imports legacy btcd v1 package %q: use btcd /v2 modules instead", rel, imp)
				}
			}

			// Rule 5: Keep test-only testify packages out of production files.
			if strings.HasPrefix(imp, "github.com/stretchr/testify") && !testifyProdAllowlist[rel] {
				t.Errorf("%s imports %q in a non-test file", rel, imp)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
}

// forkAllowlist returns the utreexo import allowlist for the forked btcd
// package containing pkgDir, using the longest matching entry so subpackages
// such as database/cmd/dbtool are checked against their parent fork.
func forkAllowlist(pkgDir string, allowlists map[string]map[string]bool) (map[string]bool, bool) {
	best := ""
	for dir := range allowlists {
		if pkgDir != dir && !strings.HasPrefix(pkgDir, dir+"/") {
			continue
		}
		if len(dir) > len(best) {
			best = dir
		}
	}
	if best == "" {
		return nil, false
	}
	return allowlists[best], true
}

func isUtreexoImport(imp string) bool {
	if imp == "github.com/utreexo/utreexo" || strings.HasPrefix(imp, "github.com/utreexo/utreexo/") {
		return true
	}
	for _, pkg := range []string{"bip182", "bip183", "utreexoblock", "utreexoparams"} {
		full := modulePrefix + pkg
		if imp == full || strings.HasPrefix(imp, full+"/") {
			return true
		}
	}
	return false
}

func isBtcdV1Import(imp string, v1Prefixes []string) bool {
	for _, prefix := range v1Prefixes {
		if imp == prefix {
			return true
		}
		if strings.HasPrefix(imp, prefix+"/") {
			rest := strings.TrimPrefix(imp, prefix+"/")
			if rest == "v2" || strings.HasPrefix(rest, "v2/") {
				return false
			}
			return true
		}
	}
	return false
}

// TestForkAllowlist checks that subpackages of a forked btcd package fall
// under their parent fork's rules instead of escaping the boundary check.
func TestForkAllowlist(t *testing.T) {
	allowlists := map[string]map[string]bool{
		"database":       {},
		"database/ffldb": {modulePrefix + "bip183": true},
		"rpcclient":      {modulePrefix + "bip183": true},
	}

	tests := []struct {
		pkgDir     string
		wantFork   bool
		wantBIP183 bool
	}{
		{pkgDir: "database", wantFork: true},
		{pkgDir: "database/cmd/dbtool", wantFork: true},
		{pkgDir: "database/ffldb", wantFork: true, wantBIP183: true},
		{pkgDir: "rpcclient/examples/customcommand", wantFork: true, wantBIP183: true},
		{pkgDir: "databasefoo", wantFork: false},
		{pkgDir: "blockchain", wantFork: false},
	}

	for _, tc := range tests {
		allowed, isFork := forkAllowlist(tc.pkgDir, allowlists)
		if isFork != tc.wantFork {
			t.Errorf("forkAllowlist(%q) isFork = %v, want %v", tc.pkgDir, isFork, tc.wantFork)
			continue
		}
		if got := allowed[modulePrefix+"bip183"]; got != tc.wantBIP183 {
			t.Errorf("forkAllowlist(%q) allows bip183 = %v, want %v", tc.pkgDir, got, tc.wantBIP183)
		}
	}
}
