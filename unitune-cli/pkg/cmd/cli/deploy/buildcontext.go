package deploy

import (
	"io"
	"os"
	"path/filepath"

	archive "github.com/moby/go-archive"
	"github.com/moby/patternmatcher/ignorefile"
)

const (
	Dockerfile   = "Dockerfile"
	Dockerignore = ".dockerignore"
)

// CreateBuildContext archives contextDir. dockerfile is a path inside it.
func CreateBuildContext(contextDir, dockerfile string) (io.ReadCloser, error) {
	excludes, err := readDockerignore(contextDir)
	if err != nil {
		return nil, err
	}

	// The build needs these two even if a pattern such as "*" excludes them
	if len(excludes) > 0 {
		excludes = append(excludes, "!"+dockerfile, "!"+Dockerignore)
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
