package libhfs

import (
	"context"
	"fmt"
	"sort"
)

// Attribute B-tree record types. Every record begins with one of these as a
// big-endian uint32.
const (
	attrRecordTypeForkData  = uint32(0x20)
	attrRecordTypeExtension = uint32(0x30)
)

// Offsets within attribute records.
const (
	attrRecordTypeSize   = 4
	attrInlineHeaderSize = 16 // recordType, 2 reserved words, attrSize
	attrInlineSizeOffset = 12
	attrForkDataOffset   = 8 // recordType + reserved, then an HFSPlusForkData
	attrForkDataSize     = 80
	attrExtentsOffset    = 8 // recordType + reserved, then an extent record
	attrExtentsSize      = 64
)

// xattrRecord is one attributes-tree record, decoded.
type xattrRecord struct {
	recType uint32
	size    uint64             // inline and fork-data: the value's length
	inline  []byte             // inline: the value, aliasing the node it was read from
	extents []ExtentDescriptor // fork-data and extension: the extents the record holds
}

// decodeXAttrRecord decodes an attributes-tree record body. TN1150 defines
// three record types; anything else, and a record too short for its type or
// an inline value longer than its record, is damage, not an attribute.
func decodeXAttrRecord(payload []byte) (xattrRecord, error) {
	bad := func(format string, args ...any) (xattrRecord, error) {
		return xattrRecord{}, fmt.Errorf("libhfs: attribute record: "+format+": %w", append(args, ErrCorrupt)...)
	}
	if len(payload) < attrRecordTypeSize {
		return bad("%d bytes hold no record type", len(payload))
	}
	r := xattrRecord{recType: be32(payload[0:attrRecordTypeSize])}
	switch r.recType {
	case attrRecordTypeInlineData:
		if len(payload) < attrInlineHeaderSize {
			return bad("inline record of %d bytes is shorter than its %d-byte header", len(payload), attrInlineHeaderSize)
		}
		size := uint64(be32(payload[attrInlineSizeOffset:attrInlineHeaderSize]))
		if held := uint64(len(payload) - attrInlineHeaderSize); size > held {
			return bad("inline value declares %d bytes and its record holds %d", size, held)
		}
		r.size = size
		r.inline = payload[attrInlineHeaderSize : attrInlineHeaderSize+int(size)]
	case attrRecordTypeForkData:
		if len(payload) < attrForkDataOffset+attrForkDataSize {
			return bad("fork-data record of %d bytes is shorter than %d", len(payload), attrForkDataOffset+attrForkDataSize)
		}
		fd := parseForkData(payload[attrForkDataOffset : attrForkDataOffset+attrForkDataSize])
		r.size = fd.LogicalSize
		r.extents = compactExtents(fd.Extents[:])
	case attrRecordTypeExtension:
		if len(payload) < attrExtentsOffset+attrExtentsSize {
			return bad("extension record of %d bytes is shorter than %d", len(payload), attrExtentsOffset+attrExtentsSize)
		}
		more, err := parseExtentsRecord(payload[attrExtentsOffset : attrExtentsOffset+attrExtentsSize])
		if err != nil {
			return xattrRecord{}, err
		}
		r.extents = compactExtents(more)
	default:
		return bad("unknown record type %#x", r.recType)
	}
	return r, nil
}

// xattrID names one attribute.
type xattrID struct {
	cnid uint32
	name string
}

// xattrGatherer assembles attributes from their records, which arrive in key
// order: an inline record is a whole attribute, and a fork-data record starts
// one whose extension records follow it. A fork-backed attribute is handed on
// when the record after its last extension arrives, or at flush.
type xattrGatherer struct {
	sk      *skipper
	emit    func(a XAttr, inline []byte) error
	pending *XAttr
	// lost holds the attributes a record of which has been reported, so that
	// their later records are not reported again.
	lost map[xattrID]bool
}

