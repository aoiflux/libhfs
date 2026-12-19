package libhfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// RecoverySource says where a recovered record was found. The sources differ in
// reliability, so this is part of the finding, not an implementation detail.
type RecoverySource uint8

const (
	// RecoveredFromNodeSlack means the record was found in the free space of a
	// live B-tree node — the region a record is deleted into, which HFS+ does
	// not zero.
	RecoveredFromNodeSlack RecoverySource = iota

	// RecoveredFromFreeNode means the record was found in a B-tree node marked
	// free in the tree's node map. Such nodes routinely retain an intact former
	// leaf.
	RecoveredFromFreeNode

	// RecoveredFromUnallocated means the record was carved from a block not
	// currently allocated to any file.
	RecoveredFromUnallocated
)

func (s RecoverySource) String() string {
	switch s {
	case RecoveredFromNodeSlack:
		return "node slack"
	case RecoveredFromFreeNode:
		return "free node"
	case RecoveredFromUnallocated:
		return "unallocated"
	}
	return "unknown"
}

// Confidence grades how much of a recovered record was independently
// corroborated.
//
// It is advisory metadata for triage and never a guarantee. A high-confidence
// record is one whose internal fields agree with the live filesystem; it is not
// a promise that the content is intact.
type Confidence uint8

const (
	// ConfidenceLow means the bytes parsed as a record and nothing more.
	ConfidenceLow Confidence = iota

	// ConfidenceMedium means the record's CNID is below the volume's next
	// unassigned CNID, or its parent resolves to a live folder — so it is
	// plausibly a record this volume really wrote.
	ConfidenceMedium

	// ConfidenceHigh means the parent resolves to a live folder, the fork
	// extents fall inside the volume, and those blocks are currently
	// unallocated — so the content it points at has not been handed to another
	// file.
	ConfidenceHigh
)

func (c Confidence) String() string {
	switch c {
	case ConfidenceMedium:
		return "medium"
	case ConfidenceHigh:
		return "high"
	}
	return "low"
}

// DeletedRecord is a catalog record recovered from space the filesystem no
// longer considers live.
type DeletedRecord struct {
	// Record is the decoded catalog record, as far as it could be decoded.
	// Name may be empty when only part of the record survived.
	Record CatalogRecord

	Source     RecoverySource
	Confidence Confidence

	// NodeNumber is the B-tree node the record was found in, for node-based
	// sources. It is 0 for unallocated carving.
	NodeNumber uint32

	// ByteOffset locates the record's bytes. What it is measured from depends
	// on [DeletedRecord.Source], because the three recovery paths know
	// different things about where they were looking:
	//
	//   - RecoveredFromUnallocated: an absolute offset in the image, directly
	//     seekable in the reader passed to [Open]. It accounts for
	//     [Volume.BaseOffset], including any [Config.BaseOffset] folded into
	//     it.
	//   - RecoveredFromNodeSlack: an offset within the node named by
	//     NodeNumber, so the bytes are at that node's image offset plus this.
	//   - RecoveredFromFreeNode: unset. NodeNumber is the provenance; the
	//     record's position inside the node is not reported.
	//
	// Check Source before seeking. Reading an image at a node-relative offset
	// succeeds and returns unrelated bytes.
	ByteOffset int64

	// Overwritten reports that at least one block this record's data fork
	// points at is currently allocated to a live file.
	//
	// This is the single most important field here. A recovered record's extent
	// list is a stale pointer: when the blocks have been reused, reading them
	// returns another file's data, not the deleted one's.
	Overwritten bool

	// StaleCopy reports that an identical record — same CNID, parent and name —
	// is still live in the catalog.
	//
	// Such a record was not deleted. B-tree inserts shift records within a node,
	// leaving the previous bytes in the slack behind them, so a live file's
	// record routinely appears there too. These are excluded by default because
	// presenting one as a deleted file is a false positive of the worst kind:
	// it would tell an examiner a file was removed when it never was. Set
	// RecoveryOptions.IncludeStaleCopies to see them anyway — as evidence that
	// a record was rewritten, they have their own uses.
	StaleCopy bool
}

