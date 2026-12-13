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

package blockfill

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// maxSocketPath is the longest socket path every platform accepts in a
// sockaddr_un (104 bytes on macOS, including the terminating NUL).
const maxSocketPath = 103

// dial connects to the socket at path. Socket paths may be longer than a
// sockaddr_un allows; such paths are reached through a shorter alias of
// their directory.
func dial(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	if len(path) <= maxSocketPath {
		return d.DialContext(ctx, "unix", path)
	}
	var conn net.Conn
	err := withShortDir(filepath.Dir(path), func(dir string) error {
		var err error
		conn, err = d.DialContext(ctx, "unix", filepath.Join(dir, filepath.Base(path)))
		return err
	})
	return conn, err
}

// listen creates a socket at path. The socket is bound under a temporary
// name and renamed to path, replacing any stale socket there without a
// moment in which path does not exist. Closing the listener leaves the
// socket in place.
func listen(path string) (net.Listener, error) {
	var b [8]byte
	rand.Read(b[:])
	tmp := "." + hex.EncodeToString(b[:]) + ".sock"
	dir := filepath.Dir(path)

	var l *net.UnixListener
	bind := func(dir string) error {
		var err error
		l, err = net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, tmp), Net: "unix"})
		return err
	}
	var err error
	if len(filepath.Join(dir, tmp)) <= maxSocketPath {
		err = bind(dir)
	} else {
		err = withShortDir(dir, bind)
	}
	if err != nil {
		return nil, fmt.Errorf("blockfill: listen on %s: %w", path, err)
	}
	l.SetUnlinkOnClose(false)
	if err := os.Rename(filepath.Join(dir, tmp), path); err != nil {
		l.Close()
		os.Remove(filepath.Join(dir, tmp))
		return nil, fmt.Errorf("blockfill: listen on %s: %w", path, err)
	}
	return l, nil
}