func newXAttrGatherer(sk *skipper, emit func(XAttr, []byte) error) *xattrGatherer {
	return &xattrGatherer{sk: sk, emit: emit, lost: make(map[xattrID]bool)}
}

func (g *xattrGatherer) flush() error {
	if g.pending == nil {
		return nil
	}
	a := *g.pending
	g.pending = nil
	return g.emit(a, nil)
}

func (g *xattrGatherer) pendingIs(id xattrID) bool {
	return g.pending != nil && g.pending.CNID == id.cnid && g.pending.Name == id.name
}

// record handles one record. One that does not decode loses its attribute,
// and an extension record no fork-data record started is one whose attribute
// was lost before it; each is reported once per attribute.
func (g *xattrGatherer) record(ref recordRef, k attributesKey, payload []byte) error {
	id := xattrID{k.FileID, k.Name}
	r, err := decodeXAttrRecord(payload)
	if err == nil && r.recType == attrRecordTypeExtension && !g.pendingIs(id) {
		if g.lost[id] {
			return nil
		}
		err = fmt.Errorf("libhfs: attribute %q of CNID %d: extension record with no fork-data record before it: %w",
			k.Name, k.FileID, ErrCorrupt)
	}
	if err != nil {
		if g.pendingIs(id) {
			g.pending = nil // its extents are incomplete
		}
		g.lost[id] = true
		at := SkipLocation{Tree: AttributesBTree, Node: ref.node, Record: ref.slot, Name: k.Name, ParentLow: k.FileID, ParentHigh: k.FileID}
		return g.sk.skip("", at, SkipDecodeError, err)
	}

	switch r.recType {
	case attrRecordTypeInlineData:
		if err := g.flush(); err != nil {
			return err
		}
		return g.emit(XAttr{CNID: k.FileID, Name: k.Name, Size: r.size, Storage: XAttrInline}, r.inline)
	case attrRecordTypeForkData:
		if err := g.flush(); err != nil {
			return err
		}
		g.pending = &XAttr{CNID: k.FileID, Name: k.Name, Size: r.size, Storage: XAttrFork, Extents: r.extents}
	case attrRecordTypeExtension:
		g.pending.Extents = append(g.pending.Extents, r.extents...)
	}
	return nil
}

// fileXAttrs hands emit the attributes of one file, or of only the one named
// only when it is not "". It is strict: a fault that can have cost one of
// those attributes is returned, and one that cannot is recorded on the Volume.
func (v *Volume) fileXAttrs(cnid uint32, only string, emit func(XAttr, []byte) error) error {
	sk := newWalkSkipper(v, WalkOptions{})
	sk.relevant = keyedRelevance(cnid, func(name string) bool { return only == "" || name == only })
	g := newXAttrGatherer(sk, emit)
	err := v.walkAttributesForFile(context.Background(), cnid, sk, func(ref recordRef, k attributesKey, payload []byte) error {
		if only != "" && k.Name != only {
			return nil
		}
		return g.record(ref, k, payload)
	})
	if err != nil {
		return err
	}
	return g.flush()
}

// findXAttr returns one named attribute and, for an inline one, a copy of its
// value. found is false when the file has no attribute of that name.
func (v *Volume) findXAttr(op string, cnid uint32, name string) (attr XAttr, inline []byte, found bool, err error) {
	if v == nil {
		return XAttr{}, nil, false, &ParseError{Op: op, Offset: int64(cnid), Err: ErrCorrupt}
	}
	if !v.hasAttributes() {
		return XAttr{}, nil, false, nil
	}
	err = v.fileXAttrs(cnid, name, func(a XAttr, value []byte) error {
		// A name recorded twice resolves to its last record, as it always has.
		attr, found = a, true
		inline = nil
		if a.Storage == XAttrInline {
			if err := v.checkAlloc(op, int64(len(value))); err != nil {
				return err
			}
			inline = append([]byte(nil), value...)
		}
		return nil
	})
	if err != nil {
		return XAttr{}, nil, false, err
	}
	return attr, inline, found, nil
}

