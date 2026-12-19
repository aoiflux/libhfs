package libhfs

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
)

// decmpfs compression types. The value is stored little-endian in the
// com.apple.decmpfs attribute header.
//
// Odd types keep the payload in the attribute itself; even types keep it in the
// resource fork. Types 2, 5 and 6 are reserved or undocumented and are reported
// as unsupported rather than guessed at.
const (
	CompressionNoneInline  = uint32(1)  // stored uncompressed in the attribute
	CompressionZlibInline  = uint32(3)  // zlib, in the attribute
	CompressionZlibFork    = uint32(4)  // zlib, in the resource fork
	CompressionLZVNInline  = uint32(7)  // LZVN, in the attribute
	CompressionLZVNFork    = uint32(8)  // LZVN, in the resource fork
	CompressionRawInline   = uint32(9)  // stored raw in the attribute
	CompressionRawFork     = uint32(10) // stored raw in the resource fork
	CompressionLZFSEInline = uint32(11) // LZFSE, in the attribute
	CompressionLZFSEFork   = uint32(12) // LZFSE, in the resource fork
	CompressionLZBitmapIn  = uint32(13) // LZBITMAP, in the attribute
	CompressionLZBitmapFrk = uint32(14) // LZBITMAP, in the resource fork
)

// decmpfsChunkSize is the uncompressed size of every chunk but the last.
const decmpfsChunkSize = 64 << 10

// decmpfsMagic is 'fpmc' as it appears at the start of the attribute.
var decmpfsMagic = [4]byte{'f', 'p', 'm', 'c'}

// ErrUnsupportedCompression reports a decmpfs compression type this build
// cannot decode.
//
// The file's data is not lost: [Volume.OpenResourceForkByCNID] still returns
// the raw resource fork, so an artifact can be preserved even when it cannot be
// decompressed. [CatalogRecord.CompressionType] says which codec was needed.
var ErrUnsupportedCompression = errors.New("libhfs: unsupported decmpfs compression type")

// Decompressor decodes one decmpfs chunk.
//
// Implementations must write the decompressed bytes to dst and return how many
// were written. dst is sized to the chunk's uncompressed length, which the file
// records, so any count but len(dst) is an error: fewer would make a shorter
// file than the volume holds, and more cannot have been written to dst. An
// implementation whose output would not fit should return an error rather than
// reallocating.
type Decompressor interface {
	Decompress(dst, src []byte) (int, error)
}

// DecompressorFunc adapts a function to the Decompressor interface.
type DecompressorFunc func(dst, src []byte) (int, error)

func (f DecompressorFunc) Decompress(dst, src []byte) (int, error) { return f(dst, src) }

// codecRegistry maps decmpfs compression types to decoders.
//
// It is a value type with its own lock so a Volume can hold one, rather than
// every volume in the process sharing a single package-level map.
type codecRegistry struct {
	mu     sync.RWMutex
	codecs map[uint32]Decompressor
}

func (r *codecRegistry) set(compressionType uint32, d Decompressor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d == nil {
		delete(r.codecs, compressionType)
		return
	}
	if r.codecs == nil {
		r.codecs = make(map[uint32]Decompressor)
	}
	r.codecs[compressionType] = d
}

func (r *codecRegistry) get(compressionType uint32) (Decompressor, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.codecs[compressionType]
	return d, ok
}

// globalCodecs backs [RegisterDecompressor], which registers process-wide.
//
// Process-wide registration is the convenient form and stays supported, but it
// is shared mutable state: two consumers in one binary can overwrite each
// other's codecs. [Volume.RegisterDecompressor] scopes a codec to one volume
// and takes precedence, so a caller who needs isolation has it.
var globalCodecs codecRegistry

