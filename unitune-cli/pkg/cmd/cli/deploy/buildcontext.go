package deploy

import (
	"archive/tar"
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

	maxOctalSize = 1<<33 - 1 // the largest file size that fits in every tar format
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

	context, err := archive.TarWithOptions(contextDir, tarOptions)
	if err != nil {
		return nil, err
	}
	r, w := io.Pipe()
	go func() {
		defer context.Close()
		w.CloseWithError(copyArchive(w, context))
	}()
	return r, nil
}

// copyArchive writes files over 8 GiB in the GNU format.
// The tar in the BuildKit image does not understand the standard way to store their size, and reads 0.
func copyArchive(out io.Writer, in io.Reader) error {
	r, w := tar.NewReader(in), tar.NewWriter(out)
	for {
		header, err := r.Next()
		if err == io.EOF {
			return w.Close()
		}
		if err != nil {
			return err
		}
		if header.Size > maxOctalSize {
			header.Format, header.PAXRecords = tar.FormatGNU, nil
		}
		if err := w.WriteHeader(header); err != nil {
			return err
		}
		if _, err := io.Copy(w, r); err != nil {
			return err
		}
	}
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
