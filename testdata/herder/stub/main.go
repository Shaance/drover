// Command stub is the stub herder binary built by tests through
// herdertest.BuildStub. It lives under testdata so the go tool's ./...
// patterns do not install it; BuildStub compiles it explicitly. It answers
// one herder invocation per process.
package main

import (
	"os"

	"github.com/Shaance/drover/internal/herdertest"
)

func main() { os.Exit(herdertest.Main(os.Args[1:])) }
