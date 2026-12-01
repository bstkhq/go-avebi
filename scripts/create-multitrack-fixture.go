// Generate the same multilingual fixture used by integration tests.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/erparts/go-avebi/internal/testmedia"
	"os"
)

func main() {
	width := flag.Int("width", 1280, "video width")
	height := flag.Int("height", 720, "video height")
	preset := flag.String("preset", "veryfast", "H.264 encoding preset")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: go run ./scripts/create-multitrack-fixture.go [flags] output.mp4")
		os.Exit(2)
	}
	if err := testmedia.Multitrack(context.Background(), flag.Arg(0), testmedia.Options{Width: *width, Height: *height, Preset: *preset}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
