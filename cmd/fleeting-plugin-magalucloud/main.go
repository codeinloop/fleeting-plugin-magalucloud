// Command fleeting-plugin-magalucloud is the GitLab Runner fleeting plugin
// for Magalu Cloud.
package main

import (
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"

	magalucloud "gitlab.com/codeinloop/fleeting-plugin-magalucloud"
)

func main() {
	// Stdout is the go-plugin handshake pipe: never write to it directly.
	plugin.Main(&magalucloud.InstanceGroup{}, magalucloud.Version)
}
