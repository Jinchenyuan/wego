package codegen

import (
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Use the active module's export data so imports with version suffixes,
// replacements and package names different from the path resolve correctly.
func moduleImporter(dir string, fs *token.FileSet) types.Importer {
	return importer.ForCompiler(fs, "gc", func(path string) (io.ReadCloser, error) {
		cmd := exec.Command("go", "list", "-export", "-f", "{{.Export}}", path)
		cmd.Dir = dir
		data, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", path, err)
		}
		return os.Open(strings.TrimSpace(string(data)))
	})
}

type imports map[string]string

func (i imports) qualifier(pkg *types.Package) string {
	if pkg.Path() == "wego.local/contract" {
		return ""
	}
	if alias, ok := i[pkg.Path()]; ok {
		return alias
	}
	alias := fmt.Sprintf("_wego%d", len(i))
	i[pkg.Path()] = alias
	return alias
}