// RegisterDecompressor installs a codec for a decmpfs compression type,
// replacing any existing registration.
//
// zlib and the uncompressed types are built in. LZVN, LZFSE and LZBITMAP are
// not in the Go standard library, so they are left to the caller to supply —
// this keeps the package dependency-free while letting a consumer that needs
// those codecs opt in:
//
//	libhfs.RegisterDecompressor(libhfs.CompressionLZFSEFork,
//		libhfs.DecompressorFunc(func(dst, src []byte) (int, error) { ... }))
//
// Safe for concurrent use, but intended to be called during initialisation.
func RegisterDecompressor(compressionType uint32, d Decompressor) {
	globalCodecs.set(compressionType, d)
}

// RegisterDecompressor installs a codec for this volume only, taking precedence
// over any registered process-wide by [RegisterDecompressor].
//
// Prefer this when a process reads several volumes, or when a library should
// not impose its codec choices on the rest of the binary. Passing nil removes
// the volume-scoped codec, falling back to the process-wide one.
//
// Safe for concurrent use.
func (v *Volume) RegisterDecompressor(compressionType uint32, d Decompressor) {
	if v == nil {
		return
	}
	v.codecs.set(compressionType, d)
}

// lookupDecompressor finds a codec for a compression type, preferring one
// registered on the volume over one registered process-wide.
func (v *Volume) lookupDecompressor(compressionType uint32) (Decompressor, bool) {
	if v != nil {
		if d, ok := v.codecs.get(compressionType); ok {
			return d, true
		}
	}
	return globalCodecs.get(compressionType)
}

// decmpfsHeader is the 16-byte header at the start of the attribute.
type decmpfsHeader struct {
	CompressionType  uint32
	UncompressedSize uint64
}

// storedInResourceFork reports whether the payload lives in the resource fork
// rather than in the attribute. Even compression types use the fork.
func (h decmpfsHeader) storedInResourceFork() bool { return h.CompressionType%2 == 0 }

func parseDecmpfsHeader(attr []byte) (decmpfsHeader, bool) {
	if len(attr) < decmpfsHeaderSize {
		return decmpfsHeader{}, false
	}
	if !bytes.Equal(attr[decmpfsMagicOffset:decmpfsMagicOffset+decmpfsMagicSize], decmpfsMagic[:]) {
		return decmpfsHeader{}, false
	}
	return decmpfsHeader{
		CompressionType:  binary.LittleEndian.Uint32(attr[decmpfsTypeOffset:decmpfsUncompressedSizeOffset]),
		UncompressedSize: binary.LittleEndian.Uint64(attr[decmpfsUncompressedSizeOffset:decmpfsHeaderSize]),
	}, true
}

// decmpfsStoredChunk leads a zlib-type chunk that is stored, not deflated.
// It is not part of the zlib format: Apple uses it so incompressible data can
// be stored without expansion, and a decoder that hands such a chunk to zlib
// gets an error rather than the data.
const decmpfsStoredChunk = 0x0F

// inflateZlib decompresses a zlib stream, or returns the bytes unchanged when
// the stream is stored rather than deflated. Output longer than maxOut is an
// error: it is more than the file holds, and cutting it down would return a
// file the volume does not.
func inflateZlib(src []byte, maxOut int) ([]byte, error) {
	if len(src) == 0 {
		return nil, &ParseError{Op: "decmpfs_zlib", Offset: 0, Err: ErrCorrupt}
	}
	if src[0] == decmpfsStoredChunk {
		out := src[1:]
		if len(out) > maxOut {
			return nil, &ParseError{Op: "decmpfs_zlib", Offset: int64(len(out)), Err: ErrCorrupt}
		}
		return append([]byte(nil), out...), nil
	}

	zr, err := zlib.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, &ParseError{Op: "decmpfs_zlib", Offset: 0, Err: fmt.Errorf("%w: %w", ErrCorrupt, err)}
	}
	defer zr.Close()

	// One byte past the bound: a stream that reaches it expands past what the
	// file holds, and one that ends before it is read to its end, which is
	// where the reader checks the stream's Adler-32. The bound also keeps a
	// stream claiming to expand enormously from exhausting memory.
	out, err := io.ReadAll(io.LimitReader(zr, int64(maxOut)+1))
	if err != nil {
		return nil, &ParseError{Op: "decmpfs_zlib", Offset: int64(len(out)), Err: fmt.Errorf("%w: %w", ErrCorrupt, err)}
	}
	if len(out) > maxOut {
		return nil, &ParseError{Op: "decmpfs_zlib", Offset: int64(maxOut), Err: ErrCorrupt}
	}
	return out, nil
}

