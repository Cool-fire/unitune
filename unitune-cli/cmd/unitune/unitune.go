package main

import (
	"github.com/Cool-fire/unitune/pkg/cmd"
	"github.com/Cool-fire/unitune/pkg/cmd/unitune"
)

func main() {
	c, err := unitune.NewCommand().ExecuteC()
	if err != nil && !c.HasParent() { // an unknown command, for which cobra shows no usage
		c.PrintErrf("Run '%s --help' for usage.\n", c.CommandPath())
	}
	cmd.CheckError(err)
}
