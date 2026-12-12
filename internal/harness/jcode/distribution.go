package jcode

import (
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/zigai/aht/v2/internal/harness"
)

func distributionInstall(version string, work string, bin string) []harness.DistributionCommand {
	assetName := jcodeReleaseAsset()
	archive := filepath.Join(work, assetName)
	extractDir := filepath.Join(work, "extract")

	return []harness.DistributionCommand{
		harness.DownloadCommand(
			"https://github.com/1jehuang/jcode/releases/download/"+version+"/"+assetName,
			archive,
		),
		{
			Name: "sh",
			Args: []string{
				"-eu",
				"-c",
				fmt.Sprintf(
					`mkdir -p %s %s && tar -xzf %s -C %s && cp -f %s/jcode-* %s/ && `+
						`mv -f %s/%s %s/jcode && chmod +x %s/jcode`,
					harness.ShellQuote(extractDir),
					harness.ShellQuote(bin),
					harness.ShellQuote(archive),
					harness.ShellQuote(extractDir),
					harness.ShellQuote(extractDir),
					harness.ShellQuote(bin),
					harness.ShellQuote(bin),
					harness.ShellQuote(jcodeBinaryName()),
					harness.ShellQuote(bin),
					harness.ShellQuote(bin),
				),
			},
			Env: nil,
		},
	}
}

func jcodeBinaryName() string {
	arch := "x86_64"
	if runtime.GOARCH == "arm64" {
		arch = "aarch64"
	}

	osName := "linux"
	if runtime.GOOS == "darwin" {
		osName = "macos"
	}

	return "jcode-" + osName + "-" + arch
}

func jcodeReleaseAsset() string {
	return jcodeBinaryName() + ".tar.gz"
}
