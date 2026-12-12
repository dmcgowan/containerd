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

// Package layered presents a stack of EROFS layers as one read-only tree,
// applying overlayfs whiteouts and opaque directories the way a kernel
// overlay mount of the same layers would.
package layered

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"

	erofs "github.com/erofs/go-erofs"
)

// Layer is one EROFS image.
type Layer struct {
	// FS is the image opened with erofs.Open.
	FS fs.FS
	// Devices are the image's data devices: index 0 is the image itself,
	// index n is the n-th extra device.
	Devices []io.ReaderAt
}

// NewLayer opens an EROFS image read from r, with optional extra data
// devices.
func NewLayer(r io.ReaderAt, devices ...io.ReaderAt) (*Layer, error) {
	var opts []erofs.OpenOpt
	if len(devices) > 0 {
		opts = append(opts, erofs.WithExtraDevices(devices...))
	}
	f, err := erofs.Open(r, opts...)
	if err != nil {
		return nil, err
	}
	return &Layer{FS: f, Devices: append([]io.ReaderAt{r}, devices...)}, nil
}

// View is a merged tree over layers, top layer first.
type View struct {
	layers []*Layer
}

// New returns a view of layers, ordered top first.
func New(layers ...*Layer) (*View, error) {
	if len(layers) == 0 {
		return nil, errors.New("layered: no layers")
	}
	return &View{layers: layers}, nil
}

type location struct {
	layer int
	path  string
}

// Entry is one name in the merged tree.
type Entry struct {
	// Info describes the entry, from the topmost layer that has it.
	Info fs.FileInfo
	// Name is the entry's base name.
	Name string

	view *View
	loc  location
	dirs []location // for a directory, every layer that contributes to it

	rangesOnce sync.Once
	ranges     []erofs.DataRange
}

func lstat(fsys fs.FS, name string) (fs.FileInfo, error) {
	if l, ok := fsys.(fs.ReadLinkFS); ok {
		return l.Lstat(name)
	}
	return fs.Stat(fsys, name)
}

// IsWhiteout reports whether fi is an overlayfs whiteout: a character
// device with device number 0.
func IsWhiteout(fi fs.FileInfo) bool {
	if fi.Mode()&fs.ModeCharDevice == 0 {
		return false
	}
	r, ok := fi.(interface{ Rdev() uint64 })
	return ok && r.Rdev() == 0
}

// IsOpaque reports whether fi is an overlayfs opaque directory, which hides
// the same directory in lower layers.
func IsOpaque(fi fs.FileInfo) bool {
	x, ok := fi.(interface{ GetXattr(string) (string, bool) })
	if !ok {
		return false
	}
	for _, name := range []string{"trusted.overlay.opaque", "user.overlay.opaque"} {
		if v, ok := x.GetXattr(name); ok && v == "y" {
			return true
		}
	}
	return false
}

// Root returns the root directory.
func (v *View) Root() (*Entry, error) {
	root := &Entry{Name: "/", view: v}
	for i, l := range v.layers {
		fi, err := lstat(l.FS, ".")
		if err != nil {
			return nil, fmt.Errorf("layered: layer %d root: %w", i, err)
		}
		if root.Info == nil {
			root.Info = fi
			root.loc = location{i, "."}
		}
		root.dirs = append(root.dirs, location{i, "."})
		if IsOpaque(fi) {
			break
		}
	}
	return root, nil
}

