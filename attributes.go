package libhfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"unicode/utf16"
)

const (
	attributesFileCNID       = uint32(8)
	attrRecordTypeInlineData = uint32(0x10)
	decmpfsHeaderSize        = 16
	decmpfsAttrName          = "com.apple.decmpfs"
)

type attributesKey struct {
	FileID     uint32
	StartBlock uint32
	Name       string
}

func (v *Volume) AttributesBTreeHeader() (BTreeHeaderRecord, error) {
	if v == nil {
		return BTreeHeaderRecord{}, &ParseError{Op: "attributes_btree_header", Offset: 0, Err: ErrCorrupt}
	}
	return v.readForkBTreeHeader(v.header.AttributesFile, "attributes")
}

func parseAttributesKey(raw []byte) (attributesKey, int, error) {
	if len(raw) < 14 {
		return attributesKey{}, 0, &ParseError{Op: "parse_attributes_key", Offset: 0, Err: ErrInvalidBTreeKey}
	}

	keyLen := be16(raw[0:2])
	total := int(keyLen) + 2
	if total > len(raw) || total < 14 {
		return attributesKey{}, 0, &ParseError{Op: "parse_attributes_key", Offset: 0, Err: ErrInvalidBTreeKey}
	}

	body := raw[2:total]
	nameChars := int(be16(body[10:12]))
	need := 12 + nameChars*2
	if need > len(body) {
		return attributesKey{}, 0, &ParseError{Op: "parse_attributes_key", Offset: 0, Err: ErrInvalidBTreeKey}
	}

	nameUTF16 := make([]uint16, nameChars)
	for i := 0; i < nameChars; i++ {
		base := 12 + i*2
		nameUTF16[i] = be16(body[base : base+2])
	}

	return attributesKey{
		FileID:     be32(body[2:6]),
		StartBlock: be32(body[6:10]),
		Name:       string(utf16.Decode(nameUTF16)),
	}, total, nil
}

func readFromExtents(r io.ReaderAt, exts []ExtentDescriptor, blockSize uint32, baseOffset int64, off int64, dst []byte) error {
	if off < 0 {
		return &ParseError{Op: "read_from_extents", Offset: off, Err: ErrInvalidOffset}
	}
	if len(dst) == 0 {
		return nil
	}

	remain := len(dst)
	wrote := 0
	logicalBase := int64(0)
	curOff := off
	bSize := int64(blockSize)

	for _, ext := range exts {
		extBytes := int64(ext.BlockCount) * bSize
		if curOff >= logicalBase+extBytes {
			logicalBase += extBytes
			continue
		}

		inExt := curOff - logicalBase
		if inExt < 0 {
			inExt = 0
		}
		can := extBytes - inExt
		if can > int64(remain-wrote) {
			can = int64(remain - wrote)
		}
		physOff := baseOffset + int64(ext.StartBlock)*bSize + inExt
		chunk := dst[wrote : wrote+int(can)]
		if err := readAtExact(r, physOff, chunk); err != nil {
			return err
		}
		wrote += len(chunk)
		curOff += int64(len(chunk))
		logicalBase += extBytes
		if wrote == remain {
			return nil
		}
	}

	return &ParseError{Op: "read_from_extents", Offset: off, Err: ErrShortRead}
}

// readDecmpfsAttr returns a file's com.apple.decmpfs header and the payload
// after it. found is false when the file has no such attribute. One that is
// there and does not decode is a [*SkipError]: reading it as absent would make
// a compressed file read as empty.
func (v *Volume) readDecmpfsAttr(cnid uint32) (hdr decmpfsHeader, payload []byte, found bool, err error) {
	if !v.hasAttributes() {
		return decmpfsHeader{}, nil, false, nil
	}

	isDecmpfs := func(name string) bool { return name == decmpfsAttrName }
	sk := newWalkSkipper(v, WalkOptions{})
	sk.relevant = keyedRelevance(cnid, isDecmpfs)
	err = v.walkAttributesForFile(context.Background(), cnid, sk, func(ref recordRef, key attributesKey, rec []byte) error {
		if !isDecmpfs(key.Name) {
			return nil
		}
		h, p, derr := parseDecmpfsRecord(rec)
		if derr != nil {
			at := SkipLocation{Tree: AttributesBTree, Node: ref.node, Record: ref.slot, Name: key.Name,
				ParentLow: key.FileID, ParentHigh: key.FileID}
			return sk.skip("", at, SkipDecodeError, derr)
		}
		hdr, payload, found = h, append([]byte(nil), p...), true
		return ErrStopWalk
	})
	if err != nil && !errors.Is(err, ErrStopWalk) {
		return decmpfsHeader{}, nil, false, err
	}
	return hdr, payload, found, nil
}

