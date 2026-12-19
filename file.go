package libhfs

import (
	"errors"
	"io"
)

type File struct {
	vol      *Volume
	rec      CatalogRecord
	extents  []ExtentDescriptor
	inline   []byte
	size     int64
	off      int64
	resource bool
}

// CNID, Name and Size describe the open fork, and answer for a nil *File with
// the zero value rather than panicking.
//
// The Open*By* methods return a nil *File alongside their error, so these are
// what a caller who did not check that error reaches first. A zero CNID cannot
// be confused with a real one: catalog node IDs start at 1 and the first file
// on any volume is 16.
func (f *File) CNID() uint32 {
	if f == nil {
		return 0
	}
	return f.rec.CNID
}

func (f *File) Name() string {
	if f == nil {
		return ""
	}
	return f.rec.Name
}

func (f *File) Size() int64 {
	if f == nil {
		return 0
	}
	return f.size
}

func (f *File) Read(p []byte) (int, error) {
	if f == nil {
		return 0, &ParseError{Op: "file_read", Offset: 0, Err: ErrCorrupt}
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := f.ReadAt(p, f.off)
	f.off += int64(n)
	return n, err
}

// ReadAt reads the fork at off. It returns io.EOF at the fork's logical end,
// and [ErrMissingExtent] where the fork's extents end before that: the bytes
// past them are the file's, and the volume no longer says where they are.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if f == nil {
		return 0, &ParseError{Op: "file_read_at", Offset: off, Err: ErrCorrupt}
	}
	if off < 0 {
		return 0, &ParseError{Op: "file_read_at", Offset: off, Err: ErrInvalidOffset}
	}
	if len(p) == 0 {
		return 0, nil
	}
	if f.inline != nil {
		if off >= int64(len(f.inline)) {
			return 0, io.EOF
		}
		n := copy(p, f.inline[off:])
		if off+int64(n) >= int64(len(f.inline)) {
			return n, io.EOF
		}
		return n, nil
	}
	if off >= f.size {
		return 0, io.EOF
	}

	want := len(p)
	remainFile := f.size - off
	if int64(want) > remainFile {
		want = int(remainFile)
	}

	blockSize := int64(f.vol.header.BlockSize)
	wrote := 0
	logicalBase := int64(0)
	curOff := off

	for _, ext := range f.extents {
		extBytes := int64(ext.BlockCount) * blockSize
		if curOff >= logicalBase+extBytes {
			logicalBase += extBytes
			continue
		}

		inExt := curOff - logicalBase
		if inExt < 0 {
			inExt = 0
		}
		can := extBytes - inExt
		need := int64(want - wrote)
		if need <= 0 {
			break
		}
		if can > need {
			can = need
		}

		physOff := f.vol.diskOffset(int64(ext.StartBlock)*blockSize + inExt)
		chunk := p[wrote : wrote+int(can)]
		if err := readAtExact(f.vol.reader, physOff, chunk); err != nil {
			return wrote, err
		}

		wrote += len(chunk)
		curOff += int64(len(chunk))
		logicalBase += extBytes
		if wrote >= want {
			break
		}
	}

	if wrote < want {
		// The extents end before the fork's logical size does. That is not the
		// end of the file, and reporting io.EOF would pass the bytes the
		// extents hold off as all of it.
		return wrote, &ParseError{Op: "file_read_at", Offset: off + int64(wrote), Err: ErrMissingExtent}
	}
	if int64(off)+int64(wrote) >= f.size {
		return wrote, io.EOF
	}
	return wrote, nil
}

// ReadAll reads the whole fork into memory.
//
// The buffer is sized from the fork's recorded logical size, so a volume
// declaring an implausible size is rejected with [ErrSizeLimit] rather than
// being allowed to exhaust memory. Use [File.ReadAt] with a caller-supplied
// buffer to stream a fork that is legitimately larger than the cap.
func (f *File) ReadAll() ([]byte, error) {
	if f == nil {
		return nil, &ParseError{Op: "file_read_all", Offset: 0, Err: ErrCorrupt}
	}
	if f.size == 0 {
		return []byte{}, nil
	}
	if f.size < 0 {
		return nil, &ParseError{Op: "file_read_all", Offset: f.size, Err: ErrCorrupt}
	}
	if err := f.vol.checkAlloc("file_read_all", f.size); err != nil {
		return nil, err
	}
	buf := make([]byte, f.size)
	n, err := f.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if int64(n) != f.size {
		return nil, &ParseError{Op: "file_read_all", Offset: int64(n), Err: ErrShortRead}
	}
	return buf, nil
}

func (v *Volume) OpenFileByCNID(cnid uint32) (*File, error) {
	rec, err := v.OpenCNID(cnid)
	if err != nil {
		return nil, err
	}
	return v.openFileFromRecord(rec, false)
}

func (v *Volume) OpenResourceForkByCNID(cnid uint32) (*File, error) {
	rec, err := v.OpenCNID(cnid)
	if err != nil {
		return nil, err
	}
	return v.openFileFromRecord(rec, true)
}

func (v *Volume) OpenFileByPath(path string) (*File, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return nil, err
	}
	return v.openFileFromRecord(rec, false)
}

func (v *Volume) OpenResourceForkByPath(path string) (*File, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return nil, err
	}
	return v.openFileFromRecord(rec, true)
}

// openFileFromRecord returns a reader over a record's data or resource fork.
//
// Opening the data fork of a compressed file yields its decompressed contents.
// Opening the resource fork never decompresses, so the raw fork — which is
// where a compressed file's payload physically lives — is always reachable,
// including when the codec is unsupported.
func (v *Volume) openFileFromRecord(rec CatalogRecord, resource bool) (*File, error) {
	if rec.Type != CatalogRecordFile {
		return nil, ErrNotFile
	}

	if !resource {
		data, err := v.decompressRecord(rec)
		switch {
		case err == nil:
			return &File{vol: v, rec: rec, inline: data, size: int64(len(data))}, nil
		case errors.Is(err, ErrNotFound):
			// Not a compressed file; fall through to the ordinary fork path.
		default:
			return nil, err
		}
	}

	return v.openForkReader(rec, resource)
}

// openForkReader returns a reader over a fork's raw on-disk contents, with no
// decompression.
func (v *Volume) openForkReader(rec CatalogRecord, resource bool) (*File, error) {
	var exts []ExtentDescriptor
	var err error
	var size uint64

	if resource {
		exts, err = v.ResolveResourceForkExtents(rec.CNID)
		size = rec.RsrcFork.LogicalSize
	} else {
		exts, err = v.ResolveDataForkExtents(rec.CNID)
		size = rec.DataFork.LogicalSize
	}
	if err != nil {
		return nil, err
	}

	// A logical size above 2^63 would turn negative on conversion. Downstream
	// code happens to treat a negative size as end-of-file, but relying on that
	// is fragile; reject it here where the cause is visible.
	if size > uint64(1)<<62 {
		return nil, &ParseError{Op: "open_fork", Offset: int64(rec.CNID), Err: ErrCorrupt}
	}
	return &File{vol: v, rec: rec, extents: exts, size: int64(size), resource: resource}, nil
}