// RecoveryOptions selects which sources to scan. A nil *RecoveryOptions means
// the defaults: node slack and free nodes, but not unallocated carving.
type RecoveryOptions struct {
	// ScanNodeSlack scans the free space of live B-tree nodes. Cheap: those
	// nodes are read anyway.
	ScanNodeSlack bool

	// ScanFreeNodes scans B-tree nodes marked free. Moderate cost, high yield.
	ScanFreeNodes bool

	// ScanUnallocated carves catalog nodes out of unallocated blocks. This
	// finds records from a previous catalog file after the tree has grown and
	// moved, but reads a large part of the image, so it is off by default.
	ScanUnallocated bool

	// MinConfidence drops findings graded below this level. The zero value
	// keeps everything, which is the right default for forensic work: silently
	// discarding evidence is worse than reporting it with a grade attached.
	MinConfidence Confidence

	// IncludeStaleCopies reports records that are still live in the catalog,
	// flagged with DeletedRecord.StaleCopy. They are excluded by default — see
	// that field for why.
	IncludeStaleCopies bool

	// StopOnReadError and OnSkip mean what they mean in [WalkOptions]: without
	// OnSkip, a part of the volume the search could not read ends it with a
	// [*SkipError]; with it, each such part is reported once and the search
	// goes on. The path is always "": carving finds records, not places.
	//
	// What a fault costs depends on where it is met:
	//
	//   - In the catalog, what the leaf held: its slack, and its live records.
	//     A slack copy of a live record lost that way cannot be recognised as
	//     a copy, so it is reported as deleted, without StaleCopy.
	//   - In the node map, the whole free-node search: no node is known free.
	//   - At a free node, or at an allocation block (Tree [NoBTree]), what that
	//     node or block held.
	//   - While grading a record, part of its grade; the record is still
	//     delivered. A parent that could not be looked up counts as not live.
	//     A block whose allocation state could not be read counts as in use,
	//     so Overwritten is true: the claim that does not invite trusting the
	//     content.
	//
	// Grading looks up each record's parent, and a lookup that has to fall back
	// to reading the whole catalog notes that in [Volume.Anomalies], as every
	// lookup does.
	StopOnReadError bool
	OnSkip          func(path string, at SkipLocation, reason SkipReason, err error) error
}

// DefaultRecoveryOptions returns the default scan selection.
func DefaultRecoveryOptions() *RecoveryOptions {
	return &RecoveryOptions{ScanNodeSlack: true, ScanFreeNodes: true}
}

func (o *RecoveryOptions) orDefaults() *RecoveryOptions {
	if o == nil {
		return DefaultRecoveryOptions()
	}
	return o
}

// WalkDeleted enumerates catalog records recoverable from space the filesystem
// no longer treats as live. Pass nil for the default sources.
//
// # What this can and cannot tell you
//
// Deleting a file on HFS+ removes its catalog record and frees its blocks. It
// does not erase anything. Recovery therefore depends entirely on whether that
// space has since been reused, which correlates with elapsed time and volume
// pressure — nothing this library can observe.
//
// Consequences worth stating plainly:
//
//   - A recovered record's extents are stale pointers. Check Overwritten
//     before trusting any content read through them.
//   - Partial records are normal. An empty Record.Name is not an error.
//   - False positives are expected from slack scanning, where arbitrary bytes
//     occasionally parse as a record. Confidence grades them; MinConfidence
//     filters them.
//   - Absence of a record is not evidence the file never existed.
//
// Records are deduplicated across sources by CNID, name and parent; when the
// same record is found more than once, the highest-confidence instance wins.
//
// A part of the volume the search could not read is never passed over in
// silence: see [RecoveryOptions.OnSkip]. Without it the walk stops there with a
// [*SkipError], having delivered what it found before.
func (v *Volume) WalkDeleted(opts *RecoveryOptions, cb func(DeletedRecord) error) error {
	return v.WalkDeletedContext(context.Background(), opts, cb)
}

