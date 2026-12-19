package libhfs

import (
	"context"
	"fmt"
)

// SkipReason names why an operation did not deliver something the volume
// holds, or could not follow a B-tree the way a sound volume allows.
//
// [SkipRevisit], [SkipBrokenLink] and [SkipOrphan] lose nothing by themselves,
// so they reach [WalkOptions.OnSkip] in both modes and never end a walk. Every
// other reason is a loss: a strict walk returns it as a [*SkipError], and a
// lenient one reports it to OnSkip and carries on.
type SkipReason string

const (
	// SkipReadError: a node or block the operation needed could not be read,
	// because the reader failed or the image ends first. The error wraps the
	// reader's error or [ErrShortRead]. A leaf's records are lost. For an
	// index node ([SkipLocation.Index]), the leaves beneath it are delivered
	// only if the leaf chain reaches them.
	SkipReadError SkipReason = "read-error"

	// SkipBadNode: a node was read but cannot be used. The index names it as
	// a leaf and it is not one, it lies outside the tree, an index node has the
	// wrong type or lies deeper than the header's depth allows, or the node's
	// record-offset table is invalid. The error wraps [ErrInvalidBTreeNode].
	// Losses are as for [SkipReadError].
	SkipBadNode SkipReason = "bad-node"

	// SkipBadRecord: one record slot cannot be used. Its offset lies outside
	// the node's records or repeats another slot's, its key does not parse,
	// or, in an index node, it has no child pointer or one outside the tree.
	// The error wraps [ErrInvalidBTreeNode] or [ErrInvalidBTreeKey]. The node's
	// other records are unaffected. A record whose path climb met two records
	// under one key, such as two threads for one folder, is reported with this
	// reason too, at its own location; that error wraps [ErrCorrupt] and says
	// where both records are.
	SkipBadRecord SkipReason = "bad-record"

	// SkipDecodeError: a record's key parsed but its body did not decode.
	// [SkipLocation.Name] and the parent come from the key, so the path is the
	// entry's own whenever its parent resolves. The error wraps [ErrCorrupt].
	SkipDecodeError SkipReason = "decode-error"

	// SkipUnnamed: a file or folder record whose key has no name, so it has no
	// path. [SkipLocation.CNID] is set. Only [Volume.WalkPathsWithOptions]
	// reports this; [Volume.WalkCatalogWithOptions] delivers the record. The
	// error wraps [ErrCorrupt].
	SkipUnnamed SkipReason = "unnamed"

	// SkipRecordCount: the leaves reached declare fewer records than the
	// B-tree header counts. A node whose record count is too low looks
	// exactly like a node after a deletion, so this is the only evidence such
	// records leave. It is checked once, last, and only when no node was lost.
	// [SkipLocation.Node] is 0, the parent range is unbounded, and the error
	// wraps [ErrCorrupt] and states both counts.
	SkipRecordCount SkipReason = "record-count"

	// SkipRevisit: a link names a node already walked. Either the leaf chain
	// loops back, and [SkipLocation.Node] is the leaf whose ForwardLink does,
	// or the index names a node twice, and Node is the index node holding the
	// second pointer, with [SkipLocation.Record] its slot. The node is not
	// walked twice. The error wraps [ErrCorrupt].
	SkipRevisit SkipReason = "revisit"

	// SkipBrokenLink: the leaf chain disagrees with the index. A ForwardLink
	// names a node outside the tree or one the index does not name as a leaf,
	// the chain never reached leaves the index names, or the index names a
	// leaf the B-tree node map marks free. [SkipLocation.Node] holds the faulty
	// link: the leaf whose ForwardLink is wrong, node 0 for the header's
	// first-leaf link, or, with [SkipLocation.Index] set, the index node that
	// names a free leaf. Every leaf the index names that the chain missed is
	// read and delivered, except one marked free, whose records the volume
	// says are not live. The error wraps [ErrCorrupt].
	SkipBrokenLink SkipReason = "broken-link"

	// SkipOrphan: a file or folder record whose parent chain does not reach
	// the root, because a thread record on the way is missing or the chain
	// loops. The record is delivered with an empty path, so nothing is lost:
	// inventing a path would be a claim the volume does not support, and
	// [CatalogRecord.ParentCNID] says where the record believed it lived.
	// [SkipLocation] is the record's own, with CNID set and the parent range
	// its key's parent. The error wraps [ErrCorrupt] or is [ErrNotFound].
	SkipOrphan SkipReason = "orphan"
)

