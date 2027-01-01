package deploy

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/util/validation"
)

func TestExposedPort(t *testing.T) {
	for name, tc := range map[string]struct {
		dockerfile string
		want       int // 0 means an error that asks for --port
	}{
		"none":               {"FROM alpine\nRUN true", 80},
		"one":                {"FROM alpine\nEXPOSE 8080", 8080},
		"lower case and tcp": {"from alpine\nexpose 8080/tcp", 8080},
		"same port twice":    {"FROM alpine\nEXPOSE 8080\nEXPOSE 8080/tcp", 8080},
		"udp is ignored":     {"FROM alpine\nEXPOSE 53/udp 8080", 8080},
		"only udp":           {"FROM alpine\nEXPOSE 53/UDP", 80},
		"comment":            {"FROM alpine\n# EXPOSE 1\nEXPOSE 8080", 8080},
		"continued line":     {"FROM alpine\nEXPOSE \\\n  # why\n  8080", 8080},
		"run mentions it":    {"FROM alpine\nRUN echo \\\nEXPOSE 1\nEXPOSE 8080", 8080},
		"several":            {"FROM alpine\nEXPOSE 80 443", 0},
		"range":              {"FROM alpine\nEXPOSE 8000-8010", 0},
		"variable":           {"FROM alpine\nEXPOSE $PORT", 0},
		"last stage only":    {"FROM go AS build\nEXPOSE 1\nFROM alpine\nEXPOSE 8080", 8080},
		"unrelated stage":    {"FROM go AS build\nEXPOSE 1\nFROM alpine", 80},
		"inherited stage":    {"FROM --platform=linux/amd64 alpine AS Base\nEXPOSE 8080\nFROM base\nRUN true", 8080},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := exposedPort(tc.dockerfile)
			if got != tc.want || (err != nil) != (tc.want == 0) {
				t.Errorf("got %d, %v; want %d", got, err, tc.want)
			}
		})
	}
}

func TestAppName(t *testing.T) {
	for dir, want := range map[string]string{
		"/src/my-app":      "my-app",
		"/src/My App (v2)": "my-app-v2",
		"/src/2048":        "app-2048",
		"/src/" + strings.Repeat("a", 62) + "-bc": strings.Repeat("a", 62),
		"/": "",
	} {
		got := appName(dir)
		if got != want {
			t.Errorf("appName(%q) = %q, want %q", dir, got, want)
		}
		if errs := validation.IsDNS1035Label(got); got != "" && len(errs) > 0 {
			t.Errorf("appName(%q) = %q: %v", dir, got, errs)
		}
	}
}

// resolveIn runs resolve in a folder with the given files
func resolveIn(t *testing.T, files map[string]string, args ...string) (AppSettings, error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "my-app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	var o DeployOptions
	fs := pflag.NewFlagSet("deploy", pflag.ContinueOnError)
	o.BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	err := o.App.resolve(o.ConfigFile)
	return o.App, err
}

func TestResolve(t *testing.T) {
	files := map[string]string{
		"Dockerfile":        "FROM alpine\nEXPOSE 8080",
		"docker/Dockerfile": "FROM alpine\nEXPOSE 9000",
		"app.yaml":          "name: shop\nmax_scale: 7\ncpu: 500\nreadiness:\n  httpGet:\n    path: /health\n",
	}

	got, err := resolveIn(t, files)
	if err != nil || got.Name != "my-app" || *got.Nydus || got.Port != 8080 || got.Dockerfile != "Dockerfile" || got.MaxScale != 3 {
		t.Errorf("defaults: got %+v, %v", got, err)
	}

	got, err = resolveIn(t, files, "--dockerfile", "docker/Dockerfile", "--port", "5000")
	if err != nil || got.Port != 5000 || got.Dockerfile != "docker/Dockerfile" {
		t.Errorf("flags: got %+v, %v", got, err)
	}

	got, err = resolveIn(t, files, "--build-context", "docker")
	if err != nil || got.Name != "docker" || got.Port != 9000 || got.Dockerfile != "Dockerfile" {
		t.Errorf("build context: got %+v, %v", got, err)
	}

	got, err = resolveIn(t, files, "--config-file", "app.yaml", "--max-scale", "2", "--memory", "300")
	if err != nil || got.Name != "shop" || got.MaxScale != 7 || got.CPU != 500 || got.Memory != 300 ||
		got.Readiness == nil || got.Readiness.HTTPGet.Path != "/health" {
		t.Errorf("config file: got %+v, %v", got, err)
	}

	got, err = resolveIn(t, files, "--gpus", "2")
	if err != nil || got.GPUs != 2 || got.GPUType != "t4" || !*got.Nydus || got.CPU != 100 || got.Memory != 200 {
		t.Errorf("gpus: got %+v, %v", got, err)
	}
	files["gpu.yaml"] = "gpus: 1\ngpu_type: a10G\nnydus: false"
	got, err = resolveIn(t, files, "--gpus", "2", "--gpu-type", "L4", "--config-file", "gpu.yaml")
	if err != nil || got.GPUs != 1 || got.GPUType != "a10g" || *got.Nydus {
		t.Errorf("gpus in the config file: got %+v, %v", got, err)
	}

	files["secrets.yaml"] = "secrets: [three]"
	got, err = resolveIn(t, files, "--secret", "one", "--secret", "two")
	if err != nil || !slices.Equal(got.Secrets, []string{"one", "two"}) {
		t.Errorf("secrets: got %v, %v", got.Secrets, err)
	}
	got, err = resolveIn(t, files, "--secret", "one", "--secret", "two", "--config-file", "secrets.yaml")
	if err != nil || !slices.Equal(got.Secrets, []string{"three"}) {
		t.Errorf("secrets in the config file: got %v, %v", got.Secrets, err)
	}

	files["public.yaml"] = "public: true"
	for _, tc := range []struct {
		args []string
		want bool
	}{{nil, false}, {[]string{"--public"}, true}, {[]string{"--config-file", "public.yaml"}, true}} {
		if got, err := resolveIn(t, files, tc.args...); err != nil || got.Public != tc.want {
			t.Errorf("%v: got public %v, %v", tc.args, got.Public, err)
		}
	}
}

