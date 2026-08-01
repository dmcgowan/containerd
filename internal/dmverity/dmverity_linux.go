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

package dmverity

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/containerd/log"
	"github.com/google/uuid"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/atomicfile"
	"github.com/containerd/go-dmverity/pkg/utils"
	"github.com/containerd/go-dmverity/pkg/verity"
	"golang.org/x/sys/unix"
)

// isBlockDevice reports whether path is a block special file (as opposed to
// a regular file needing a loop device). Best-effort: any stat failure is
// treated as "not a block device" so the caller falls back to the existing
// loop-wrapping path and surfaces a clearer error from SetupLoop itself.
func isBlockDevice(path string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	return st.Mode&unix.S_IFMT == unix.S_IFBLK
}

func IsSupported() (bool, error) {
	if _, err := os.Stat("/sys/module/dm_verity"); err != nil {
		if os.IsNotExist(err) {
			return false, errors.New("dm_verity module not loaded or built-in")
		}
		return false, fmt.Errorf("failed to check /sys/module/dm_verity: %w", err)
	}

	return true, nil
}

func convertToVerityParams(opts *DmverityOptions) (verity.Params, error) {
	params := verity.DefaultParams()

	if opts != nil {
		if opts.HashAlgorithm != "" {
			params.HashName = opts.HashAlgorithm
		}
		if opts.DataBlockSize > 0 {
			params.DataBlockSize = opts.DataBlockSize
		}
		if opts.HashBlockSize > 0 {
			params.HashBlockSize = opts.HashBlockSize
		}
		if opts.DataBlocks > 0 {
			params.DataBlocks = opts.DataBlocks
		}
		if opts.HashOffset > 0 {
			params.HashAreaOffset = opts.HashOffset
		}
		if opts.HashType > 0 {
			params.HashType = opts.HashType
		}

		if opts.Salt != "" {
			salt, saltSize, err := utils.ApplySalt(opts.Salt, 256)
			if err != nil {
				return params, fmt.Errorf("invalid salt: %w", err)
			}
			params.Salt = salt
			params.SaltSize = saltSize
		}

		if opts.UUID != "" {
			uuidBytes, err := utils.ApplyUUID(opts.UUID, false, opts.NoSuperblock, nil)
			if err != nil {
				return params, fmt.Errorf("invalid UUID: %w", err)
			}
			params.UUID = uuidBytes
		}

		params.NoSuperblock = opts.NoSuperblock
	}

	return params, nil
}

// Format creates a dm-verity hash for a data device and returns the root hash.
// If hashDevice is the same as dataDevice, the hash will be stored on the same device.
func Format(dataDevice, hashDevice string, opts *DmverityOptions) (string, error) {
	if opts == nil {
		opts = DefaultDmverityOptions()
	}

	params, err := convertToVerityParams(opts)
	if err != nil {
		return "", fmt.Errorf("failed to convert options: %w", err)
	}

	if params.DataBlocks == 0 {
		size, err := utils.GetBlockOrFileSize(dataDevice)
		if err != nil {
			return "", fmt.Errorf("failed to get device size: %w", err)
		}
		params.DataBlocks = uint64(size / int64(params.DataBlockSize))
	}

	// IMPORTANT: This may modify params.HashAreaOffset when using superblock mode
	rootDigest, err := verity.Create(&params, dataDevice, hashDevice)
	if err != nil {
		return "", fmt.Errorf("failed to format dm-verity device: %w", err)
	}

	return hex.EncodeToString(rootDigest), nil
}