func join(dir, name string) string {
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// Lookup returns the entry name in directory dir, or an error matching
// fs.ErrNotExist.
func (v *View) Lookup(dir *Entry, name string) (*Entry, error) {
	if !dir.Info.IsDir() {
		return nil, fs.ErrInvalid
	}
	var e *Entry
	for _, d := range dir.dirs {
		p := join(d.path, name)
		fi, err := lstat(v.layers[d.layer].FS, p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if IsWhiteout(fi) {
			break
		}
		if e == nil {
			e = &Entry{Info: fi, Name: name, view: v, loc: location{d.layer, p}}
			if !fi.IsDir() {
				break
			}
		} else if !fi.IsDir() {
			// A non-directory below a directory is hidden by it.
			break
		}
		e.dirs = append(e.dirs, location{d.layer, p})
		if IsOpaque(fi) {
			break
		}
	}
	if e == nil {
		return nil, fs.ErrNotExist
	}
	return e, nil
}

// Walk looks up a slash-separated path from the root.
func (v *View) Walk(p string) (*Entry, error) {
	e, err := v.Root()
	if err != nil {
		return nil, err
	}
	for name := range strings.SplitSeq(path.Clean("/" + p)[1:], "/") {
		if name == "" {
			continue
		}
		if e, err = v.Lookup(e, name); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// ReadDir returns the entries of directory dir, sorted by name.
func (v *View) ReadDir(dir *Entry) ([]*Entry, error) {
	if !dir.Info.IsDir() {
		return nil, fs.ErrInvalid
	}
	type state struct {
		e *Entry // nil for a name hidden by a whiteout
		// closed is set once lower layers can no longer contribute.
		closed bool
	}
	states := map[string]*state{}
	for _, d := range dir.dirs {
		ents, err := fs.ReadDir(v.layers[d.layer].FS, d.path)
		if err != nil {
			return nil, err
		}
		for _, de := range ents {
			name := de.Name()
			st := states[name]
			if st != nil && st.closed {
				continue
			}
			fi, err := de.Info()
			if err != nil {
				return nil, err
			}
			p := join(d.path, name)
			if st == nil {
				if IsWhiteout(fi) {
					states[name] = &state{closed: true}
					continue
				}
				e := &Entry{Info: fi, Name: name, view: v, loc: location{d.layer, p}}
				st = &state{e: e, closed: !fi.IsDir() || IsOpaque(fi)}
				if fi.IsDir() {
					e.dirs = []location{{d.layer, p}}
				}
				states[name] = st
				continue
			}
			// The name is a directory in a higher layer.
			if IsWhiteout(fi) || !fi.IsDir() {
				st.closed = true
				continue
			}
			st.e.dirs = append(st.e.dirs, location{d.layer, p})
			st.closed = IsOpaque(fi)
		}
	}
	out := make([]*Entry, 0, len(states))
	for _, st := range states {
		if st.e != nil {
			out = append(out, st.e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReadLink returns the target of a symbolic link.
func (v *View) ReadLink(e *Entry) (string, error) {
	l, ok := v.layers[e.loc.layer].FS.(fs.ReadLinkFS)
	if !ok {
		return "", fs.ErrInvalid
	}
	return l.ReadLink(e.loc.path)
}

// ReadAt reads the content of regular file e.
func (v *View) ReadAt(e *Entry, p []byte, off int64) (int, error) {
	size := e.Info.Size()
	if off >= size {
		return 0, io.EOF
	}
	if int64(len(p)) > size-off {
		p = p[:size-off]
	}
	e.rangesOnce.Do(func() {
		if dr, ok := e.Info.(interface{ DataRange() []erofs.DataRange }); ok {
			e.ranges = dr.DataRange()
		}
	})
	if e.ranges == nil {
		return v.readSequential(e, p, off)
	}
	layer := v.layers[e.loc.layer]
	n := 0
	var pos int64
	for _, r := range e.ranges {
		if n == len(p) {
			break
		}
		end := pos + r.Size
		if end <= off+int64(n) {
			pos = end
			continue
		}
		start := off + int64(n) - pos
		want := min(r.Size-start, int64(len(p)-n))
		dst := p[n : n+int(want)]
		if r.Offset < 0 {
			clear(dst)
		} else {
			if int(r.Device) >= len(layer.Devices) {
				return n, fmt.Errorf("layered: %s: data device %d not available", e.loc.path, r.Device)
			}
			if _, err := layer.Devices[r.Device].ReadAt(dst, r.Offset+start); err != nil && !errors.Is(err, io.EOF) {
				return n, err
			}
		}
		n += int(want)
		pos = end
	}
	if n < len(p) {
		return n, io.ErrUnexpectedEOF
	}
	return n, nil
}

// readSequential reads a file whose data has no direct mapping, such as a
// compressed file, through the image reader.
func (v *View) readSequential(e *Entry, p []byte, off int64) (int, error) {
	f, err := v.layers[e.loc.layer].FS.Open(e.loc.path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := io.CopyN(io.Discard, f, off); err != nil {
		return 0, err
	}
	return io.ReadFull(f, p)
}

// Ino returns an inode number for e that is unique within the view.
func (e *Entry) Ino() uint64 {
	var ino uint64
	if i, ok := e.Info.(interface{ Ino() uint64 }); ok {
		ino = i.Ino()
	}
	return uint64(e.loc.layer)<<48 | ino&(1<<48-1)
}

// Xattrs returns the entry's extended attributes, without the overlayfs
// attributes the view has already applied.
func (e *Entry) Xattrs() map[string]string {
	x, ok := e.Info.(interface{ GetAllXattr() map[string]string })
	if !ok {
		return nil
	}
	out := map[string]string{}
	for k, val := range x.GetAllXattr() {
		if strings.HasPrefix(k, "trusted.overlay.") || strings.HasPrefix(k, "user.overlay.") {
			continue
		}
		out[k] = val
	}
	return out
}
