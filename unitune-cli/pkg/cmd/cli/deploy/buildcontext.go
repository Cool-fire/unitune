package deploy

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	archive "github.com/moby/go-archive"
	"github.com/moby/patternmatcher/ignorefile"
)

const (
	Dockerfile   = "Dockerfile"
	Dockerignore = ".dockerignore"
)

// escapePattern makes a path match only itself in a .dockerignore pattern
var escapePattern = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`)

// CreateBuildContext archives contextDir. dockerfile is a path inside it.
func CreateBuildContext(contextDir, dockerfile string) (io.ReadCloser, error) {
	// The archive of a link would hold only the link itself
	contextDir, err := filepath.EvalSymlinks(contextDir)
	if err != nil {
		return nil, err
	}
	excludes, err := readDockerignore(contextDir)
	if err != nil {
		return nil, err
	}

	// The build needs these two even if a pattern such as "*" excludes them
	if len(excludes) > 0 {
		excludes = append(excludes, "!"+escapePattern.Replace(dockerfile), "!"+Dockerignore)
	}

	tarOptions := &archive.TarOptions{
		ExcludePatterns: excludes,
	}

	return archive.TarWithOptions(contextDir, tarOptions)
}

func readDockerignore(contextDir string) ([]string, error) {
	dockerignorePath := filepath.Join(contextDir, Dockerignore)

	f, err := os.Open(dockerignorePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	return ignorefile.ReadAll(f)
}
