package archtest

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestImportsFollowTheArchitecture(t *testing.T) {
	t.Parallel()

	files := load(t)
	for _, v := range check(files) {
		t.Error(v)
	}
	for _, pkg := range missing(files) {
		t.Errorf("TEST-ARCH-02: %s is classified but has no Go file; remove it from the table in internal/archtest", pkg)
	}
}

// load reads the imports of every Go file under cmd/ and internal/. It opens
// the files and lists the directories from the test process, which is what lets
// go test discard a cached result when one of them changes.
func load(t testing.TB) []source {
	t.Helper()

	root, module := findModule(t)
	var files []source
	for _, tree := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// Every directory is walked: ./... passes over testdata and names that
			// start with "." or "_", but a package there still builds when it is
			// imported. Files with such names are never part of a build. A
			// symbolic link is an error, because the walk does not follow it and
			// the go command does.
			if entry.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symbolic link, whose imports are not checked", name)
			}
			ignored := strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_")
			if entry.IsDir() || ignored || !strings.HasSuffix(name, ".go") {
				return nil
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, name)
			if err != nil {
				return err
			}
			f := source{file: filepath.ToSlash(rel)}
			for _, spec := range parsed.Imports {
				imported, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				f.imports = append(f.imports, strings.TrimPrefix(imported, module+"/"))
			}
			files = append(files, f)
			return nil
		})
		if err != nil {
			t.Fatalf("reading %s: %v", tree, err)
		}
	}
	return files
}

// findModule returns the directory of go.mod, at or above the working
// directory, and the module path it declares.
func findModule(t testing.TB) (root, module string) {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	for {
		content, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil {
			for line := range strings.Lines(string(content)) {
				if fields := strings.Fields(line); len(fields) == 2 && fields[0] == "module" {
					return dir, fields[1]
				}
			}
			t.Fatalf("no module line in %s", filepath.Join(dir, "go.mod"))
		}
		if parent := filepath.Dir(dir); parent != dir {
			dir = parent
			continue
		}
		t.Fatalf("no go.mod at or above the working directory: %v", err)
	}
}
