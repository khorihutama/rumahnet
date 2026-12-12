package ont

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoWriteCommandLiterals scans every non-test Go file in the module for
// string literals that start with an ONT write or configuration verb.
func TestNoWriteCommandLiterals(t *testing.T) {
	forbidden := []string{"set", "save", "reboot", "reset", "restore", "delete", "undo", "load", "su"}
	// Exact literals that start with a verb but are not ONT commands. Each
	// entry is the whole literal (lowercased, trimmed), so nothing else can
	// slip through. Session.Run refuses them anyway (not on the allowlist).
	allowed := map[string]string{
		"delete from samples where ts < ?": "internal/store: SQLite retention prune of local samples",
	}
	root := filepath.Join("..", "..")
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "dist" || n == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			s = strings.ToLower(strings.TrimSpace(s))
			if _, ok := allowed[s]; ok {
				return true
			}
			for _, verb := range forbidden {
				if s == verb || strings.HasPrefix(s, verb+" ") {
					t.Errorf("%s: string literal %q starts with write verb %q", path, s, verb)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 5 {
		t.Fatalf("scanned only %d files; wrong root?", scanned)
	}
}
