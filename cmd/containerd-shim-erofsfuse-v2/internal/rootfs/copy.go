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

package rootfs

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/containerd/log"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-erofsfuse-v2/internal/layered"
)

// Copy writes the merged tree of view into dir. Ownership is kept only when
// the process may change it; device nodes are skipped when they cannot be
// created.
func Copy(ctx context.Context, view *layered.View, dir string) error {
	root, err := view.Root()
	if err != nil {
		return err
	}
	c := &copier{ctx: ctx, view: view, chown: os.Geteuid() == 0}
	if err := c.dir(root, dir); err != nil {
		return err
	}
	log.G(ctx).WithFields(log.Fields{
		"files":   c.files,
		"bytes":   c.bytes,
		"skipped": c.skipped,
	}).Info("erofsfuse: copied layers into rootfs")
	return nil
}

type copier struct {
	ctx     context.Context
	view    *layered.View
	chown   bool
	files   int
	bytes   int64
	skipped int
}

type entryReader struct {
	view *layered.View
	e    *layered.Entry
}

func (r entryReader) ReadAt(p []byte, off int64) (int, error) { return r.view.ReadAt(r.e, p, off) }

func (c *copier) owner(e *layered.Entry, p string) {
	if !c.chown {
		return
	}
	if o, ok := e.Info.(interface {
		UID() uint32
		GID() uint32
	}); ok {
		os.Lchown(p, int(o.UID()), int(o.GID()))
	}
}

func (c *copier) dir(d *layered.Entry, p string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	// Writable while its children are created; its mode is set afterwards.
	if err := os.MkdirAll(p, 0o700); err != nil {
		return err
	}
	ents, err := c.view.ReadDir(d)
	if err != nil {
		return err
	}
	for _, e := range ents {
		// ReadDir entries only describe this layer's view of a directory;
		// a lookup gives every layer that contributes to it.
		e, err := c.view.Lookup(d, e.Name)
		if err != nil {
			return err
		}
		target := filepath.Join(p, e.Name)
		mode := e.Info.Mode()
		switch {
		case mode.IsDir():
			if err := c.dir(e, target); err != nil {
				return err
			}
		case mode&fs.ModeSymlink != 0:
			link, err := c.view.ReadLink(e)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
			c.owner(e, target)
		case mode.IsRegular():
			if err := c.file(e, target); err != nil {
				return err
			}
		default:
			c.skipped++
			continue
		}
	}
	c.owner(d, p)
	return os.Chmod(p, d.Info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
}

func (c *copier) file(e *layered.Entry, p string) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.NewSectionReader(entryReader{c.view, e}, 0, e.Info.Size()))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	c.files++
	c.bytes += n
	c.owner(e, p)
	return os.Chmod(p, e.Info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky))
}
