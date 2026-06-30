/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package images

import (
	"context"
	"errors"
	"os"

	"github.com/containerd/containerd/v2/cmd/ctr/commands"
	"github.com/containerd/containerd/v2/core/transfer"
	"github.com/containerd/containerd/v2/core/transfer/image"
	"github.com/containerd/containerd/v2/core/transfer/registry"
	"github.com/containerd/log"
	"github.com/containerd/platforms"
	"github.com/urfave/cli/v3"
)

var fetchCommand = &cli.Command{
	Name:      "fetch",
	Usage:     "Fetch an image from a remote into the content store (no unpack)",
	ArgsUsage: "[flags] <ref>",
	Description: `Download all blobs for an image reference into the containerd
content store without creating any snapshots.  This is useful when the blobs
are needed for conversion (ctr image convert) before the image is run.`,
	Flags: append(commands.RegistryFlags,
		&cli.StringSliceFlag{
			Name:  "platform",
			Usage: "Fetch content for a specific platform",
		},
		&cli.BoolFlag{
			Name:  "all-platforms",
			Usage: "Fetch content for all platforms",
		},
		&cli.BoolFlag{
			Name:  "all-metadata",
			Usage: "Fetch metadata for all platforms even if blobs are only fetched for one",
		},
	),
	DisableSliceFlagSeparator: true,
	Action: func(ctx context.Context, cmd *cli.Command) error {
		ref := cmd.Args().First()
		if ref == "" {
			return errors.New("please provide an image reference to fetch")
		}

		client, ctx, cancel, err := commands.NewClient(ctx, cmd)
		if err != nil {
			return err
		}
		defer cancel()

		// Resolve requested platforms.
		var p []platforms.Platform
		if cmd.Bool("all-platforms") {
			// empty means "all"
		} else {
			for _, s := range cmd.StringSlice("platform") {
				ps, err := platforms.Parse(s)
				if err != nil {
					return err
				}
				p = append(p, ps)
			}
			if len(p) == 0 {
				spec := platforms.DefaultSpec()
				if spec.OS == "darwin" {
					spec.OS = "linux"
				}
				p = append(p, spec)
			}
		}

		// Build ImageStore options: platforms + metadata, NO unpack configs.
		var sopts []image.StoreOpt
		sopts = append(sopts, image.WithPlatforms(p...))
		sopts = append(sopts, image.WithAllMetadata)

		ch, err := commands.NewStaticCredentials(ctx, cmd, ref)
		if err != nil {
			return err
		}
		opts := []registry.Opt{
			registry.WithCredentials(ch),
			registry.WithHostDir(cmd.String("hosts-dir")),
		}
		if cmd.Bool("plain-http") {
			opts = append(opts, registry.WithDefaultScheme("http"))
		}
		logStream := log.G(ctx).Writer()
		if cmd.Bool("http-dump") {
			opts = append(opts, registry.WithHTTPDebug(), registry.WithClientStream(logStream))
		}
		if cmd.Bool("http-trace") {
			opts = append(opts, registry.WithHTTPTrace(), registry.WithClientStream(logStream))
		}

		reg, err := registry.NewOCIRegistry(ctx, ref, opts...)
		if err != nil {
			return err
		}
		is := image.NewStore(ref, sopts...)

		pf, done := ProgressHandler(ctx, os.Stdout)
		defer done()

		return client.Transfer(ctx, reg, is, transfer.WithProgress(pf))
	},
}