// WalkDeletedContext is [Volume.WalkDeleted] with cancellation.
//
// Unallocated carving reads the whole free area of a volume, which on a large
// image takes minutes; a caller that cannot wait needs a way out. Cancellation
// is cooperative and checked between blocks, so it takes effect promptly
// without abandoning a read in progress. The context's error is returned.
func (v *Volume) WalkDeletedContext(ctx context.Context, opts *RecoveryOptions, cb func(DeletedRecord) error) error {
	if cb == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o := opts.orDefaults()

	sk := newWalkSkipper(v, WalkOptions{StopOnReadError: o.StopOnReadError, OnSkip: o.OnSkip})
	// A catalog fault is met by the walk and again by every grading lookup
	// that reads past it, and it is one fault.
	sk.once = make(map[faultKey]struct{})
	src, err := v.catalogLeaves(ctx, sk)
	if err != nil {
		return err
	}

	// Recovered bytes are only evidence of deletion if the record is not also
	// live. One read of the catalog builds the live set and searches each
	// leaf's slack; what the slack holds waits for the live set to be whole.
	live := make(map[deletedKey]struct{}, liveSetHint)
	var slack []DeletedRecord
	if o.ScanNodeSlack {
		toSlack := carveSink{
			record: func(r DeletedRecord) error { slack = append(slack, r); return nil },
			fault:  sk.skip,
		}
		src.onLeaf = func(n uint32, buf []byte, desc BTreeNodeDescriptor) error {
			region, base, err := nodeSlackRegion(buf, desc)
			if err != nil {
				return sk.skip("", SkipLocation{Tree: CatalogBTree, Node: n, Record: wholeNode}, SkipBadNode, err)
			}
			return v.carveRecords(region, n, base, RecoveredFromNodeSlack, toSlack)
		}
	}
	w := &catalogWalker{v: v, ctx: ctx, sk: sk, emit: func(_ string, r CatalogRecord) error {
		if r.Type == CatalogRecordFile || r.Type == CatalogRecordFolder {
			live[deletedKey{cnid: r.CNID, parent: r.ParentCNID, name: r.Name}] = struct{}{}
		}
		return nil
	}}
	if err := src.run(w.visit); err != nil {
		return endWalk(err)
	}

	seen := make(map[deletedKey]Confidence)
	emit := func(rec DeletedRecord) error {
		k := deletedKey{
			cnid:   rec.Record.CNID,
			parent: rec.Record.ParentCNID,
			name:   rec.Record.Name,
		}
		if _, isLive := live[k]; isLive {
			if !o.IncludeStaleCopies {
				return nil
			}
			rec.StaleCopy = true
		}
		if rec.Confidence < o.MinConfidence {
			return nil
		}
		if prev, dup := seen[k]; dup && prev >= rec.Confidence {
			return nil
		}
		seen[k] = rec.Confidence
		return cb(rec)
	}

	// Each phase returns on the first callback error, so a stop in one of them
	// skips the phases after it as well — which is the point: a caller who has
	// seen enough should not pay for the unallocated scan, the most expensive
	// of the three by a wide margin.
	for _, r := range slack {
		if err := emit(r); err != nil {
			return endWalk(err)
		}
	}
	found := carveSink{record: emit, fault: sk.skip}
	if o.ScanFreeNodes {
		if err := v.scanFreeNodes(src, found); err != nil {
			return endWalk(err)
		}
	}
	if o.ScanUnallocated {
		if err := v.scanUnallocatedNodes(ctx, src.header, sk.mode == skipStrict, found); err != nil {
			return endWalk(err)
		}
	}
	return nil
}

// liveSetHint sizes the live set for a small volume; it grows as needed.
const liveSetHint = 256

type deletedKey struct {
	cnid   uint32
	parent uint32
	name   string
}

// carveSink is where carving puts what it finds: the records, and the faults
// that cost the search part of the volume or a record part of its grade.
type carveSink struct {
	record func(DeletedRecord) error
	fault  func(path string, at SkipLocation, reason SkipReason, err error) error
}

// RecoverDeleted collects WalkDeleted into a slice, ordered by confidence
// (highest first) then by CNID.
func (v *Volume) RecoverDeleted(opts *RecoveryOptions) ([]DeletedRecord, error) {
	return v.RecoverDeletedContext(context.Background(), opts)
}

