package spaces

import (
	"fmt"
	"slices"
	"strings"
)

// programs are the commands Debian packages in a Space's packages.txt bring, and their Homebrew names.
var programs = map[string]struct{ command, brew string }{
	"ffmpeg":          {"ffmpeg", "ffmpeg"},
	"espeak":          {"espeak-ng", "espeak-ng"},
	"espeak-ng":       {"espeak-ng", "espeak-ng"},
	"tesseract-ocr":   {"tesseract", "tesseract"},
	"poppler-utils":   {"pdftoppm", "poppler"},
	"sox":             {"sox", "sox"},
	"graphviz":        {"dot", "graphviz"},
	"pandoc":          {"pandoc", "pandoc"},
	"cmake":           {"cmake", "cmake"},
	"wget":            {"wget", "wget"},
	"git-lfs":         {"git-lfs", "git-lfs"},
	"aria2":           {"aria2c", "aria2"},
	"rubberband-cli":  {"rubberband", "rubberband"},
	"libreoffice":     {"soffice", "--cask libreoffice"},
	"chromium-driver": {"chromedriver", "--cask chromedriver"},
	"default-jre":     {"java", "openjdk"},
	"default-jdk":     {"javac", "openjdk"},
	"build-essential": {"cc", ""},
	"openjdk-17-jdk":  {"javac", "openjdk@17"},
	"imagemagick":     {"convert", "imagemagick"},
	"potrace":         {"potrace", "potrace"},
	"fluidsynth":      {"fluidsynth", "fluid-synth"},
}

// missingPrograms names the commands packages.txt asks for that this computer lacks, and how to install them;
// empty when there are none. The libraries it lists come with Python packages' own builds, mostly.
func missingPrograms(packages, goos string, look func(string) (string, error)) string {
	var missing, install []string
	for _, line := range strings.Split(packages, "\n") {
		line, _, _ = strings.Cut(line, "#")
		for _, name := range strings.Fields(line) {
			name, _, _ = strings.Cut(name, "=")
			p, ok := programs[strings.ToLower(name)]
			if !ok || slices.Contains(missing, p.command) {
				continue
			}
			if _, err := look(p.command); err == nil {
				continue
			}
			missing = append(missing, p.command)
			switch {
			case goos != "darwin":
				install = append(install, "sudo apt install "+name)
			case p.brew == "":
				install = append(install, "xcode-select --install")
			default:
				install = append(install, "brew install "+p.brew)
			}
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("The Space uses %s, which this computer lacks. Install with: %s", strings.Join(missing, ", "), strings.Join(install, "; "))
}
