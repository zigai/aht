package harness

const (
	DistributionNPM     DistributionSource = "npm"
	DistributionPyPI    DistributionSource = "pypi"
	DistributionGitHub  DistributionSource = "github"
	DistributionChannel DistributionSource = "channel"
	// DistributionWeekly harnesses have no queryable release feed and are
	// checked on a schedule instead of per release.
	DistributionWeekly DistributionSource = "weekly"
)

const (
	DistributionFamilyTreeExtension DistributionFamily = "tree-extension"
	DistributionFamilyPartPlugin    DistributionFamily = "part-plugin"
)

type DistributionSource string

// DistributionFamily groups harnesses that share integration code, so a change
// to one rechecks the others.
type DistributionFamily string

//exhaustruct:optional
type Distribution struct {
	Source        DistributionSource
	Family        DistributionFamily
	Package       string
	Repo          string
	Asset         string
	URL           string
	MaxVersion    string
	Directory     string
	PackageExtras string
	// Python is the uv interpreter request for PyPI packages. uv ignores the
	// upper bound of a package's requires-python when it picks an interpreter.
	Python  string
	Install func(
		version string,
		workDir string,
		binPath string,
	) []DistributionCommand
}

type DistributionCommand struct {
	Name string
	Args []string
	Env  []string
}

func DownloadCommand(url string, path string) DistributionCommand {
	return DistributionCommand{
		Name: "curl",
		Args: []string{
			"--fail",
			"--silent",
			"--show-error",
			"--location",
			"--retry",
			"3",
			"--max-time",
			"180",
			"--output",
			path,
			url,
		},
		Env: nil,
	}
}
