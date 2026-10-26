package main

import (
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"

	magalucloud "gitlab.com/codeinloop/fleeting-plugin-magalucloud"
)

func main() {
	plugin.Main(&magalucloud.InstanceGroup{}, magalucloud.Version)
}
