// Package buildinfo holds build-time version metadata injected via -ldflags.
package buildinfo

// Version is the daemon build version, overridden at link time with:
//
//	-X qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo.Version=<version>
var Version = "dev"

// BuildTime is the daemon build timestamp, overridden at link time with:
//
//	-X qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo.BuildTime=<timestamp>
var BuildTime = ""