// XAttrStorage says where an extended attribute's value lives.
type XAttrStorage uint8

const (
	// XAttrInline means the value is held in the attributes B-tree record
	// itself. Small attributes — the common case — are stored this way.
	XAttrInline XAttrStorage = iota

	// XAttrFork means the value is held in allocation blocks described by
	// Extents, exactly like file data.
	XAttrFork
)

func (s XAttrStorage) String() string {
	if s == XAttrFork {
		return "fork"
	}
	return "inline"
}

// XAttr describes one extended attribute without reading its value.
type XAttr struct {
	// CNID identifies the catalog node the attribute belongs to.
	CNID uint32

	// Name is the attribute name, such as "com.apple.quarantine".
	Name string

	// Size is the value's length in bytes.
	Size uint64

	// Storage says whether the value is inline or fork-backed.
	Storage XAttrStorage

	// Extents lists the on-disk fragments holding the value, for fork-backed
	// attributes. It is nil for inline attributes, whose bytes are in the
	// B-tree rather than in allocation blocks.
	Extents []ExtentDescriptor
}

// hasAttributes reports whether this volume has an attributes B-tree at all.
// Classic HFS never does, and an HFS+ volume that has never had an extended
// attribute written to it may have an empty one.
func (v *Volume) hasAttributes() bool {
	return v != nil && v.kind != KindHFS && v.header.AttributesFile.TotalBlocks > 0
}