// parseDecmpfsRecord decodes the attributes record holding com.apple.decmpfs.
// macOS keeps that attribute inline: decmpfs caps it at 3802 bytes
// (MAX_DECMPFS_XATTR_SIZE) so that it fits one inline record.
func parseDecmpfsRecord(rec []byte) (decmpfsHeader, []byte, error) {
	r, err := decodeXAttrRecord(rec)
	if err != nil {
		return decmpfsHeader{}, nil, err
	}
	if r.recType != attrRecordTypeInlineData {
		return decmpfsHeader{}, nil, fmt.Errorf("libhfs: %s held in a record of type %#x, not inline: %w",
			decmpfsAttrName, r.recType, ErrCorrupt)
	}
	h, ok := parseDecmpfsHeader(r.inline)
	if !ok {
		return decmpfsHeader{}, nil, fmt.Errorf("libhfs: %s value of %d bytes is not a decmpfs header: %w",
			decmpfsAttrName, len(r.inline), ErrCorrupt)
	}
	return h, r.inline[decmpfsHeaderSize:], nil
}

// missingDecmpfs is the error for a file flagged UF_COMPRESSED whose data fork
// is empty and which has no com.apple.decmpfs attribute, and nil for any other.
// Its contents were in that attribute or in the resource fork it described, so
// reading it as an empty file would misstate it.
func missingDecmpfs(rec CatalogRecord) error {
	if rec.Perms.OwnerFlags&ufCompressed == 0 || rec.DataFork.LogicalSize != 0 {
		return nil
	}
	return &ParseError{Op: "decmpfs", Offset: int64(rec.CNID), Err: fmt.Errorf(
		"%w: CNID %d is flagged compressed and has no %s attribute", ErrCorrupt, rec.CNID, decmpfsAttrName)}
}

// decompressRecord returns the decompressed contents of a decmpfs file, and
// ErrNotFound for a file that is not compressed.
func (v *Volume) decompressRecord(rec CatalogRecord) ([]byte, error) {
	hdr, payload, ok, err := v.readDecmpfsAttr(rec.CNID)
	if err != nil {
		return nil, err
	}
	if !ok {
		if err := missingDecmpfs(rec); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	if hdr.storedInResourceFork() {
		return v.decodeResourceForkPayload(hdr, rec)
	}
	return v.decodeInlinePayload(hdr, payload)
}

// hydrateCompressedRecord marks a record as compressed and reports the
// decompressed size as the data fork's logical size, which is what a caller
// asking "how big is this file" means.
//
// The guard is that the data fork is empty and a decmpfs attribute exists.
// Testing that *both* forks are empty — as this once did — misses every
// resource-fork-backed compressed file, since those have a populated resource
// fork by definition, leaving them reported as zero-length.
func (v *Volume) hydrateCompressedRecord(rec CatalogRecord) (CatalogRecord, error) {
	if rec.Type != CatalogRecordFile || rec.DataFork.LogicalSize != 0 {
		return rec, nil
	}
	hdr, _, ok, err := v.readDecmpfsAttr(rec.CNID)
	if err != nil {
		return CatalogRecord{}, err
	}
	if !ok {
		if err := missingDecmpfs(rec); err != nil {
			return CatalogRecord{}, err
		}
		return rec, nil
	}
	rec.Compressed = true
	rec.CompressionType = hdr.CompressionType
	rec.DataFork.LogicalSize = hdr.UncompressedSize
	return rec, nil
}