func TestResolveRejects(t *testing.T) {
	files := map[string]string{
		"Dockerfile":   "FROM alpine",
		"sub/keep":     "",
		"unknown.yaml": "max_scales: 7",
		"name.yaml":    "name: My_App",
		"no-gpu.yaml":  "gpus: 0",
		"nydus.yaml":   "nydus: true",
	}
	for _, args := range [][]string{
		{"--cpu", "0"},
		{"--memory", "0"},
		{"--min-scale", "-1"},
		{"--max-scale", "0"},
		{"--min-scale", "4"},
		{"--concurrency", "0"},
		{"--concurrency", "1001"},
		{"--gpus", "-1"},
		{"--gpus", "9"},
		{"--gpus", "1", "--gpu-type", "H100"},
		{"--gpu-type", "T4"},
		{"--gpus", "1", "--gpu-type", "T4", "--config-file", "no-gpu.yaml"},
		{"--config-file", "nydus.yaml"},
		{"--port", "65536"},
		{"--dockerfile", "missing"},
		{"--build-context", "sub"},
		{"--build-context", "sub", "--dockerfile", "Dockerfile"},
		{"--config-file", "missing.yaml"},
		{"--config-file", "unknown.yaml"},
		{"--config-file", "name.yaml"},
		{"--secret", "a", "--secret", "a"},
		{"--secret", "a,b"},
		{"--secret", ""},
	} {
		if got, err := resolveIn(t, files, args...); err == nil {
			t.Errorf("%v was accepted: %+v", args, got)
		}
	}
}

func TestResolveSymlinks(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "Dockerfile")
	app := filepath.Join(t.TempDir(), "app")
	link := filepath.Join(t.TempDir(), "my-link")
	if err := errors.Join(
		os.WriteFile(outside, []byte("FROM alpine"), 0o644),
		os.Mkdir(app, 0o755),
		os.WriteFile(filepath.Join(app, "Dockerfile"), []byte("FROM alpine"), 0o644),
		os.Symlink(outside, filepath.Join(app, "Dockerfile.outside")),
		os.Symlink(app, link),
	); err != nil {
		t.Fatal(err)
	}

	if got, err := resolveIn(t, nil, "--build-context", link); err != nil || got.Name != "my-link" {
		t.Errorf("linked build context: got %+v, %v", got, err)
	}
	if got, err := resolveIn(t, nil, "--build-context", link, "--dockerfile", filepath.Join(link, "Dockerfile.outside")); err == nil {
		t.Errorf("a Dockerfile that links outside the build context was accepted: %+v", got)
	}
}

func TestBuildContextKeepsDockerfile(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{".dockerignore": "*\n!app.py", "app.py": "", "docker/Dockerfilep": "secret", "docker/Dockerfile[prod]": "FROM alpine"} {
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o644)); err != nil {
			t.Fatal(err)
		}
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	archive, err := CreateBuildContext(link, "docker/Dockerfile[prod]")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	var got []string
	for r := tar.NewReader(archive); ; {
		header, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			got = append(got, header.Name)
		}
	}
	slices.Sort(got)
	if want := []string{".dockerignore", "app.py", "docker/Dockerfile[prod]"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The tar in the BuildKit image reads the size of a file from the header itself, not from a PAX record
func TestCopyArchiveKeepsSizeOfLargeFiles(t *testing.T) {
	const size = 15 << 30
	var header bytes.Buffer
	if err := tar.NewWriter(&header).WriteHeader(&tar.Header{Name: "model.gguf", Mode: 0o644, Size: size, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	go func() { w.CloseWithError(copyArchive(w, io.MultiReader(&header, zeros{}))) }()
	defer r.Close()

	block := make([]byte, 512)
	if _, err := io.ReadFull(r, block); err != nil {
		t.Fatal(err)
	}
	field := block[124:136] // the first bit says that a binary number follows
	if got := binary.BigEndian.Uint64(field[4:]); string(block[:10]) != "model.gguf" || field[0] != 0x80 || got != size {
		t.Errorf("got size %d in field %x of %q", got, field, block[:20])
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
