package cli

import (
	"fmt"
	"runtime/debug"
)

const shortCommitLen = 7

type buildMetadata struct {
	version  string
	commit   string
	built    string
	modified string
}

func currentBuildMetadata() buildMetadata {
	info, _ := debug.ReadBuildInfo()

	return resolveBuildMetadata(version, commit, date, dirty, info)
}

func resolveBuildMetadata(
	v string,
	c string,
	built string,
	modified string,
	info *debug.BuildInfo,
) buildMetadata {
	meta := buildMetadata{
		version:  v,
		commit:   c,
		built:    built,
		modified: modified,
	}
	if info == nil {
		return meta
	}

	if meta.version == "dev" && info.Main.Version != "" && info.Main.Version != "(devel)" {
		meta.version = info.Main.Version
	}

	for _, setting := range info.Settings {
		applyBuildSetting(&meta, setting)
	}

	return meta
}

func applyBuildSetting(meta *buildMetadata, setting debug.BuildSetting) {
	switch setting.Key {
	case "vcs.revision":
		if meta.commit == "none" && setting.Value != "" {
			meta.commit = setting.Value[:min(shortCommitLen, len(setting.Value))]
		}
	case "vcs.time":
		if meta.built == "unknown" && setting.Value != "" {
			meta.built = setting.Value
		}
	case "vcs.modified":
		if meta.modified == "" {
			meta.modified = setting.Value
		}
	}
}

func versionText() string {
	info, _ := debug.ReadBuildInfo()

	return formatVersion(version, commit, dirty, info)
}

func formatVersion(v string, c string, modified string, info *debug.BuildInfo) string {
	meta := resolveBuildMetadata(v, c, date, modified, info)
	commitText := meta.commit

	if meta.modified == "true" {
		commitText += ", dirty"
	}

	return fmt.Sprintf("aht %s (%s)", meta.version, commitText)
}
