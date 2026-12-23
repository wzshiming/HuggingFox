package spaces

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Card is the Space configuration from the README front matter
// (https://huggingface.co/docs/hub/spaces-config-reference).
type Card struct {
	SDK           string     `yaml:"sdk"`
	SDKVersion    string     `yaml:"sdk_version"`
	AppFile       string     `yaml:"app_file"`
	AppPort       int        `yaml:"app_port"`
	PythonVersion string     `yaml:"python_version"`
	Models        stringList `yaml:"models"`
	Datasets      stringList `yaml:"datasets"`
}

type stringList []string

func (s *stringList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*s = []string{n.Value}
		return nil
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		return err
	}
	*s = list
	return nil
}

var (
	versionPattern = regexp.MustCompile(`^[0-9][0-9A-Za-z.+-]*$`)
	pythonPattern  = regexp.MustCompile(`^3\.[0-9]+(\.[0-9]+)?$`)
	appFilePattern = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
)

// ParseCard reads the front matter of a Space README and fills HF's defaults.
func ParseCard(readme []byte) (Card, error) {
	var c Card
	readme = bytes.TrimPrefix(readme, []byte("\ufeff"))
	if rest, ok := bytes.CutPrefix(readme, []byte("---")); ok {
		if fm, _, ok := bytes.Cut(rest, []byte("\n---")); ok {
			if err := yaml.Unmarshal(fm, &c); err != nil {
				return c, fmt.Errorf("invalid README front matter: %w", err)
			}
		}
	}
	c.SDK = strings.ToLower(strings.TrimSpace(c.SDK))
	switch c.SDK {
	case "gradio", "streamlit":
		if c.AppFile == "" {
			c.AppFile = "app.py"
		}
	case "static":
		if c.AppFile == "" {
			c.AppFile = "index.html"
		}
	case "docker":
	case "":
		return c, fmt.Errorf("README front matter names no sdk")
	default:
		return c, fmt.Errorf("unsupported sdk %q", c.SDK)
	}
	if c.AppPort == 0 {
		c.AppPort = 7860
	}
	if c.SDKVersion != "" && !versionPattern.MatchString(c.SDKVersion) {
		return c, fmt.Errorf("invalid sdk_version %q", c.SDKVersion)
	}
	if c.PythonVersion == "" {
		c.PythonVersion = "3.10"
	}
	if !pythonPattern.MatchString(c.PythonVersion) {
		return c, fmt.Errorf("invalid python_version %q", c.PythonVersion)
	}
	if c.AppFile != "" && (!appFilePattern.MatchString(c.AppFile) || strings.Contains(c.AppFile, "..")) {
		return c, fmt.Errorf("invalid app_file %q", c.AppFile)
	}
	return c, nil
}
