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

// Package rootfs assembles a container rootfs from EROFS layer mounts in the
// shim, serving the layers over FUSE.
package rootfs

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	apitypes "github.com/containerd/containerd/api/types"

	"github.com/containerd/containerd/v2/pkg/blockfill"
)

// LayerSpec is one EROFS layer of a rootfs.
type LayerSpec struct {
	// Path is the image file of the layer.
	Path string
	// Lazy is set for a layer filled lazily through BlockFill.
	Lazy bool
	// Devices are the data device files of a local layer.
	Devices []string
}

// Plan is a rootfs made of read-only EROFS layers and an optional writable
// upper directory.
type Plan struct {
	// Lowers are the layers, top first.
	Lowers []LayerSpec
	// Upper and Work are the overlay upper and work directories; empty for
	// a read-only rootfs.
	Upper, Work string
	// Options are the remaining overlay options, such as uidmap.
	Options []string
}

var (
	mountRef   = regexp.MustCompile(`^\{\{\s*mount\s+(\d+)\s*\}\}$`)
	overlayRef = regexp.MustCompile(`^\{\{\s*overlay\s+(\d+)\s+(\d+)\s*\}\}$`)
)

// ParsePlan recognizes the mount chains the EROFS snapshotter returns: a
// single layer mount, or layer mounts followed by an overlay or bind mount
// referring to them by template. ok is false when mounts are not such a
// chain or contain no layer, and the caller should mount them as usual.
func ParsePlan(mounts []*apitypes.Mount) (_ *Plan, ok bool, _ error) {
	var layers []LayerSpec
	i := 0
	for ; i < len(mounts); i++ {
		l, isLayer := layerSpec(mounts[i])
		if !isLayer {
			break
		}
		layers = append(layers, l)
	}
	if len(layers) == 0 {
		return nil, false, nil
	}
	rest := mounts[i:]
	if len(rest) == 0 {
		if len(layers) != 1 {
			return nil, false, fmt.Errorf("rootfs: %d layer mounts without an overlay", len(layers))
		}
		return &Plan{Lowers: layers}, true, nil
	}
	if len(rest) != 1 {
		return nil, false, nil
	}
	m := rest[0]
	base := m.Type
	if j := strings.LastIndex(base, "/"); j >= 0 {
		base = base[j+1:]
	}
	resolve := func(v string) ([]LayerSpec, error) {
		var out []LayerSpec
		for part := range strings.SplitSeq(v, ":") {
			part = strings.TrimSpace(part)
			if g := mountRef.FindStringSubmatch(part); g != nil {
				n, _ := strconv.Atoi(g[1])
				if n >= len(layers) {
					return nil, fmt.Errorf("rootfs: mount %d out of range", n)
				}
				out = append(out, layers[n])
			} else if g := overlayRef.FindStringSubmatch(part); g != nil {
				a, _ := strconv.Atoi(g[1])
				b, _ := strconv.Atoi(g[2])
				step := 1
				if b < a {
					step = -1
				}
				for k := a; ; k += step {
					if k < 0 || k >= len(layers) {
						return nil, fmt.Errorf("rootfs: mount %d out of range", k)
					}
					out = append(out, layers[k])
					if k == b {
						break
					}
				}
			} else {
				return nil, fmt.Errorf("rootfs: unsupported lower %q", part)
			}
		}
		return out, nil
	}
	switch base {
	case "bind":
		lowers, err := resolve(m.Source)
		if err != nil {
			return nil, false, err
		}
		return &Plan{Lowers: lowers}, true, nil
	case "overlay":
		p := &Plan{}
		for _, o := range m.Options {
			switch {
			case strings.HasPrefix(o, "lowerdir="):
				lowers, err := resolve(strings.TrimPrefix(o, "lowerdir="))
				if err != nil {
					return nil, false, err
				}
				p.Lowers = lowers
			case strings.HasPrefix(o, "upperdir="):
				p.Upper = strings.TrimPrefix(o, "upperdir=")
			case strings.HasPrefix(o, "workdir="):
				p.Work = strings.TrimPrefix(o, "workdir=")
			case strings.HasPrefix(o, "X-containerd."):
				// Transform options for the mount manager, such as mkdir;
				// the directories already exist in non-block mode.
			default:
				p.Options = append(p.Options, o)
			}
		}
		if len(p.Lowers) == 0 {
			return nil, false, errors.New("rootfs: overlay without lowerdir")
		}
		if strings.Contains(p.Upper, "{{") || strings.Contains(p.Work, "{{") {
			return nil, false, nil
		}
		return p, true, nil
	}
	return nil, false, nil
}

func layerSpec(m *apitypes.Mount) (LayerSpec, bool) {
	switch m.Type {
	case "block":
		if !blockfill.Enabled(m.Options) {
			return LayerSpec{}, false
		}
		return LayerSpec{Path: m.Source, Lazy: true}, true
	case "erofs":
		l := LayerSpec{Path: m.Source}
		for _, o := range m.Options {
			if d, ok := strings.CutPrefix(o, "device="); ok {
				l.Devices = append(l.Devices, d)
			}
		}
		return l, true
	}
	return LayerSpec{}, false
}
