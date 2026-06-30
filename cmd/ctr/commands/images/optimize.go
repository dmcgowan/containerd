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
	"fmt"

	"github.com/containerd/containerd/v2/cmd/ctr/commands"
	"github.com/containerd/containerd/v2/core/images/converter"
	"github.com/containerd/containerd/v2/core/images/converter/erofs"
	"github.com/urfave/cli/v3"
)

var optimizeCommand = &cli.Command{
	Name:      "optimize",
	Usage:     "Rebuild a chunked EROFS image with data blocks collocated by a fanotify access trace",
	ArgsUsage: "[flags] <source_ref> <target_ref>",
	Description: `Rebuild each chunked+zstd EROFS layer of a source image so that its
data blocks are physically collocated according to an empirical access
trace captured by ctrdscope.  The result is a new image whose chunks
align with the workload's actual demand: a single fanotify-driven
chunk fault during 'ctr run' pulls bytes the workload is most likely
to read next, instead of unrelated cold data.

Pipeline per chunked EROFS layer:

  1. Look up the layer's materialised cache file under --cache-root.
  2. Open it with go-erofs to map every offset → owning file path.
  3. Load the JSONL trace (from 'ctrdscope export'), filtered to the
     layer's digest.  Build a per-path rank from first-touch order.
  4. Rebuild the EROFS image with the rank applied to data-block
     placement (preserves filesystem semantics; only physical block
     addresses are permuted).
  5. If the source carried dm-verity annotations, regenerate a fresh
     merkle tree against the rebuilt bytes.
  6. Re-emit the chunked+zstd blob with chunked.Build (--chunk-size
     overrides the target compressed frame size).

Non-EROFS and non-chunked layers pass through unchanged.

Examples:

  # 1. Capture a trace by running the workload:
  #    (assumes ctrdscope is tailing the containerd log)
  ctrdscope --log containerd.log export --out /tmp/trace.jsonl

  # 2. Optimise:
  ctr images optimize \
      --trace /tmp/trace.jsonl \
      --cache-root /var/lib/containerd/io.containerd.cache.v1.local/blobs \
      docker.io/dmcgowan/pytorch:erofs \
      docker.io/me/pytorch:erofs-optimized
`,
	Flags: []cli.Flag{
		&cli.StringFlag{
			Name:     "trace",
			Usage:    "Path to the JSONL trace produced by 'ctrdscope export'",
			Required: true,
		},
		&cli.StringFlag{
			Name:     "cache-root",
			Usage:    "Path to the indexed-content cache blobs directory (e.g. <state>/io.containerd.cache.v1.local/blobs).  Required to locate the materialised lazy backing files.",
			Required: true,
		},
		&cli.IntFlag{
			Name:  "chunk-size",
			Usage: "Target compressed frame size in bytes for the re-emitted chunk index (default: chunked.TargetFrameSize ≈ 4.5 MiB)",
		},
		&cli.IntFlag{
			Name:  "block-size",
			Usage: "EROFS block size for the rebuild (default: preserve source)",
		},
		&cli.Float64Flag{
			Name:  "coverage-min",
			Usage: "Minimum coverage (RankedFiles / TotalFiles) below which a layer is refused.  Default 0.005 (0.5%).",
			Value: 0.005,
		},
		&cli.BoolFlag{
			Name:  "allow-missing-trace",
			Usage: "Pass through layers with no trace events (or no cache file) unchanged, instead of erroring.",
		},
		&cli.BoolFlag{
			Name:  "metadata-first",
			Usage: "Lay out the EROFS inode table immediately after the superblock (default on).  Combined with trace-driven file ordering this puts SB + metadata in chunk 0 and hot file data in the next few chunks of the chunked +zstd encoding, minimising chunks faulted at container start.  Disable with --metadata-first=false to keep the source's data-first layout (useful for byte-comparison runs).",
			Value: true,
		},
	},
	DisableSliceFlagSeparator: true,
	Action: func(ctx context.Context, cmd *cli.Command) error {
		if cmd.NArg() != 2 {
			return errors.New("usage: ctr images optimize [flags] <source_ref> <target_ref>")
		}
		srcRef := cmd.Args().Get(0)
		targetRef := cmd.Args().Get(1)

		optimizeOpts := erofs.OptimizeOptions{
			TracePath:         cmd.String("trace"),
			CacheRoot:         cmd.String("cache-root"),
			ChunkSize:         cmd.Int("chunk-size"),
			BlockSize:         cmd.Int("block-size"),
			CoverageMin:       cmd.Float64("coverage-min"),
			AllowMissingTrace: cmd.Bool("allow-missing-trace"),
			MetadataFirst:     cmd.Bool("metadata-first"),
		}

		convertOpts := []converter.Opt{
			converter.WithLayerConvertFunc(erofs.LayerConvertFuncOptimize(optimizeOpts)),
			converter.WithUpdateManifest(erofs.UpdateManifestPlatform),
		}

		client, ctx, cancel, err := commands.NewClient(ctx, cmd)
		if err != nil {
			return err
		}
		defer cancel()

		newImg, err := converter.Convert(ctx, client, targetRef, srcRef, convertOpts...)
		if err != nil {
			return fmt.Errorf("optimize: %w", err)
		}
		fmt.Fprintln(cmd.Root().Writer, newImg.Target.Digest.String())
		return nil
	},
}