// runCodec decodes one payload of want bytes with a registered codec, whose
// count is checked rather than trusted.
func runCodec(d Decompressor, op string, src []byte, want int) ([]byte, error) {
	dst := make([]byte, want)
	n, err := d.Decompress(dst, src)
	if err != nil {
		return nil, &ParseError{Op: op, Offset: 0, Err: fmt.Errorf("%w: %w", ErrCorrupt, err)}
	}
	if n != want {
		return nil, &ParseError{Op: op, Offset: int64(n),
			Err: fmt.Errorf("%w: codec returned %d bytes, want %d", ErrCorrupt, n, want)}
	}
	return dst, nil
}

// decodeInlinePayload decompresses a payload held in the attribute itself.
func (v *Volume) decodeInlinePayload(h decmpfsHeader, raw []byte) ([]byte, error) {
	if err := v.checkAlloc("decmpfs_inline", int64(h.UncompressedSize)); err != nil {
		return nil, err
	}
	size := int(h.UncompressedSize)

	switch h.CompressionType {
	case CompressionNoneInline, CompressionRawInline:
		if len(raw) < size {
			return nil, &ParseError{Op: "decmpfs_inline", Offset: 0, Err: ErrCorrupt}
		}
		return append([]byte(nil), raw[:size]...), nil

	case CompressionZlibInline:
		out, err := inflateZlib(raw, size)
		if err != nil {
			return nil, err
		}
		if len(out) != size {
			return nil, &ParseError{Op: "decmpfs_inline", Offset: int64(len(out)), Err: ErrCorrupt}
		}
		return out, nil
	}

	if d, ok := v.lookupDecompressor(h.CompressionType); ok {
		return runCodec(d, "decmpfs_inline", raw, size)
	}
	return nil, unsupportedCompression(h.CompressionType)
}

func unsupportedCompression(t uint32) error {
	return &ParseError{Op: "decmpfs", Offset: int64(t), Err: ErrUnsupportedCompression}
}

// decodeResourceForkPayload decompresses a payload held in the resource fork.
//
// The layout is a chunk table followed by the chunks. At the start of the fork
// sits a 256-byte resource-fork header whose first word gives the offset of the
// resource data; at that offset is a big-endian total length, then a
// little-endian chunk count, then one (offset, length) pair per chunk. Chunk
// offsets are relative to the start of the chunk-count field.
//
// Every chunk decompresses to 64 KiB except the last, which holds the
// remainder, and a chunk that decodes to any other length is an error.
func (v *Volume) decodeResourceForkPayload(h decmpfsHeader, rec CatalogRecord) ([]byte, error) {
	if err := v.checkAlloc("decmpfs_fork", int64(h.UncompressedSize)); err != nil {
		return nil, err
	}

	var chunkCodec func(src []byte, maxOut int) ([]byte, error)
	switch h.CompressionType {
	case CompressionZlibFork:
		chunkCodec = inflateZlib
	case CompressionRawFork:
		// The chunk is the data; decodeDecmpfsResourceFork checks its length.
		chunkCodec = func(src []byte, _ int) ([]byte, error) {
			return append([]byte(nil), src...), nil
		}
	default:
		d, ok := v.lookupDecompressor(h.CompressionType)
		if !ok {
			return nil, unsupportedCompression(h.CompressionType)
		}
		chunkCodec = func(src []byte, want int) ([]byte, error) {
			return runCodec(d, "decmpfs_fork_chunk", src, want)
		}
	}

	fork, err := v.openForkReader(rec, true)
	if err != nil {
		return nil, err
	}
	if fork.Size() == 0 {
		return nil, &ParseError{Op: "decmpfs_fork", Offset: 0, Err: ErrMissingExtent}
	}

	raw, err := readAllBounded(fork, v)
	if err != nil {
		return nil, err
	}
	return decodeDecmpfsResourceFork(raw, h.UncompressedSize, chunkCodec)
}

