package k8s

import (
	"bytes"
	"encoding/json"
	"fmt"
	"text/template"

	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/yaml"
)

// BuildKitJobParams contains all parameters needed to render the BuildKit job template
type BuildKitJobParams struct {
	JobName            string // unitune-build-<timestamp>
	Namespace          string // unitune-build
	BuildID            string // <timestamp>
	ServiceAccountName string // unitune-builder
	S3Bucket           string // unitune-buildctx-{accountId}-{region}
	S3Key              string // contexts/<timestamp>.tar
	ECRRegistry        string // {accountId}.dkr.ecr.{region}.amazonaws.com
	ImageName          string // Repository name from config
	ImageTag           string // Set from context directory name
	Dockerfile         string // Path inside the build context
	AWSRegion          string // From AWS config
	TimeoutSeconds     int64  // Kubernetes stops the build after this, even if the CLI is gone
	Secrets            []string
	Nydus              bool // Makes the kind of image that AppParams.Nydus needs
}

// ImageURI is the full address the image is pushed to
func (p BuildKitJobParams) ImageURI() string {
	return fmt.Sprintf("%s/%s:%s", p.ECRRegistry, p.ImageName, p.ImageTag)
}

// RenderBuildKitJob renders the BuildKit job template with the given parameters
func RenderBuildKitJob(params BuildKitJobParams) (*batchv1.Job, error) {
	rendered, err := render("buildkit_job.yaml", params)
	if err != nil {
		return nil, err
	}

	var job batchv1.Job
	if err := yaml.Unmarshal(rendered, &job); err != nil {
		return nil, fmt.Errorf("failed to unmarshal rendered job yaml: %w", err)
	}

	return &job, nil
}

// RenderBuildKitJobYAML renders the BuildKit job template and returns the raw YAML string
func RenderBuildKitJobYAML(params BuildKitJobParams) (string, error) {
	rendered, err := render("buildkit_job.yaml", params)
	if err != nil {
		return "", err
	}

	return string(rendered), nil
}

// templateFuncs has json for values a user chose: JSON is valid YAML, whatever characters it holds
var templateFuncs = template.FuncMap{
	"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	},
}

// render fills in one of the embedded templates
func render(name string, params any) ([]byte, error) {
	tmpl, err := template.New(name).Funcs(templateFuncs).ParseFS(TemplatesFS, "templates/"+name)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template %s: %w", name, err)
	}

	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, params); err != nil {
		return nil, fmt.Errorf("failed to render template %s: %w", name, err)
	}
	return rendered.Bytes(), nil
}