// FormatLayer appends a dm-verity hash tree to the erofs layer blob at
// layerBlobPath (growing the file in place) and writes the "<blob>.dmverity"
// sidecar holding the resulting root hash and superblock offset. It is a no-op
// if the sidecar already exists. A nil opts uses DefaultDmverityOptions.
func FormatLayer(ctx context.Context, layerBlobPath string, opts *DmverityOptions) error {
	metadataPath := MetadataPath(layerBlobPath)
	if _, err := os.Stat(metadataPath); err == nil {
		log.G(ctx).WithField("path", layerBlobPath).Debug("Layer already formatted with dm-verity, skipping")
		return nil
	}

	if opts == nil {
		opts = DefaultDmverityOptions()
	} else {
		clone := *opts
		opts = &clone
	}

	fileInfo, err := os.Stat(layerBlobPath)
	if err != nil {
		return fmt.Errorf("failed to stat layer blob: %w", err)
	}

	blockSize := int64(opts.DataBlockSize)
	fileSize := fileInfo.Size()

	// dm-verity requires the hash area to start at a block-aligned offset
	dataBlocks := (fileSize + blockSize - 1) / blockSize
	hashOffset := uint64(dataBlocks * blockSize)

	opts.HashOffset = hashOffset
	opts.DataBlocks = uint64(dataBlocks)

	hashTreeSize, err := verity.GetHashTreeSize(&verity.Params{
		HashName:      opts.HashAlgorithm,
		DataBlockSize: opts.DataBlockSize,
		HashBlockSize: opts.HashBlockSize,
		DataBlocks:    opts.DataBlocks,
		HashType:      opts.HashType,
	})
	if err != nil {
		return fmt.Errorf("failed to calculate hash tree size: %w", err)
	}

	// In superblock mode, Format() stores the superblock at hashOffset and the hash tree after it
	superblockSize := uint64(0)
	if !opts.NoSuperblock {
		superblockSize = utils.AlignUp(uint64(verity.SuperblockSize), uint64(opts.HashBlockSize))
	}
	requiredSize := hashOffset + superblockSize + hashTreeSize
	if err := os.Truncate(layerBlobPath, int64(requiredSize)); err != nil {
		return fmt.Errorf("failed to pre-allocate space for hash tree: %w", err)
	}

	// Generate a random UUID for the superblock (required for superblock mode).
	// The library's ReadSuperblock() validates that UUID is not nil/empty.
	if opts.UUID == "" {
		u, err := uuid.NewRandom()
		if err != nil {
			return fmt.Errorf("failed to generate superblock UUID: %w", err)
		}
		opts.UUID = u.String()
	}

	rootHash, err := Format(layerBlobPath, layerBlobPath, opts)
	if err != nil {
		return fmt.Errorf("failed to format dm-verity: %w", err)
	}

	// Save the ORIGINAL hashOffset (where the superblock is located), not the
	// post-Format offset (which points past the superblock). Open() needs the
	// superblock location to read device parameters.
	metadata := DmverityMetadata{
		RootHash:   rootHash,
		HashOffset: hashOffset,
		// Persisted so a no-superblock opener (opts.NoSuperblock == true
		// callers, e.g. plugins/mount/erofs, plugins/mount/block) can
		// reconstruct the exact block size FormatLayer used — without
		// this, a caller that formatted with a non-default DataBlockSize
		// (e.g. 512 for EROFS tar-index mode) would have no way to know
		// that at Open() time, since there is no on-disk superblock to
		// read it back from. Zero (superblock mode, or callers that never
		// set a non-default DataBlockSize) is handled identically to the
		// default by EffectiveBlockSize(), so this is backward compatible
		// with older sidecars that predate this field.
		BlockSize: opts.DataBlockSize,
	}
	metadataBytes, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal dm-verity metadata: %w", err)
	}
	// Write the sidecar atomically (temp file, synced, renamed) so a reader never
	// observes a partially written .dmverity.
	f, err := atomicfile.New(metadataPath, 0644)
	if err != nil {
		return fmt.Errorf("failed to create dm-verity metadata file: %w", err)
	}
	if _, err := f.Write(metadataBytes); err != nil {
		f.Cancel()
		return fmt.Errorf("failed to write dm-verity metadata: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to write dm-verity metadata: %w", err)
	}

	log.G(ctx).WithFields(log.Fields{
		"path":       layerBlobPath,
		"size":       fileSize,
		"blockSize":  opts.DataBlockSize,
		"hashOffset": hashOffset,
		"rootHash":   rootHash,
	}).Debug("Successfully formatted dm-verity layer")

	return nil
}

// noSuperblockParams builds a complete verity.Params for opening a
// no-superblock dm-verity device whose merkle tree begins at hashOffset.
//
// Per veritysetup(8): with --no-superblock the opener must supply the same
// parameters used at format time.  Our converter always formats with
// sha256 / hash-type 1 / no salt / equal data & hash block sizes, so those
// are fixed here.  DataBlocks is derived from hashOffset (= the data extent)
// divided by the block size.  hashOffset must be a positive multiple of the
// block size.
func noSuperblockParams(hashOffset uint64, blockSize uint32) (verity.Params, error) {
	if blockSize == 0 {
		blockSize = 4096
	}
	if !verity.IsBlockSizeValid(blockSize) {
		return verity.Params{}, fmt.Errorf("dmverity: invalid block size %d", blockSize)
	}
	if hashOffset == 0 {
		return verity.Params{}, fmt.Errorf("dmverity: hashOffset required for no-superblock open")
	}
	if hashOffset%uint64(blockSize) != 0 {
		return verity.Params{}, fmt.Errorf("dmverity: hashOffset %d not a multiple of block size %d", hashOffset, blockSize)
	}
	return verity.Params{
		HashName:       "sha256",
		HashType:       1,
		DataBlockSize:  blockSize,
		HashBlockSize:  blockSize,
		DataBlocks:     hashOffset / uint64(blockSize),
		HashAreaOffset: hashOffset,
		NoSuperblock:   true,
	}, nil
}

