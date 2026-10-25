// Package buildinfo reports which version of the code is running.
package buildinfo

import "runtime/debug"

// Version returns the git commit the binary was built from, shortened to
// 7 characters, with "-dirty" if there were uncommitted changes.
//
// Go records this automatically when building inside a git repository
// (go build). go run and go test don't record it, so Version returns "dev".
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}

	var revision string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	return format(revision, dirty)
}

// format builds the version string from the raw build settings.
func format(revision string, dirty bool) string {
	if revision == "" {
		return "dev"
	}
	if len(revision) > 7 {
		revision = revision[:7]
	}
	if dirty {
		revision += "-dirty"
	}
	return revision
}
