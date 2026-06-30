//go:build erofs_dataorder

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

package imageoptimize

import (
	erofs "github.com/erofs/go-erofs"
)

// layoutOpts returns the go-erofs writer options that apply opts.Rank and
// opts.MetadataFirst to the data-block layout.
func layoutOpts(opts RebuildOptions) ([]erofs.CreateOpt, error) {
	createOpts := []erofs.CreateOpt{erofs.WithDataOrder(opts.Rank)}
	if opts.MetadataFirst {
		createOpts = append(createOpts, erofs.WithMetadataFirst())
	}
	return createOpts, nil
}
