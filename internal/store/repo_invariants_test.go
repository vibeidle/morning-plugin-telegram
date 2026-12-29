package store

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("expected go.mod at repo root %s: %v", root, err)
	}
	return root
}

func walkRepoGoFiles(t *testing.T, root string, fn func(relPath string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "dist", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", path, parseErr)
		}
		rel, _ := filepath.Rel(root, path)
		fn(filepath.ToSlash(rel), fset, parsed)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo Go files: %v", err)
	}
}

// TestRepoInvariantNoCGO enforces pure Go (CGO_ENABLED=0) with zero import "C".
func TestRepoInvariantNoCGO(t *testing.T) {
	root := repoRootDir(t)
	walkRepoGoFiles(t, root, func(rel string, fset *token.FileSet, file *ast.File) {
		for _, imp := range file.Imports {
			v, err := strconv.Unquote(imp.Path.Value)
			if err == nil && v == "C" {
				pos := fset.Position(imp.Pos())
				t.Errorf("%s:%d: forbidden CGO import \"C\" (repository must remain pure Go)", rel, pos.Line)
			}
		}
	})
}

// TestRepoInvariantNoSkippedTests forbids t.Skip / t.Skipf / t.SkipNow across all Go tests.
func TestRepoInvariantNoSkippedTests(t *testing.T) {
	root := repoRootDir(t)
	walkRepoGoFiles(t, root, func(rel string, fset *token.FileSet, file *ast.File) {
		if !strings.HasSuffix(rel, "_test.go") || rel == "internal/store/repo_invariants_test.go" {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Skip", "Skipf", "SkipNow":
				pos := fset.Position(call.Pos())
				t.Errorf("%s:%d: forbidden test skip call %s", rel, pos.Line, sel.Sel.Name)
			}
			return true
		})
	})
}

// TestRepoInvariantNoInsertOrReplace enforces SQLite C5: never use INSERT OR REPLACE
// in production store SQL, which reassigns messages.id and leaks orphan messages_fts rowids.
func TestRepoInvariantNoInsertOrReplace(t *testing.T) {
	root := repoRootDir(t)
	pattern := regexp.MustCompile(`(?i)\bINSERT\s+OR\s+REPLACE\b`)
	walkRepoGoFiles(t, root, func(rel string, fset *token.FileSet, file *ast.File) {
		if !strings.HasPrefix(rel, "internal/store/") || strings.HasSuffix(rel, "_test.go") {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if pattern.MatchString(val) {
				pos := fset.Position(lit.Pos())
				t.Errorf("%s:%d: forbidden INSERT OR REPLACE in store SQL; use ON CONFLICT DO UPDATE to preserve rowid stability", rel, pos.Line)
			}
			return true
		})
	})
}

// TestRepoInvariantNoStringConcatChannelPeerID enforces arithmetic PeerID conversion
// via gotd/td/constant.TDLibPeerID instead of "-100" string concatenation or prefix slicing.
func TestRepoInvariantNoStringConcatChannelPeerID(t *testing.T) {
	root := repoRootDir(t)
	walkRepoGoFiles(t, root, func(rel string, fset *token.FileSet, file *ast.File) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			val, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if val == "-100" {
				pos := fset.Position(lit.Pos())
				t.Errorf("%s:%d: forbidden \"-100\" string literal in production code; use constant.TDLibPeerID arithmetic", rel, pos.Line)
			}
			return true
		})
	})
}

// TestRepoInvariantDataPermissions verifies data-plane packages never pass overly permissive
// literal file modes (>0700 for directories, >0600 for sensitive files) to os.MkdirAll/WriteFile/OpenFile/Chmod.
func TestRepoInvariantDataPermissions(t *testing.T) {
	root := repoRootDir(t)
	guardedPrefixes := []string{
		"internal/config/",
		"internal/store/",
		"internal/media/",
		"internal/control/",
		"internal/daemon/",
		"internal/channel/",
		"internal/mtproto/",
	}
	isGuarded := func(rel string) bool {
		for _, p := range guardedPrefixes {
			if strings.HasPrefix(rel, p) {
				return true
			}
		}
		return false
	}

	walkRepoGoFiles(t, root, func(rel string, fset *token.FileSet, file *ast.File) {
		if strings.HasSuffix(rel, "_test.go") || !isGuarded(rel) {
			return
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkgIdent, ok := sel.X.(*ast.Ident)
			if !ok || pkgIdent.Name != "os" {
				return true
			}
			var permArgIdx int
			var maxPerm uint64
			switch sel.Sel.Name {
			case "MkdirAll", "Mkdir":
				permArgIdx = 1
				maxPerm = 0o700
			case "WriteFile", "OpenFile":
				permArgIdx = 2
				maxPerm = 0o600
			case "Chmod":
				permArgIdx = 1
				maxPerm = 0o700
			default:
				return true
			}
			if len(call.Args) <= permArgIdx {
				return true
			}
			lit, ok := call.Args[permArgIdx].(*ast.BasicLit)
			if !ok || lit.Kind != token.INT {
				return true
			}
			mode, err := strconv.ParseUint(lit.Value, 0, 32)
			if err != nil {
				return true
			}
			if mode > maxPerm {
				pos := fset.Position(call.Pos())
				t.Errorf("%s:%d: os.%s uses permissive mode %#o (max allowed %#o; use config.DirPerm/config.FilePerm)", rel, pos.Line, sel.Sel.Name, mode, maxPerm)
			}
			return true
		})
	})
}

// TestRepoInvariantLowercaseMorningBrand ensures user-facing runtime copy and manifest
// strings use lowercase "morning" instead of capitalized "Morning".
func TestRepoInvariantLowercaseMorningBrand(t *testing.T) {
	root := repoRootDir(t)
	capitalMorning := regexp.MustCompile(`\bMorning\b`)

	skillRaw, err := os.ReadFile(filepath.Join(root, "internal", "channel", "skill.go"))
	if err != nil {
		t.Fatalf("read internal/channel/skill.go: %v", err)
	}
	if capitalMorning.Match(skillRaw) {
		t.Errorf("internal/channel/skill.go contains capitalized \"Morning\"; use lowercase \"morning\"")
	}

	manifestRaw, err := os.ReadFile(filepath.Join(root, "plugin", "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin/plugin.json: %v", err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("parse plugin/plugin.json: %v", err)
	}
	for _, field := range []string{"title", "description"} {
		if s, ok := manifest[field].(string); ok && capitalMorning.MatchString(s) {
			t.Errorf("plugin/plugin.json %s contains capitalized \"Morning\": %q", field, s)
		}
	}
	for _, mapField := range []string{"titles", "descriptions"} {
		if m, ok := manifest[mapField].(map[string]any); ok {
			for k, v := range m {
				if s, ok := v.(string); ok && capitalMorning.MatchString(s) {
					t.Errorf("plugin/plugin.json %s.%s contains capitalized \"Morning\": %q", mapField, k, s)
				}
			}
		}
	}
}
