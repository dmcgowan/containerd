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

package cache_test

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	contentindex "github.com/containerd/containerd/v2/core/content/index"
	"github.com/containerd/containerd/v2/core/content/index/cache"
	"github.com/containerd/containerd/v2/core/content/index/provider"
	"github.com/containerd/containerd/v2/pkg/blockfill"
	"github.com/opencontainers/go-digest"
)

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFillSocket(t *testing.T) {
	chunks, chunkData := makeChunks(512, 512, 512)
	total := totalSize(chunks)
	dgst := digest.FromString("fill-socket")
	store := &fakeIndexStore{info: contentindex.Info{Digest: dgst, Size: total}, missing: chunks}
	root := t.TempDir()
	c := cache.New(root, store, &fakeContentStore{data: chunkData})

	if err := c.Prepare(testCtx(), blobDesc(dgst, total), &fakeProvider{}); err != nil {
		t.Fatal(err)
	}
	data := cache.BackingFilePath(root, dgst)
	sock := blockfill.SocketPath(data)
	if _, err := os.Stat(sock); err != nil {
		t.Fatalf("no fill socket for an incomplete blob: %v", err)
	}

	src, err := blockfill.Open(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	b := make([]byte, 10)
	if _, err := src.ReadAt(b, 600); err != nil {
		t.Fatal(err)
	}
	if b[0] != 2 {
		t.Fatalf("read %d from chunk 1, want 2", b[0])
	}
	if n := atomic.LoadInt32(&store.fillCalled); n != 1 {
		t.Fatalf("reading one chunk filled %d chunks", n)
	}

	if err := src.Ensure(context.Background(), 0, total); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "socket removal", func() bool {
		_, err := os.Stat(sock)
		return os.IsNotExist(err)
	})
	waitUntil(t, "client sees complete", src.Complete)
	if _, err := os.Stat(filepath.Join(filepath.Dir(sock), "namespace")); !os.IsNotExist(err) {
		t.Fatalf("namespace file of a complete blob: %v", err)
	}

	// Attaching a complete blob serves no socket.
	h, err := c.Attach(testCtx(), blobDesc(dgst, total), &fakeProvider{})
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket of a complete blob: %v", err)
	}
}

func TestFillSocketRecover(t *testing.T) {
	chunks, chunkData := makeChunks(512, 512)
	total := totalSize(chunks)
	dgst := digest.FromString("fill-socket-recover")
	p := &namedProvider{name: "recover-test"}
	provider.Global.Register(p)
	t.Cleanup(func() { provider.Global.Unregister(p.Name()) })
	store := &fakeIndexStore{info: contentindex.Info{Digest: dgst, Size: total, Provider: p.Name()}, missing: chunks}
	root := t.TempDir()
	cs := &fakeContentStore{data: chunkData}

	if err := cache.New(root, store, cs).Prepare(testCtx(), blobDesc(dgst, total), p); err != nil {
		t.Fatal(err)
	}

	// A new cache over the same root, as after a daemon restart, serves
	// the socket again and fills through the registered provider.
	c := cache.New(root, store, cs)
	if err := c.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	src, err := blockfill.Open(context.Background(), cache.BackingFilePath(root, dgst))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	b := make([]byte, 1)
	if _, err := src.ReadAt(b, 0); err != nil {
		t.Fatal(err)
	}
	if b[0] != 1 {
		t.Fatalf("read %d from chunk 0, want 1", b[0])
	}
}

type namedProvider struct {
	fakeProvider
	name string
}

func (p *namedProvider) Name() string { return p.name }