// isLoss reports whether the reason means the volume holds something the
// operation did not deliver, as opposed to a fault it recovered from.
func (r SkipReason) isLoss() bool {
	return r != SkipRevisit && r != SkipBrokenLink && r != SkipOrphan
}

// BTree names the structure a fault was found in.
type BTree uint8

const (
	// CatalogBTree is the zero value, so a location that does not set Tree
	// names the catalog, as every location did before Tree existed.
	CatalogBTree BTree = iota
	ExtentsBTree
	AttributesBTree

	// NoBTree marks a fault outside every B-tree: an allocation block read
	// while carving unallocated space. [SkipLocation.Block] names the block.
	NoBTree
)

// String returns "catalog", "extents", "attributes" or "allocation".
func (t BTree) String() string {
	switch t {
	case CatalogBTree:
		return "catalog"
	case ExtentsBTree:
		return "extents"
	case AttributesBTree:
		return "attributes"
	case NoBTree:
		return "allocation"
	}
	return fmt.Sprintf("BTree(%d)", uint8(t))
}

// SkipLocation says where an operation met a fault, and which entries it can
// have cost.
type SkipLocation struct {
	// Tree is the B-tree Node belongs to, or [NoBTree] for an allocation block.
	Tree BTree
	// Node is the B-tree node at fault. Node 0 is the header node.
	Node uint32
	// Index reports that Node is an index node.
	Index bool
	// Record is the record's slot in Node's offset table, counted from zero,
	// or -1 when the fault concerns the whole node or its link.
	Record int
	// Block is the allocation block at fault when Tree is [NoBTree].
	Block uint32
	// Name is the lost record's name, from its key, when the key parsed.
	Name string
	// CNID is the lost record's own CNID when its body was read, and 0
	// otherwise.
	CNID uint32
	// ParentLow and ParentHigh bracket, inclusive, the leading CNIDs of the
	// keys the fault can have cost: the parent in the catalog, the owning file
	// in the extents and attributes trees. They are exact for one parsed key,
	// and drawn from neighbouring keys, or from the index keys, for a lost slot
	// or node. For a revisit or broken link in the leaf chain they cover the
	// leaves recovered through the index because of it, or, when none was,
	// everything after the last key the chain reached. Zero means no bound was
	// available on that side; no node has CNID 0.
	ParentLow, ParentHigh uint32
}

// SkipError is the error an operation returns for a loss it did not step
// over. It carries what [WalkOptions.OnSkip] would have received. It unwraps to
// Err, so [IsCorrupt] and errors.Is(err, [ErrShortRead]) answer for it as for
// any other error from this package.
type SkipError struct {
	Path   string
	At     SkipLocation
	Reason SkipReason
	Err    error // never nil
}

func (e *SkipError) Error() string {
	if e == nil {
		return "<nil>"
	}
	where := fmt.Sprintf("%s node %d", e.At.Tree, e.At.Node)
	if e.At.Tree == NoBTree {
		where = fmt.Sprintf("allocation block %d", e.At.Block)
	} else if e.At.Record >= 0 {
		where += fmt.Sprintf(" record %d", e.At.Record)
	}
	if e.Path != "" {
		where += fmt.Sprintf(" (%s)", e.Path)
	}
	return fmt.Sprintf("libhfs: stopped at %s: %s: %v", where, e.Reason, e.Err)
}

