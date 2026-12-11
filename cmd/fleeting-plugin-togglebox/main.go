package main

import (
	togglebox "github.com/toggleboxcloud/fleeting-plugin-togglebox"
	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
)

// Set with -ldflags -X by the Makefile.
var version, revision string

func main() {
	plugin.Main(&togglebox.InstanceGroup{}, plugin.VersionInfo{
		Name:     "fleeting-plugin-togglebox",
		Version:  version,
		Revision: revision,
	})
}
