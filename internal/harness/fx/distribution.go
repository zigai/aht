package fx

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/zigai/aht/v2/internal/harness"
)

func distributionInstall(version string, work string, bin string) []harness.DistributionCommand {
	assetName := fxReleaseAsset()
	archive := filepath.Join(work, assetName)
	extractDir := filepath.Join(work, "extract")

	return []harness.DistributionCommand{
		harness.DownloadCommand(
			"https://github.com/vercel-labs/fx/releases/download/"+version+"/"+assetName,
			archive,
		),
		{
			Name: "sh",
			Args: []string{
				"-eu",
				"-c",
				fmt.Sprintf(
					`mkdir -p %s %s && tar -xzf %s -C %s && mv -f %s/fx %s/fx && chmod +x %s/fx`,
					harness.ShellQuote(extractDir),
					harness.ShellQuote(bin),
					harness.ShellQuote(archive),
					harness.ShellQuote(extractDir),
					harness.ShellQuote(extractDir),
					harness.ShellQuote(bin),
					harness.ShellQuote(bin),
				),
			},
			Env: nil,
		},
	}
}

func fxReleaseAsset() string {
	arch := "x86_64"
	if runtime.GOARCH == "arm64" {
		arch = "aarch64"
	}

	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	return "fx-" + osName + "-" + arch + ".tar.gz"
}