// ListXAttrs returns every extended attribute on a catalog node, in B-tree key
// order.
//
// Volumes with no attributes file, and nodes with no attributes, return an
// empty slice rather than an error — having none is not a failure.
//
// System attributes such as "com.apple.decmpfs" and "com.apple.ResourceFork"
// are returned like any other. Filtering them is a policy decision that belongs
// to the caller, not the parser.
//
// A record of the node's that cannot be read or decoded is returned as a
// [*SkipError] rather than left out of the list.
func (v *Volume) ListXAttrs(cnid uint32) ([]XAttr, error) {
	// hasAttributes answers false for a nil volume, which would report the
	// node as having no attributes. That is a different claim from "there is
	// no volume here", and an examiner reading a report cannot tell them
	// apart after the fact.
	if v == nil {
		return nil, &ParseError{Op: "list_xattrs", Offset: int64(cnid), Err: ErrCorrupt}
	}
	if !v.hasAttributes() {
		return nil, nil
	}

	// A name recorded twice resolves to its last record, listed where it
	// first appeared.
	byName := make(map[string]XAttr)
	order := make([]string, 0, 8)
	err := v.fileXAttrs(cnid, "", func(a XAttr, _ []byte) error {
		if _, seen := byName[a.Name]; !seen {
			order = append(order, a.Name)
		}
		byName[a.Name] = a
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]XAttr, 0, len(order))
	for _, name := range order {
		out = append(out, byName[name])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ListXAttrsByPath is ListXAttrs addressed by path.
func (v *Volume) ListXAttrsByPath(path string) ([]XAttr, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return nil, err
	}
	return v.ListXAttrs(rec.CNID)
}

// GetXAttr returns the metadata for one named attribute without reading its
// value. It reports ErrNotFound when the node has no such attribute, and a
// [*SkipError] when a record that could have been it could not be read.
func (v *Volume) GetXAttr(cnid uint32, name string) (XAttr, error) {
	attr, _, found, err := v.findXAttr("get_xattr", cnid, name)
	if err != nil {
		return XAttr{}, err
	}
	if !found {
		return XAttr{}, ErrNotFound
	}
	return attr, nil
}

// ReadXAttr returns the value of one named attribute.
//
// The buffer is sized from the attribute's recorded length, so an implausible
// size yields [ErrSizeLimit] rather than an allocation attempt — see
// [Volume.SetMaxAlloc]. Use [Volume.OpenXAttr] to stream a large value.
func (v *Volume) ReadXAttr(cnid uint32, name string) ([]byte, error) {
	const op = "read_xattr"
	attr, inline, found, err := v.findXAttr(op, cnid, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	if attr.Storage == XAttrInline {
		return inline, nil
	}
	f, err := v.forkXAttrFile(op, cnid, attr)
	if err != nil {
		return nil, err
	}
	return f.ReadAll()
}

// ReadXAttrByPath is ReadXAttr addressed by path.
func (v *Volume) ReadXAttrByPath(path, name string) ([]byte, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return nil, err
	}
	return v.ReadXAttr(rec.CNID, name)
}

// OpenXAttr returns a reader over a fork-backed attribute's value, for values
// too large to buffer.
//
// Inline attributes are served from memory, so the returned File reads the
// value already held in the B-tree record.
func (v *Volume) OpenXAttr(cnid uint32, name string) (*File, error) {
	const op = "open_xattr"
	attr, inline, found, err := v.findXAttr(op, cnid, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	if attr.Storage == XAttrInline {
		return &File{vol: v, inline: inline, size: int64(len(inline))}, nil
	}
	return v.forkXAttrFile(op, cnid, attr)
}

// forkXAttrFile is a reader over a fork-backed attribute's value.
func (v *Volume) forkXAttrFile(op string, cnid uint32, attr XAttr) (*File, error) {
	if len(attr.Extents) == 0 {
		return nil, &ParseError{Op: op, Offset: int64(cnid), Err: ErrMissingExtent}
	}
	return &File{
		vol:     v,
		extents: attr.Extents,
		size:    int64(attr.Size),
	}, nil
}

// WalkXAttrs visits every extended attribute on the volume, in B-tree key
// order. Returning a non-nil error from cb stops the walk. It is
// [Volume.WalkXAttrsWithOptions] with zero options: on a damaged attributes
// tree it stops at the first thing it cannot read and returns a [*SkipError].
//
// This is the bulk-collection path: quarantine flags, provenance records and
// security ACLs across a whole image, without a lookup per file.
func (v *Volume) WalkXAttrs(cb func(XAttr) error) error {
	return v.WalkXAttrsWithOptions(context.Background(), WalkOptions{}, cb)
}

// WalkXAttrsWithOptions is [Volume.WalkXAttrs] with the guarantees of opts, as
// [WalkOptions] describes them, for the attributes B-tree. Skips report
// [AttributesBTree] locations, with the owning file's CNID as ParentLow and
// ParentHigh and the attribute's name when its key parsed.
//
// An attribute is lost whole when any of its records cannot be decoded,
// including an extension record whose fork-data record was lost before it;
// it is reported once. When a strict walk stops, every attribute before the
// faulting record has been delivered, except a fork-backed one whose extension
// records were still being gathered.
func (v *Volume) WalkXAttrsWithOptions(ctx context.Context, opts WalkOptions, cb func(XAttr) error) error {
	if v == nil {
		return &ParseError{Op: "walk_xattrs", Offset: 0, Err: ErrCorrupt}
	}
	if cb == nil || !v.hasAttributes() {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sk := newWalkSkipper(v, opts)
	src, err := v.attributesLeaves(ctx, sk)
	if err != nil {
		return err
	}
	g := newXAttrGatherer(sk, func(a XAttr, _ []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return cb(a)
	})
	err = src.run(func(n uint32, recs []leafRecord[attributesKey]) error {
		for _, r := range recs {
			if err := g.record(recordRef{node: n, slot: r.slot}, r.key, r.payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		// A stop leaves any pending fork-data attribute unflushed on purpose:
		// the caller asked to stop at the record before it, not to be handed
		// one more.
		return endWalk(err)
	}
	return endWalk(g.flush())
}
