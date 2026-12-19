package buildinfo

import (
	"runtime/debug"
	"strings"
)

var (
	version = ""
	commit  = "unknown"

	readBuildInfo = debug.ReadBuildInfo
)

type Info struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

func Current() Info {
	v := fallback(version, "")
	if v == "" {
		v = moduleVersion()
	}
	return Info{Version: fallback(v, "dev"), Commit: fallback(commit, "unknown")}
}

func moduleVersion() string {
	info, ok := readBuildInfo()
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs" {
			return ""
		}
	}
	return strings.TrimPrefix(info.Main.Version, "v")
}

func fallback(value string, def string) string {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		return trimmed
	}
	return def
}
