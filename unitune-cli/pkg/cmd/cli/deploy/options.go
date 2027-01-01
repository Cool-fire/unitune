package deploy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Cool-fire/unitune/pkg/k8s"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

const (
	defaultPort    = 80
	maxConcurrency = 1000 // Knative's limit
	maxGPUs        = 8    // in the largest machine
)

var gpuTypes = []string{"t4", "a10g", "l4", "l40s"} // the first is the default

// AppSettings can be set with flags and in the config file, which wins
type AppSettings struct {
	Name         string        `json:"name"`
	CPU          int           `json:"cpu"`
	Memory       int           `json:"memory"`
	MinScale     int           `json:"min_scale"`
	MaxScale     int           `json:"max_scale"`
	Concurrency  int           `json:"concurrency"`
	GPUs         int           `json:"gpus"`
	GPUType      string        `json:"gpu_type"` // lower case after resolve
	Nydus        *bool         `json:"nydus"`    // not nil after resolve
	Port         int           `json:"port"`
	Dockerfile   string        `json:"dockerfile"`
	BuildContext string        `json:"build_context"`
	Readiness    *corev1.Probe `json:"readiness"`
	Secrets      []string      `json:"secrets"`
	Public       bool          `json:"public"`
}

func (s *AppSettings) bindFlags(fs *pflag.FlagSet) {
	fs.IntVar(&s.CPU, "cpu", 100, "CPU per copy, in thousandths (1000 = 1 CPU)")
	fs.IntVar(&s.Memory, "memory", 200, "Memory per copy, in MiB")
	fs.IntVar(&s.MinScale, "min-scale", 0, "Fewest copies to keep running (0 stops the app when it is idle)")
	fs.IntVar(&s.MaxScale, "max-scale", 3, "Most copies to run")
	fs.IntVar(&s.Concurrency, "concurrency", 100, "Requests one copy handles at the same time")
	fs.IntVar(&s.GPUs, "gpus", 0, "GPUs per copy, up to 8")
	fs.StringVar(&s.GPUType, "gpu-type", "", "Type of GPU: T4, A10G, L4 or L40S (default T4)")
	fs.IntVar(&s.Port, "port", 0, "Port the app listens on (default: EXPOSE in the Dockerfile, else 80)")
	fs.StringVar(&s.Dockerfile, "dockerfile", "", "Path to the Dockerfile (default: Dockerfile in the build context)")
	fs.StringVar(&s.BuildContext, "build-context", ".", "Folder to build")
	fs.StringArrayVar(&s.Secrets, "secret", nil, "`NAME` of a secret for the build and the app (repeatable)")
	fs.BoolVar(&s.Public, "public", false, "Let anyone with the URL use the app, without a key")
}

// resolve applies the config file, fills in what was left out and checks the result.
// Afterwards BuildContext is an absolute path and Dockerfile is a path inside it.
func (s *AppSettings) resolve(configFile string) error {
	if configFile != "" {
		data, err := os.ReadFile(configFile)
		if err != nil {
			return fmt.Errorf("failed to read config file: %w", err)
		}
		if err := yaml.UnmarshalStrict(data, s); err != nil {
			return fmt.Errorf("invalid config file %s: %w", configFile, err)
		}
	}

	content, err := s.resolvePaths()
	if err != nil {
		return err
	}

	if s.Name == "" {
		if s.Name = appName(s.BuildContext); s.Name == "" {
			return fmt.Errorf("could not make an app name from folder %s: set name in a --config-file", s.BuildContext)
		}
	}
	if s.Port == 0 {
		if s.Port, err = exposedPort(content); err != nil {
			return err
		}
	}
	if s.GPUType = strings.ToLower(s.GPUType); s.GPUType == "" && s.GPUs > 0 {
		s.GPUType = gpuTypes[0]
	}
	if s.Nydus == nil {
		s.Nydus = new(s.GPUs > 0)
	}
	return s.validate()
}

// resolvePaths finds the build folder and the Dockerfile, and returns the Dockerfile's content
func (s *AppSettings) resolvePaths() (string, error) {
	contextDir, err := filepath.Abs(s.BuildContext)
	if err != nil {
		return "", err
	}
	dockerfile := filepath.Join(contextDir, Dockerfile)
	if s.Dockerfile != "" {
		if dockerfile, err = filepath.Abs(s.Dockerfile); err != nil {
			return "", err
		}
	}
	relative, err := filepath.Rel(contextDir, dockerfile)
	if err != nil || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("the Dockerfile %s must be inside the build context %s", dockerfile, contextDir)
	}
	// A link that leaves the build context would not work in the cluster, and root does not follow it
	root, err := os.OpenRoot(contextDir)
	if err != nil {
		return "", fmt.Errorf("failed to open the build context: %w", err)
	}
	defer root.Close()
	content, err := root.ReadFile(relative)
	if err != nil {
		return "", fmt.Errorf("failed to read Dockerfile: %w", err)
	}

	s.BuildContext, s.Dockerfile = contextDir, filepath.ToSlash(relative)
	return string(content), nil
}

