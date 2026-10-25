package magalucloud

import (
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
)

// These variables are set at link time with -ldflags -X (see the Makefile).
// The defaults apply to builds made without the Makefile.
var (
	NAME      = "fleeting-plugin-magalucloud"
	VERSION   = "dev"
	REVISION  = "HEAD"
	REFERENCE = "HEAD"
	BUILT     = "now"
)

// Version is the build information reported to GitLab Runner. The fleeting
// library reports it instead of the values returned by InstanceGroup.Init.
var Version = newVersionInfo()

func newVersionInfo() plugin.VersionInfo {
	return plugin.VersionInfo{
		Name:      NAME,
		Version:   VERSION,
		Revision:  REVISION,
		Reference: REFERENCE,
		BuiltAt:   BUILT,
	}
}