// Open creates a read-only device-mapper target for transparent integrity
// verification. It supports both superblock and no-superblock modes,
// exactly like Format:
//
//   - Superblock mode (opts == nil or opts.NoSuperblock == false): reads
//     dm-verity parameters from the on-disk superblock at hashOffset. Only
//     rootHash needs to be provided; every other parameter is read from the
//     device. This is what plugins/mount/erofs's eager (non-lazy) EROFS+verity
//     path uses today — its .dmverity sidecar (see FormatLayer) only ever
//     needs to carry the root hash and the superblock's own location.
//   - No-superblock mode (opts != nil and opts.NoSuperblock == true): every
//     dm-verity parameter is supplied out-of-band via opts/hashOffset, since
//     there is no on-disk superblock to read them from. This is what the
//     lazy/chunked EROFS path uses (see internal/erofsutils.VerityWriter,
//     which appends the merkle tree directly with no superblock at all —
//     required so the tree can be produced incrementally while chunking,
//     without knowing the final layout up front). Callers on this path MUST
//     set opts.NoSuperblock; there is no implicit/inferred no-superblock
//     mode based on hashOffset or any other field.
func Open(dataDevice string, name string, hashDevice string, rootHash string, hashOffset uint64, opts *DmverityOptions) (string, error) {
	if rootHash == "" {
		return "", errors.New("rootHash cannot be empty")
	}

	hexHash, err := normalizeRootHash(rootHash)
	if err != nil {
		return "", fmt.Errorf("invalid root hash: %w", err)
	}
	rootDigest, err := utils.ParseRootHash(hexHash)
	if err != nil {
		return "", fmt.Errorf("invalid root hash: %w", err)
	}

	var params verity.Params
	if opts != nil && opts.NoSuperblock {
		blockSize := uint32(4096)
		if opts.DataBlockSize > 0 {
			blockSize = opts.DataBlockSize
		}
		params, err = noSuperblockParams(hashOffset, blockSize)
		if err != nil {
			return "", err
		}
		// Allow an explicit salt/hash-algorithm override for the
		// (uncommon) eager-format no-superblock path, but keep the
		// defaults above otherwise. The lazy/chunked converter never
		// sets these.
		if opts.HashAlgorithm != "" {
			params.HashName = opts.HashAlgorithm
		}
		if opts.Salt != "" {
			salt, saltSize, serr := utils.ApplySalt(opts.Salt, 256)
			if serr != nil {
				return "", fmt.Errorf("invalid salt: %w", serr)
			}
			params.Salt = salt
			params.SaltSize = saltSize
		}
	} else {
		params = verity.DefaultParams()
		params.HashAreaOffset = hashOffset
	}

	loopParams := mount.LoopParams{
		Readonly:  true,
		Autoclear: true,
	}

	// dataDevice/hashDevice is usually a regular file (the shared sparse
	// backing file) that needs a loop device interposed so dm-verity has
	// a block device to sit on top of. When the caller already has a
	// real block device — e.g. a ublk device backed by ublkBackend,
	// which itself serves the same backing file's bytes on demand —
	// loop-wrapping it again would be redundant (a loop device whose
	// backing "file" is itself another block device). Use the block
	// device directly as dm-verity's target instead.
	dataIsBlockDev := isBlockDevice(dataDevice)

	var dataLoop *os.File
	dataLoopDevice := dataDevice
	if !dataIsBlockDev {
		dataLoop, err = mount.SetupLoop(dataDevice, loopParams)
		if err != nil {
			return "", fmt.Errorf("failed to setup loop device for data: %w", err)
		}
		dataLoopDevice = dataLoop.Name()
	}

	var hashLoop *os.File
	var hashLoopDevice string
	switch {
	case hashDevice == dataDevice:
		hashLoopDevice = dataLoopDevice
	case isBlockDevice(hashDevice):
		hashLoopDevice = hashDevice
	default:
		hashLoop, err = mount.SetupLoop(hashDevice, loopParams)
		if err != nil {
			if dataLoop != nil {
				dataLoop.Close()
			}
			return "", fmt.Errorf("failed to setup loop device for hash: %w", err)
		}
		hashLoopDevice = hashLoop.Name()
	}

	devicePath, err := verity.Open(&params, name, dataLoopDevice, hashLoopDevice, rootDigest, "", nil)
	if err != nil {
		if dataLoop != nil {
			dataLoop.Close()
		}
		if hashLoop != nil {
			hashLoop.Close()
		}
		return "", fmt.Errorf("failed to open dm-verity device: %w", err)
	}

	// Close file handles now that dm-verity holds a kernel reference to the loop devices.
	if dataLoop != nil {
		dataLoop.Close()
	}
	if hashLoop != nil {
		hashLoop.Close()
	}

	return devicePath, nil
}

func Close(name string) error {
	if err := verity.Close(name); err != nil {
		return fmt.Errorf("failed to close dm-verity device: %w", err)
	}
	return nil
}

// VerifyDevice ensures an existing dm-verity device matches the expected metadata and is healthy.
func VerifyDevice(name string, rootHash string) error {
	hexHash, err := normalizeRootHash(rootHash)
	if err != nil {
		return fmt.Errorf("invalid root hash: %w", err)
	}
	rootDigest, err := utils.ParseRootHash(hexHash)
	if err != nil {
		return fmt.Errorf("invalid root hash: %w", err)
	}

	// Use library's Check to verify device status and root hash
	if !verity.Check(name, rootDigest) {
		return fmt.Errorf("dm-verity device %q verification failed", name)
	}

	return nil
}