func (s *AppSettings) validate() error {
	if err := k8s.ValidateAppName(s.Name); err != nil {
		return err
	}
	for i, name := range s.Secrets {
		if err := k8s.ValidateSecretName(name); err != nil {
			return err
		}
		if slices.Contains(s.Secrets[:i], name) {
			return fmt.Errorf("secret %s is listed twice", name)
		}
	}
	switch {
	case s.CPU < 1:
		return fmt.Errorf("cpu must be at least 1, got %d", s.CPU)
	case s.Memory < 1:
		return fmt.Errorf("memory must be at least 1, got %d", s.Memory)
	case s.MinScale < 0:
		return fmt.Errorf("min-scale cannot be negative, got %d", s.MinScale)
	case s.MaxScale < 1:
		return fmt.Errorf("max-scale must be at least 1, got %d", s.MaxScale)
	case s.MinScale > s.MaxScale:
		return fmt.Errorf("min-scale (%d) cannot be more than max-scale (%d)", s.MinScale, s.MaxScale)
	case s.Concurrency < 1 || s.Concurrency > maxConcurrency:
		return fmt.Errorf("concurrency must be between 1 and %d, got %d", maxConcurrency, s.Concurrency)
	case s.GPUs < 0 || s.GPUs > maxGPUs:
		return fmt.Errorf("gpus must be between 0 and %d, got %d", maxGPUs, s.GPUs)
	case s.GPUs == 0 && s.GPUType != "":
		return errors.New("gpu-type needs gpus: add --gpus 1")
	case s.GPUs > 0 && !slices.Contains(gpuTypes, s.GPUType):
		return fmt.Errorf("gpu-type must be one of %s, got %q", strings.ToUpper(strings.Join(gpuTypes, ", ")), s.GPUType)
	case s.GPUs == 0 && *s.Nydus:
		return errors.New("nydus needs gpus: only GPU machines have it")
	case s.Port < 1 || s.Port > 65535:
		return fmt.Errorf("port must be between 1 and 65535, got %d", s.Port)
	}
	return nil
}

var invalidNameChars = regexp.MustCompile(`[^a-z0-9]+`)

// appName turns a folder name into a name Kubernetes accepts, or "" if nothing usable is left
func appName(dir string) string {
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-")
	if name != "" && name[0] <= '9' {
		name = "app-" + name // must start with a letter
	}
	return strings.TrimRight(name[:min(len(name), validation.DNS1035LabelMaxLength)], "-")
}

// exposedPort returns the TCP port the Dockerfile's last stage exposes, or 80 if there is none.
// shortcut: it does not see ports exposed by the base image, for those use --port.
func exposedPort(dockerfile string) (int, error) {
	stages := map[string][]string{} // exposed ports by stage name
	var ports []string
	var stage string

	for _, line := range dockerfileLines(dockerfile) {
		fields := strings.Fields(line)
		switch strings.ToUpper(fields[0]) {
		case "FROM": // FROM [--platform=...] image [AS name]
			args := slices.DeleteFunc(fields[1:], func(f string) bool { return strings.HasPrefix(f, "--") })
			ports, stage = nil, ""
			if len(args) > 0 {
				ports = slices.Clone(stages[strings.ToLower(args[0])]) // a stage inherits from the one it starts from
			}
			if len(args) == 3 {
				stage = strings.ToLower(args[2])
			}
		case "EXPOSE":
			for _, field := range fields[1:] {
				if strings.HasPrefix(field, "#") {
					break
				}
				port, protocol, _ := strings.Cut(strings.Trim(field, `"'`), "/")
				if !strings.EqualFold(protocol, "udp") && !slices.Contains(ports, port) {
					ports = append(ports, port)
				}
			}
		}
		if stage != "" {
			stages[stage] = ports
		}
	}

	switch len(ports) {
	case 0:
		return defaultPort, nil
	case 1:
		if port, err := strconv.Atoi(ports[0]); err == nil {
			return port, nil
		}
	}
	return 0, fmt.Errorf("cannot tell which port the app uses from EXPOSE %s: set it with --port", strings.Join(ports, " "))
}

// dockerfileLines returns the instructions, without comments and empty lines and with continued lines joined
func dockerfileLines(dockerfile string) []string {
	var lines []string
	var current string
	for line := range strings.Lines(dockerfile) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		part, continued := strings.CutSuffix(line, `\`)
		current += part + " "
		if !continued {
			lines = append(lines, current)
			current = ""
		}
	}
	return slices.DeleteFunc(append(lines, current), func(l string) bool { return strings.TrimSpace(l) == "" })
}