// RecoverDeletedContext is [Volume.RecoverDeleted] with cancellation.
func (v *Volume) RecoverDeletedContext(ctx context.Context, opts *RecoveryOptions) ([]DeletedRecord, error) {
	var out []DeletedRecord
	err := v.WalkDeletedContext(ctx, opts, func(r DeletedRecord) error {
		out = append(out, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Confidence != out[j].Confidence {
			return out[i].Confidence > out[j].Confidence
		}
		return out[i].Record.CNID < out[j].Record.CNID
	})
	return out, nil
}

// OpenDeleted returns a reader over a recovered record's data fork.
//
// It reads the blocks the record's extents point at as they exist now. When
// [DeletedRecord.Overwritten] is true those blocks belong to a live file and
// the bytes are that file's, not the deleted one's — the read still succeeds,
// because refusing it would deny the examiner data they may need, but the
// result must not be presented as recovered content.
func (v *Volume) OpenDeleted(rec DeletedRecord) (*File, error) {
	exts := compactExtents(rec.Record.DataFork.Extents[:])
	if len(exts) == 0 {
		return nil, &ParseError{Op: "open_deleted", Offset: int64(rec.Record.CNID), Err: ErrMissingExtent}
	}

	size := int64(rec.Record.DataFork.LogicalSize)
	if capacity := v.extentsByteCapacity(exts); size <= 0 || size > capacity {
		// A partially recovered record may carry a corrupt size. Fall back to
		// what the extents can actually hold rather than refusing outright.
		size = capacity
	}
	return &File{vol: v, rec: rec.Record, extents: exts, size: size}, nil
}

func (v *Volume) extentsByteCapacity(exts []ExtentDescriptor) int64 {
	var blocks int64
	for _, e := range exts {
		blocks += int64(e.BlockCount)
	}
	return blocks * int64(v.header.BlockSize)
}

// nodeSlackRegion returns a leaf's free space, the unused span between the last
// live record and the offset array, where a deleted record's bytes remain, plus
// its offset within the node. A full node has none, which is not an error; a
// free-space offset outside the node's record area is, because the span it
// names cannot be searched.
func nodeSlackRegion(node []byte, desc BTreeNodeDescriptor) ([]byte, int, error) {
	offs, err := parseNodeRecordOffsets(node, desc.NumRecords)
	if err != nil {
		return nil, 0, err
	}
	n := int(desc.NumRecords)
	start := int(offs[n]) // free space begins where the last record ends
	end := len(node) - 2*(n+1)
	if start < btreeNodeDescSize || start > end {
		return nil, 0, fmt.Errorf("libhfs: B-tree node free space starts at %d, outside its record area %d..%d: %w",
			start, btreeNodeDescSize, end, ErrInvalidBTreeNode)
	}
	return node[start:end], start, nil
}

// scanFreeNodes examines the catalog nodes its node map marks as unused, which
// routinely hold an intact former leaf. A free node that holds anything else
// holds nothing to recover, and is not a fault.
func (v *Volume) scanFreeNodes(src *leafSource[CatalogKey], sink carveSink) error {
	node := make([]byte, src.header.NodeSize)
	for num := uint32(1); num < src.header.TotalNodes; num++ {
		if err := src.ctx.Err(); err != nil {
			return err
		}
		inUse, err := src.allocated(num)
		if err != nil {
			return err
		}
		if !src.mapCovers(num) {
			// Past the map's end, or with no map to read, nothing marks a node
			// free, and allocated has reported why. The rest of TotalNodes, which
			// a damaged header can put in the billions, holds nothing to carve.
			break
		}
		if inUse {
			continue
		}
		if err := src.nodeAt(num, node); err != nil {
			at := SkipLocation{Tree: CatalogBTree, Node: num, Record: wholeNode}
			if err := sink.fault("", at, readFaultReason(err), err); err != nil {
				return err
			}
			continue
		}
		desc, err := parseBTreeNodeDescriptor(node)
		if err != nil || desc.Type != btreeNodeTypeLeaf || desc.NumRecords == 0 {
			continue
		}
		for _, rec := range extractNodeRecords(node, desc) {
			if err := v.carveOneRecord(rec, num, 0, RecoveredFromFreeNode, sink); err != nil {
				return err
			}
		}
	}
	return nil
}

// nodeBitmap is a B-tree's node allocation map, one bit per node, most
// significant bit first.
type nodeBitmap struct {
	bits []byte
	last uint32 // the node holding the map's final record: 0 for the header node
}

func (m nodeBitmap) covers(n uint32) bool    { return int(n/8) < len(m.bits) }
func (m nodeBitmap) allocated(n uint32) bool { return m.bits[n/8]&(1<<(7-n%8)) != 0 }

// readNodeBitmap returns a B-tree's node allocation map: the map record of the
// header node, then the record of each map node chained from the header's
// ForwardLink (TN1150, "Map Nodes"). The header's own record covers only a few
// thousand nodes, so on a large tree most of the map lives in map nodes, and
// reading the header alone took every node past it for allocated.
//
// A fault is returned as a [*SkipError] naming the node at fault; the caller
// sets its Tree.
func readNodeBitmap(hdr BTreeHeaderRecord, nodeAt func(uint32, []byte) error) (nodeBitmap, error) {
	fault := func(node uint32, reason SkipReason, err error) (nodeBitmap, error) {
		return nodeBitmap{}, &SkipError{At: SkipLocation{Node: node, Record: wholeNode}, Reason: reason, Err: err}
	}
	buf, desc, err := readTreeNode(hdr, nodeAt, 0)
	if err != nil {
		return fault(0, readFaultReason(err), err)
	}
	rec, err := nodeMapRecord(buf, desc, btHdrMapRecordIndex)
	if err != nil {
		return fault(0, SkipBadNode, err)
	}
	m := nodeBitmap{bits: append([]byte(nil), rec...)}

	seen := map[uint32]bool{0: true}
	for next := desc.ForwardLink; next != 0; next = desc.ForwardLink {
		if seen[next] {
			return fault(m.last, SkipBadNode, fmt.Errorf(
				"libhfs: B-tree map node chain links node %d back to node %d: %w", m.last, next, ErrInvalidBTreeNode))
		}
		seen[next] = true
		if buf, desc, err = readTreeNode(hdr, nodeAt, next); err != nil {
			return fault(next, readFaultReason(err), err)
		}
		if desc.Type != btreeNodeTypeMap {
			return fault(next, SkipBadNode, fmt.Errorf(
				"libhfs: B-tree node %d, linked as a map node, has type %d: %w", next, desc.Type, ErrInvalidBTreeNode))
		}
		if rec, err = nodeMapRecord(buf, desc, mapNodeRecordIndex); err != nil {
			return fault(next, SkipBadNode, err)
		}
		m.bits = append(m.bits, rec...)
		m.last = next
	}
	return m, nil
}

// mapNodeRecordIndex is the one record of a map node, which is all map.
const mapNodeRecordIndex = 0

// nodeMapRecord returns the map record in slot of a header or map node.
func nodeMapRecord(node []byte, desc BTreeNodeDescriptor, slot int) ([]byte, error) {
	if int(desc.NumRecords) <= slot {
		return nil, fmt.Errorf("libhfs: B-tree node holds %d records, so no node map in record %d: %w",
			desc.NumRecords, slot, ErrInvalidBTreeNode)
	}
	recs, err := orderedNodeRecords(node, desc)
	if err != nil {
		return nil, err
	}
	return recs[slot], nil
}

// scanUnallocatedNodes carves catalog leaf nodes out of blocks the volume no
// longer considers allocated.
//
// This is by far the most expensive source — it reads the whole free area, and
// measured at roughly 500× a full catalog walk on a 511 MB image, scaling
// linearly with volume size. It is therefore the one operation in this package
// that runs concurrently.
//
// Parallelism does not change what is found. Each task scans a disjoint span of
// blocks and returns its own findings; those are concatenated in block order,
// so the sequence of emitted records is identical at any worker count, and the
// caller's callback always runs on the calling goroutine.
//
// It is nonetheless sequential by default: see [DefaultCarveWorkers] for the
// measurement behind that choice.
//
// Faults travel with the records, in block order, and are reported as a
// sequential scan would meet them. In a strict walk the first one ends the
// walk, so a task stops at its own first fault: nothing it found after that
// would be used.
func (v *Volume) scanUnallocatedNodes(ctx context.Context, hdr BTreeHeaderRecord, strict bool, sink carveSink) error {
	if hdr.NodeSize == 0 || v.header.BlockSize == 0 {
		return nil
	}

	// Collecting the runs first makes the work partitionable and bounds the
	// scan: everything after this point operates on a fixed set of tasks.
	var runs []blockRange
	err := v.WalkUnallocated(func(start, count uint32) error {
		runs = append(runs, blockRange{start: start, count: count})
		return nil
	})
	if err != nil {
		return err
	}

	tasks := splitBlockRuns(runs, carveBlockBatch)
	if len(tasks) == 0 {
		return nil
	}

	v.mu.RLock()
	workers := v.carveWorkers
	v.mu.RUnlock()

	// Each task returns its own findings rather than calling the sink, so the
	// callback stays on the caller's goroutine and needs no synchronisation of
	// its own.
	batches, err := parallelMap(ctx, workers, len(tasks),
		func(ctx context.Context, i int) ([]carveItem, error) {
			return v.carveBlockRange(ctx, hdr, tasks[i], strict)
		})
	if err != nil {
		return err
	}

	for _, batch := range batches {
		for _, it := range batch {
			var err error
			if it.fault != nil {
				err = sink.fault(it.fault.Path, it.fault.At, it.fault.Reason, it.fault.Err)
			} else {
				err = sink.record(it.rec)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// carveItem is one thing an unallocated-space task met: a record, or a fault.
type carveItem struct {
	rec   DeletedRecord
	fault *SkipError
}

// errCarveTaskFault ends an unallocated-space task at its first fault in a
// strict walk. It never leaves carveBlockRange.
var errCarveTaskFault = errors.New("libhfs: carving task met a fault")

// carveBlockRange scans one span of allocation blocks for anything that parses
// as a catalog leaf node, and returns what it meets, in block order.
//
// It allocates its own buffer so concurrent tasks share nothing but the
// read-only volume and the io.ReaderAt beneath it.
func (v *Volume) carveBlockRange(ctx context.Context, hdr BTreeHeaderRecord, span blockRange, strict bool) ([]carveItem, error) {
	nodeSize := int(hdr.NodeSize)
	blockSize := int64(v.header.BlockSize)
	buf := make([]byte, blockSize)

	var found []carveItem
	sink := carveSink{
		record: func(rec DeletedRecord) error {
			found = append(found, carveItem{rec: rec})
			return nil
		},
		fault: func(path string, at SkipLocation, reason SkipReason, err error) error {
			found = append(found, carveItem{fault: &SkipError{Path: path, At: at, Reason: reason, Err: err}})
			if strict {
				return errCarveTaskFault
			}
			return nil
		},
	}
	done := func(err error) ([]carveItem, error) {
		if errors.Is(err, errCarveTaskFault) {
			return found, nil
		}
		return nil, err
	}

	for b := span.start; b < span.start+span.count; b++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		off := v.diskOffset(int64(b) * blockSize)
		if err := readAtExact(v.reader, off, buf); err != nil {
			// A bad sector must not end the search of everything after it, and
			// must not pass for a block that held nothing.
			at := SkipLocation{Tree: NoBTree, Block: b, Record: wholeNode}
			if err := sink.fault("", at, SkipReadError, err); err != nil {
				return done(err)
			}
			continue
		}
		for pos := 0; pos+nodeSize <= len(buf); pos += nodeSize {
			candidate := buf[pos : pos+nodeSize]
			desc, err := parseBTreeNodeDescriptor(candidate)
			if err != nil || desc.Type != btreeNodeTypeLeaf || desc.NumRecords == 0 {
				continue
			}
			for _, rec := range extractNodeRecords(candidate, desc) {
				if err := v.carveOneRecord(rec, 0, off+int64(pos), RecoveredFromUnallocated, sink); err != nil {
					return done(err)
				}
			}
		}
	}
	return found, nil
}

// carveRecords scans a byte span for anything that parses as a catalog record.
//
// Deleted records do not announce themselves, so this walks every offset. The
// validity checks in carveOneRecord are what keep the false-positive rate
// tolerable.
func (v *Volume) carveRecords(span []byte, nodeNum uint32, baseOff int, source RecoverySource, sink carveSink) error {
	if len(span) < 8 {
		return nil
	}
	// Keys are 2-byte aligned within a node.
	for off := 0; off+8 <= len(span); off += 2 {
		if err := v.carveOneRecord(span[off:], nodeNum, int64(baseOff+off), source, sink); err != nil {
			return err
		}
	}
	return nil
}

// carveOneRecord attempts to decode one candidate record and grade it. Bytes
// that do not parse as a record are what carving expects to meet, not faults.
func (v *Volume) carveOneRecord(raw []byte, nodeNum uint32, byteOff int64, source RecoverySource, sink carveSink) error {
	key, consumed, err := parseCatalogKeyForKind(v.kind, raw)
	if err != nil || consumed > len(raw) {
		return nil
	}
	// A key with an implausible parent is noise, not a record.
	if key.ParentCNID == 0 || (v.header.NextCatalogID != 0 && key.ParentCNID > v.header.NextCatalogID) {
		return nil
	}

	rec, err := v.decodeCatalogRecord(key, raw[consumed:])
	if err != nil {
		return nil
	}
	// Thread records carry no content and are mostly noise when carved.
	if rec.Type != CatalogRecordFile && rec.Type != CatalogRecordFolder {
		return nil
	}
	if rec.CNID == 0 || (v.header.NextCatalogID != 0 && rec.CNID > v.header.NextCatalogID) {
		return nil
	}
	if rec.Name == "" && rec.DataFork.LogicalSize == 0 {
		return nil
	}

	out := DeletedRecord{
		Record:     rec,
		Source:     source,
		NodeNumber: nodeNum,
		ByteOffset: byteOff,
	}
	out.Confidence, out.Overwritten, err = v.gradeRecovered(rec, sink.fault)
	if err != nil {
		return err
	}
	return sink.record(out)
}

// gradeRecovered assigns a confidence grade and reports whether the record's
// blocks have been reused. What it cannot read it reports through fault and
// grades on the side that claims less: a parent that could not be looked up is
// not live, and a block whose state could not be read is in use.
func (v *Volume) gradeRecovered(rec CatalogRecord, fault func(string, SkipLocation, SkipReason, error) error) (Confidence, bool, error) {
	conf := ConfidenceLow

	// The raw record: a parent is a folder, never a link to one, and the grade
	// must not fail on a file's links or compression it does not use.
	parentLive := false
	parent, err := v.lookupCNIDRaw(rec.ParentCNID)
	var se *SkipError
	switch {
	case err == nil:
		parentLive = parent.IsDirectory()
	case errors.As(err, &se):
		if err := fault(se.Path, se.At, se.Reason, se.Err); err != nil {
			return 0, false, err
		}
	case errors.Is(err, ErrNotFound):
	default:
		return 0, false, err
	}
	if parentLive || (v.header.NextCatalogID != 0 && rec.CNID < v.header.NextCatalogID) {
		conf = ConfidenceMedium
	}

	exts := compactExtents(rec.DataFork.Extents[:])
	if len(exts) == 0 {
		return conf, false, nil
	}

	overwritten := false
	inBounds := true
	total := v.header.TotalBlocks
	for _, e := range exts {
		// Widened, because a carved count can be anything and the sum of two
		// uint32s wraps back inside the volume.
		if e.StartBlock >= total || uint64(e.StartBlock)+uint64(e.BlockCount) > uint64(total) {
			inBounds = false
			break
		}
		for b := e.StartBlock; b < e.StartBlock+e.BlockCount; b++ {
			inUse, err := v.BlockAllocated(b)
			if err != nil {
				at := SkipLocation{Tree: NoBTree, Block: b, Record: wholeNode}
				if err := fault("", at, SkipReadError, fmt.Errorf("libhfs: allocation state of block %d: %w", b, err)); err != nil {
					return 0, false, err
				}
				overwritten = true
				break
			}
			if inUse {
				overwritten = true
				break
			}
		}
		if overwritten || !inBounds {
			break
		}
	}

	if parentLive && inBounds && !overwritten {
		conf = ConfidenceHigh
	}
	return conf, overwritten, nil
}
