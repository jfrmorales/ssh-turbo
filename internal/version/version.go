// Package version holds the build version, injected with -ldflags.
package version

// Version is the ssh-turbo version. Release builds override it with
// -ldflags "-X github.com/jfrmorales/ssh-turbo/internal/version.Version=vX.Y.Z".
var Version = "dev"
