// Command authorization is the bookmarks service as the fifth chapter of
// Learn leaves it: callers authenticate with API keys, and see only their
// own bookmarks.
package main

import (
	"context"
	"flag"
	"os"

	"github.com/thec1oud/galleon"
	"github.com/thec1oud/galleon/cli"
	"github.com/thec1oud/galleon/coord/local"
	"github.com/thec1oud/galleon/pg"
	"github.com/thec1oud/galleon/server"
)

// docs:start main
func options(env galleon.Env) []galleon.Option {
	return []galleon.Option{
		galleon.Name("bookmarks"),
		galleon.Environment(env),
		galleon.Coordination(local.New()),
		galleon.Deploy(galleon.SingleNode),
		galleon.ConfigFile("config.json"),
		galleon.Modules(server.Module(), pg.Module(), Security(), Bookmarks{}),
	}
}

// docs:end main

// main serves, or runs the command after the flags, such as migrate plan.
func main() {
	dev := flag.Bool("dev", false, "apply migrations at boot, as in development")
	flag.Parse()
	env := galleon.Production
	if *dev {
		env = galleon.Development
	}
	os.Exit(cli.Main(context.Background(), flag.Args(), options(env)...))
}
