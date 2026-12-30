// Command mautrix-zalo is a bridge between Matrix and Zalo.
package main

import (
	"github.com/panoti/mautrix-zalo/pkg/connector"
	"maunium.net/go/mautrix/bridgev2/matrix/mxmain"
)

// Filled in by the build.
var (
	Tag       = "unknown"
	Commit    = "unknown"
	BuildTime = "unknown"
)

func main() {
	bridge := mxmain.BridgeMain{
		Name:        "mautrix-zalo",
		URL:         "https://github.com/panoti/mautrix-zalo",
		Description: "A Matrix-Zalo puppeting bridge.",
		Version:     "0.4.3",
		Connector:   &connector.ZaloConnector{},
	}
	bridge.InitVersion(Tag, Commit, BuildTime)
	bridge.Run()
}
