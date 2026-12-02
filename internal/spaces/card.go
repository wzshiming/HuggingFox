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

// dockerfile generates the build recipe for a gradio, streamlit or static Space; has reports which optional
// files the repository carries and needsGit whether its requirements install from git.
func (c Card) dockerfile(has func(string) bool, needsGit bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "FROM python:%s-slim\n", c.PythonVersion)
	b.WriteString("ARG PIP_INDEX_URL\nARG PIP_EXTRA_INDEX_URL\n")
	b.WriteString("ENV PYTHONUNBUFFERED=1 PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1\n")
	b.WriteString("WORKDIR /home/user/app\n")
	// Debian packages only when the Space asks for them: packages.txt, or git for git+ requirements.
	var apt []string
	if needsGit {
		apt = append(apt, "git", "git-lfs")
	}
	if has("packages.txt") {
		b.WriteString("COPY packages.txt /tmp/packages.txt\n")
		apt = append(apt, "$(grep -v '^#' /tmp/packages.txt | tr '\\n' ' ')")
	}
	if len(apt) > 0 && c.SDK != "static" {
		fmt.Fprintf(&b, "RUN apt-get update && apt-get install -y --no-install-recommends %s && rm -rf /var/lib/apt/lists/*\n", strings.Join(apt, " "))
	}
	if has("pre-requirements.txt") {
		b.WriteString("COPY pre-requirements.txt /tmp/pre-requirements.txt\nRUN pip install -r /tmp/pre-requirements.txt\n")
	}
	if has("requirements.txt") {
		b.WriteString("COPY requirements.txt /tmp/requirements.txt\nRUN pip install -r /tmp/requirements.txt\n")
	}
	pin := func(pkg string) string {
		if c.SDKVersion == "" {
			return pkg
		}
		return pkg + "==" + c.SDKVersion
	}
	switch c.SDK {
	case "gradio":
		// As on Spaces, the SDK pin wins over requirements.txt; `spaces` makes @spaces.GPU a no-op off ZeroGPU,
		// and requests is preinstalled on Spaces images, which some gradio releases import without declaring.
		fmt.Fprintf(&b, "RUN pip install %q spaces huggingface_hub requests\n", pin("gradio[oauth,mcp]"))
		b.WriteString("ENV GRADIO_SERVER_NAME=0.0.0.0 GRADIO_SERVER_PORT=7860\n")
	case "streamlit":
		fmt.Fprintf(&b, "RUN pip install %q huggingface_hub requests\n", pin("streamlit"))
	}
	b.WriteString("COPY . .\n")
	switch c.SDK {
	case "gradio":
		fmt.Fprintf(&b, "CMD [\"python\", %q]\n", c.AppFile)
	case "streamlit":
		fmt.Fprintf(&b, "CMD [\"streamlit\", \"run\", %q, \"--server.port=7860\", \"--server.address=0.0.0.0\", \"--server.headless=true\", \"--server.enableCORS=false\", \"--server.enableXsrfProtection=false\"]\n", c.AppFile)
	case "static":
		dir := "."
		if i := strings.LastIndex(c.AppFile, "/"); i >= 0 {
			dir = c.AppFile[:i]
		}
		fmt.Fprintf(&b, "CMD [\"python\", \"-m\", \"http.server\", \"7860\", \"--directory\", %q]\n", dir)
	}
	return b.String()
}