func (e *SkipError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// WalkOptions tunes a walk. The zero value is the strict walk: with no OnSkip
// there is nobody to tell about a loss, so stepping over one would be silent,
// and a walk never does that.
type WalkOptions struct {
	// StopOnReadError makes a loss a failure even when OnSkip is set. Without
	// OnSkip every walk is strict and this has no effect.
	//
	// A strict walk either delivers every live entry in every leaf the leaf
	// chain or the index reaches, and no fewer records than the B-tree header
	// counts, or returns a [*SkipError] for the first loss. OnSkip is not
	// called for that loss. [SkipRevisit], [SkipBrokenLink] and [SkipOrphan]
	// still go to OnSkip, and the walk continues. A leaf that neither the chain
	// nor the index reaches cannot be found by any walk.
	//
	// What has been delivered when a strict walk stops:
	//   - Index faults are found before any entry is delivered.
	//   - All of a leaf's records are checked (slots, keys, decoding, names,
	//     paths) before any of them is delivered, so every entry of every
	//     earlier leaf has been delivered and none of the faulting leaf.
	//   - [SkipRecordCount] is found after everything else has been delivered.
	StopOnReadError bool

	// OnSkip is called once for each loss a lenient walk steps over, and for
	// each revisit, broken link or orphan in either mode. It receives the
	// entry's path when the walk knows one ("" otherwise, and always "" from
	// walks that resolve no paths), its location, the reason, and the
	// underlying error, which is never nil. Returning nil continues the walk;
	// returning an error stops it, and the error is returned unchanged.
	// [ErrStopWalk] ends the walk with nil, as it does everywhere else.
	//
	// In lenient mode a faulting leaf's other records are delivered. In either
	// mode, entries recovered through the index arrive after the chain's, out
	// of key order.
	//
	// OnSkip is per walk. While it is set, every fault that can have cost the
	// walk an entry is reported to it alone and not recorded on the Volume,
	// so concurrent walks never see each other's. When it is nil, a revisit,
	// broken link or orphan is recorded through [Volume.Anomalies] instead,
	// under the Op "<tree>_walk" ("walk_path" for an orphan).
	//
	// A directory listing can record two things on the Volume in either mode,
	// neither of which costs it an entry: a keyed search that fell back to
	// reading the whole catalog (Op "catalog_search"), and a fault that full
	// read met among another directory's records.
	OnSkip func(path string, at SkipLocation, reason SkipReason, err error) error
}

// WalkPathsWithOptions is [Volume.WalkPathsContext] with the guarantees of
// opts. On a sound volume it delivers exactly what WalkPaths does, in the same
// order: no thread records, the root once as "/", and an orphan whose parent
// chain does not reach the root with an empty path.
//
// A catalog whose B-tree header cannot be read is not walked at all, and the
// error is returned in both modes: there is nothing to resume from. Nor is a
// catalog file the volume records too few extents for. Extents it records but
// that could not be read are a loss like any other: a lenient walk reports
// it, then reads the nodes the extents it has reach.
func (v *Volume) WalkPathsWithOptions(ctx context.Context, opts WalkOptions, cb func(path string, rec CatalogRecord) error) error {
	if v == nil {
		return &ParseError{Op: "walk_paths", Offset: 0, Err: ErrCorrupt}
	}
	if cb == nil {
		return nil
	}
	memo := newPathMemo(walkPathMemoMax)
	memo.put(rootFolderCNID, pathMemoEntry{path: ""})
	return v.walkCatalogWithOptions(ctx, opts, memo, cb)
}

// WalkCatalogWithOptions is [Volume.WalkCatalogContext] with the guarantees
// of opts. On a sound volume it delivers exactly what WalkCatalog does, in the
// same order, thread records included.
//
// A catalog whose B-tree header cannot be read, or whose file the volume
// records too few extents for, is not walked at all, and the error is returned
// in both modes. Extents recorded but unreadable are a loss, as in
// [Volume.WalkPathsWithOptions].
func (v *Volume) WalkCatalogWithOptions(ctx context.Context, opts WalkOptions, cb func(CatalogRecord) error) error {
	if v == nil {
		return &ParseError{Op: "walk_catalog", Offset: 0, Err: ErrCorrupt}
	}
	if cb == nil {
		return nil
	}
	return v.walkCatalogWithOptions(ctx, opts, nil, func(_ string, rec CatalogRecord) error { return cb(rec) })
}

// catalogWalker turns the catalog's leaf records into the entries a walk
// delivers. Nothing in it outlives the walk or is shared with another, which is
// what keeps concurrent walks on one Volume apart.
type catalogWalker struct {
	v   *Volume
	ctx context.Context
	sk  *skipper

	// memo is set for the paths walk alone, which resolves paths and reports
	// unnamed records; the catalog walk hands records on as decoded.
	memo *pathMemo
	emit func(path string, rec CatalogRecord) error
}

func (v *Volume) walkCatalogWithOptions(ctx context.Context, opts WalkOptions, memo *pathMemo, emit func(string, CatalogRecord) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sk := newWalkSkipper(v, opts)
	src, err := v.catalogLeaves(ctx, sk)
	if err != nil {
		return err
	}
	w := &catalogWalker{v: v, ctx: ctx, sk: sk, memo: memo, emit: emit}
	return endWalk(src.run(w.visit))
}

// placedRecord is a record ready to deliver, with its path.
type placedRecord struct {
	path string
	rec  CatalogRecord
}

// visit checks every record of a leaf, resolving paths included, reports what
// it cannot deliver, and only then delivers the rest, so that a strict walk
// stopping in this leaf has delivered none of it.
func (w *catalogWalker) visit(n uint32, recs []leafRecord[CatalogKey]) error {
	ready := make([]placedRecord, 0, len(recs))
	for _, e := range recs {
		rec, err := w.v.decodeCatalogRecord(e.key, e.payload)
		if err != nil {
			name := w.v.catalogKeyName(e.key)
			at := SkipLocation{Node: n, Record: e.slot, Name: name, ParentLow: e.lead, ParentHigh: e.lead}
			if err := w.sk.skip(w.pathOf(e.lead, name), at, SkipDecodeError, err); err != nil {
				return err
			}
			continue
		}
		if w.memo != nil && rec.CNID != rootFolderCNID && rec.Name == "" &&
			(rec.Type == CatalogRecordFolder || rec.Type == CatalogRecordFile) {
			at := SkipLocation{Node: n, Record: e.slot, CNID: rec.CNID, ParentLow: e.lead, ParentHigh: e.lead}
			if err := w.sk.skip("", at, SkipUnnamed, fmt.Errorf("libhfs: catalog record for CNID %d has no name: %w",
				rec.CNID, ErrCorrupt)); err != nil {
				return err
			}
			continue
		}
		p, err := w.place(n, e, rec)
		if err != nil {
			return err
		}
		if p != nil {
			ready = append(ready, *p)
		}
	}

	for _, p := range ready {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.emit(p.path, p.rec); err != nil {
			return err
		}
	}
	return nil
}

// place resolves a record's path for the paths walk, or nil for a record that
// walk does not deliver. A path that cannot be resolved is reported at the
// record's own location: as an orphan when the volume simply does not place
// it, which is delivered with an empty path in both modes, and as a loss when
// part of the catalog could not be read, which a lenient walk delivers with an
// empty path too.
func (w *catalogWalker) place(n uint32, e leafRecord[CatalogKey], rec CatalogRecord) (*placedRecord, error) {
	if w.memo == nil {
		return &placedRecord{rec: rec}, nil
	}
	path, show, err := w.v.placeRecord(rec, w.memo)
	if !show {
		return nil, nil
	}
	if err != nil {
		at := SkipLocation{Node: n, Record: e.slot, Name: rec.Name, CNID: rec.CNID, ParentLow: e.lead, ParentHigh: e.lead}
		if err := w.sk.skip("", at, pathFaultReason(err), err); err != nil {
			return nil, err
		}
	}
	return &placedRecord{path: path, rec: rec}, nil
}

// pathOf is the path a record would have had, for reporting one that could not
// be delivered. It is "" for the catalog walk, which resolves no paths.
func (w *catalogWalker) pathOf(parent uint32, name string) string {
	if w.memo == nil || name == "" {
		return ""
	}
	base, err := w.v.dirPath(parent, w.memo)
	if err != nil {
		return ""
	}
	return base + "/" + name
}