// decodeDecmpfsResourceFork parses the chunk table and decompresses each chunk.
// Split out from the volume so it can be tested directly against a fork image.
func decodeDecmpfsResourceFork(raw []byte, uncompressedSize uint64, codec func([]byte, int) ([]byte, error)) ([]byte, error) {
	if len(raw) < resourceHeaderSize+chunkTableLengthSize+chunkCountSize {
		return nil, &ParseError{Op: "decmpfs_fork", Offset: int64(len(raw)), Err: ErrCorrupt}
	}

	// The resource-fork header's first word is the offset of the resource data.
	// One that is zero or outside the fork is damage. Reading the conventional
	// 0x100 instead would decode whatever happens to be there as the file.
	dataOffset := int64(be32(raw[resourceDataOffsetField : resourceDataOffsetField+resourceDataOffsetSize]))
	if dataOffset == 0 || dataOffset+chunkTableLengthSize+chunkCountSize > int64(len(raw)) {
		return nil, &ParseError{Op: "decmpfs_fork", Offset: dataOffset, Err: ErrCorrupt}
	}

	// A big-endian length precedes the chunk table; the table itself, and every
	// offset in it, are relative to the start of the chunk count.
	tableBase := dataOffset + chunkTableLengthSize
	numChunks := int64(binary.LittleEndian.Uint32(raw[tableBase : tableBase+chunkCountSize]))

	wantChunks := int64((uncompressedSize + decmpfsChunkSize - 1) / decmpfsChunkSize)
	if numChunks <= 0 || numChunks != wantChunks {
		return nil, &ParseError{Op: "decmpfs_fork_chunks", Offset: numChunks, Err: ErrCorrupt}
	}
	if tableBase+chunkCountSize+numChunks*chunkEntrySize > int64(len(raw)) {
		return nil, &ParseError{Op: "decmpfs_fork_table", Offset: numChunks, Err: ErrCorrupt}
	}

	out := make([]byte, 0, uncompressedSize)
	for i := int64(0); i < numChunks; i++ {
		entry := tableBase + chunkCountSize + i*chunkEntrySize
		chunkOff := tableBase + int64(binary.LittleEndian.Uint32(raw[entry:entry+chunkEntryFieldSize]))
		chunkLen := int64(binary.LittleEndian.Uint32(raw[entry+chunkEntryFieldSize : entry+chunkEntrySize]))

		if chunkOff < 0 || chunkLen < 0 || chunkOff+chunkLen > int64(len(raw)) {
			return nil, &ParseError{Op: "decmpfs_fork_chunk", Offset: chunkOff, Err: ErrCorrupt}
		}

		want := decmpfsChunkSize
		if remaining := int(uncompressedSize) - len(out); remaining < want {
			want = remaining
		}
		if want <= 0 {
			break
		}

		chunk, err := codec(raw[chunkOff:chunkOff+chunkLen], want)
		if err != nil {
			return nil, &ParseError{Op: "decmpfs_fork_chunk", Offset: chunkOff, Err: fmt.Errorf("%w: chunk %d: %w", ErrCorrupt, i, err)}
		}
		if len(chunk) != want {
			return nil, &ParseError{Op: "decmpfs_fork_chunk", Offset: chunkOff,
				Err: fmt.Errorf("%w: chunk %d decoded to %d bytes, want %d", ErrCorrupt, i, len(chunk), want)}
		}
		out = append(out, chunk...)
	}

	if uint64(len(out)) != uncompressedSize {
		return nil, &ParseError{Op: "decmpfs_fork_size", Offset: int64(len(out)), Err: ErrCorrupt}
	}
	return out, nil
}

// readAllBounded reads a whole fork, honouring the volume's allocation cap.
func readAllBounded(f *File, v *Volume) ([]byte, error) {
	if err := v.checkAlloc("decmpfs_resource", f.Size()); err != nil {
		return nil, err
	}
	return f.ReadAll()
}
