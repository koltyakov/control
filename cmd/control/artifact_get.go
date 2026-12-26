package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/koltyakov/control/internal/client"
)

// artifactGetCLI prints nothing on success. args are the artifact ID, the
// destination and options.
func artifactGetCLI(ctx context.Context, c client.Client, node string, args []string) error {
	f := flag.NewFlagSet("artifact get", flag.ContinueOnError)
	overwrite := f.Bool("overwrite", false, "replace an existing regular file or symbolic link")
	if err := f.Parse(args[2:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("usage: control artifact get NODE ID LOCAL_PATH [--overwrite]")
	}
	result, err := c.DownloadArtifact(ctx, client.DownloadSpec{Node: node, ID: args[0], LocalPath: args[1], Overwrite: *overwrite})
	if result.Warning != "" {
		fmt.Fprintln(os.Stderr, "warning:", result.Warning)
	}
	return err
}
