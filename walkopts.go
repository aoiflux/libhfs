package libhfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// SkipReason names why a catalog walk did not deliver something the volume
// holds, or could not follow the catalog B-tree the way a sound volume allows.
//
// The first six are losses. Under [WalkOptions.StopOnReadError] each ends the
// walk with a [*SkipError] instead of being stepped over. [SkipRevisit] and
// [SkipBrokenLink] lose nothing by themselves, because the walk recovers
// through the index, so they reach [WalkOptions.OnSkip] in both modes and
// never end a walk.
type SkipReason string

const (
	// SkipReadError: a node the walk needed could not be read, because the
	// reader failed or the image ends first. The error wraps the reader's
	// error or [ErrShortRead]. A leaf's records are lost. For an index node
	// ([SkipLocation.Index]), the leaves beneath it are delivered only if the
	// leaf chain reaches them.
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
	// other records are unaffected.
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
	// catalog B-tree header counts. A node whose record count is too low looks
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
)

// anomalyOpCatalogWalk is the [Anomaly.Op] under which a catalog walk records
// what it stepped over when no OnSkip is listening.
const anomalyOpCatalogWalk = "catalog_walk"

// isLoss reports whether the reason means the volume holds something the walk
// did not deliver, as opposed to a fault the walk recovered from.
func (r SkipReason) isLoss() bool {
	return r != SkipRevisit && r != SkipBrokenLink
}

// SkipLocation says where in the catalog B-tree a walk met a fault, and which
// entries it can have cost.
type SkipLocation struct {
	// Node is the catalog B-tree node at fault. Node 0 is the header node.
	Node uint32
	// Index reports that Node is an index node.
	Index bool
	// Record is the record's slot in Node's offset table, counted from zero,
	// or -1 when the fault concerns the whole node or its link.
	Record int
	// Name is the lost record's name, from its key, when the key parsed.
	Name string
	// CNID is the lost record's own CNID when its body was read, and 0
	// otherwise.
	CNID uint32
	// ParentLow and ParentHigh bracket, inclusive, the parent CNIDs of the
	// entries the fault can have cost. They are exact for one parsed key, and
	// drawn from neighbouring keys, or from the index keys, for a lost slot or
	// node. For a revisit or broken link in the leaf chain they cover the
	// leaves the walk recovered through the index because of it, or, when it
	// recovered none, everything after the last key the chain reached. Zero
	// means no bound was available on that side; no catalog node has CNID 0.
	ParentLow, ParentHigh uint32
}

// SkipError is the error a walk returns when
// [WalkOptions.StopOnReadError] turns a loss into a failure. It carries what
// [WalkOptions.OnSkip] would have received. It unwraps to Err, so [IsCorrupt]
// and errors.Is(err, [ErrShortRead]) answer for it as for any other error from
// this package.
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
	where := fmt.Sprintf("catalog node %d", e.At.Node)
	if e.At.Record >= 0 {
		where += fmt.Sprintf(" record %d", e.At.Record)
	}
	if e.Path != "" {
		where += fmt.Sprintf(" (%s)", e.Path)
	}
	return fmt.Sprintf("libhfs: walk stopped at %s: %s: %v", where, e.Reason, e.Err)
}

func (e *SkipError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// WalkOptions tunes a catalog walk. The zero value is the lenient walk: it
// steps over each loss and carries on, and OnSkip is how a caller learns what
// was stepped over.
type WalkOptions struct {
	// StopOnReadError makes a loss a failure. The walk then either delivers
	// every live entry in every leaf the leaf chain or the catalog index
	// reaches, and no fewer records than the B-tree header counts, or returns a
	// [*SkipError] for the first loss. OnSkip is not called for that loss.
	// [SkipRevisit] and [SkipBrokenLink] still go to OnSkip, and the walk
	// continues. A leaf that neither the chain nor the index reaches cannot be
	// found by any walk.
	//
	// What has been delivered when a walk stops:
	//   - Index faults are found before any entry is delivered.
	//   - All of a leaf's records are checked (slots, keys, decoding, names)
	//     before any of them is delivered, so every entry of every earlier
	//     leaf has been delivered and none of the faulting leaf.
	//   - [SkipRecordCount] is found after everything else has been delivered.
	StopOnReadError bool

	// OnSkip is called once for each loss the walk steps over, and for each
	// revisit or broken link in either mode. It receives the entry's path when
	// the walk knows one ("" otherwise, and always "" from
	// [Volume.WalkCatalogWithOptions], which resolves no paths), its location,
	// the reason, and the underlying error, which is never nil. Returning nil
	// continues the walk; returning an error stops it, and the error is
	// returned unchanged. [ErrStopWalk] ends the walk with nil, as it does
	// everywhere else.
	//
	// In lenient mode a faulting leaf's other records are delivered. In either
	// mode, entries recovered through the index arrive after the chain's, out
	// of key order.
	//
	// OnSkip is per walk. While it is set, skips are reported to it alone and
	// are not recorded on the Volume, so concurrent walks never see each
	// other's. When it is nil, each skip is recorded through
	// [Volume.Anomalies] instead, under the Op "catalog_walk" with the node at
	// fault as the Offset. An orphan is not a skip: it is delivered, and the
	// paths walk records it on the Volume exactly as WalkPaths does.
	OnSkip func(path string, at SkipLocation, reason SkipReason, err error) error
}

// WalkPathsWithOptions is [Volume.WalkPathsContext] with the guarantees of
// opts. On a sound volume it delivers exactly what WalkPaths does, in the same
// order: no thread records, the root once as "/", and an orphan whose parent
// chain does not reach the root with an empty path.
//
// A catalog whose B-tree header cannot be read is not walked at all, and the
// error is returned in both modes: there is nothing to resume from.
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
// A catalog whose B-tree header cannot be read is not walked at all, and the
// error is returned in both modes.
func (v *Volume) WalkCatalogWithOptions(ctx context.Context, opts WalkOptions, cb func(CatalogRecord) error) error {
	if v == nil {
		return &ParseError{Op: "walk_catalog", Offset: 0, Err: ErrCorrupt}
	}
	if cb == nil {
		return nil
	}
	return v.walkCatalogWithOptions(ctx, opts, nil, func(_ string, rec CatalogRecord) error { return cb(rec) })
}

// skipAnomalyDetail is the fixed text each reason is recorded under when no
// OnSkip is listening. It is fixed because [Volume.Anomalies] de-duplicates on
// it: the list keeps one entry per kind of fault and [Volume.AnomalyCount]
// counts every occurrence. The anomaly's Offset is the node at fault.
var skipAnomalyDetail = map[SkipReason]string{
	SkipReadError:   "catalog node could not be read and its records were skipped",
	SkipBadNode:     "catalog node is unusable and its records were skipped",
	SkipBadRecord:   "catalog record slot is unusable and was skipped",
	SkipDecodeError: "catalog record failed to decode and was skipped",
	SkipUnnamed:     "catalog record has no name, so no path, and was skipped",
	SkipRecordCount: "catalog leaves hold fewer records than the B-tree header counts",
	SkipRevisit:     "catalog B-tree link names a node already walked",
	SkipBrokenLink:  "catalog leaf chain disagrees with the catalog index",
}

// wholeNode is [SkipLocation.Record] for a fault that concerns a whole node or
// its link rather than one of its records.
const wholeNode = -1

// leafParentHeight is the height of the index nodes whose children are leaves.
// Leaves are height 1 (TN1150, "Node Structure").
const leafParentHeight = 2

// indexedLeaf is a leaf as the catalog index names it.
type indexedLeaf struct {
	node uint32
	// low is the parent CNID of the index key that names the leaf, and high
	// that of the next leaf the index names: together they bracket the parents
	// of the leaf's records. high is 0 after the last leaf.
	low, high uint32
	namedBy   uint32 // the index node holding the pointer; 0 for a root that is a leaf
	namedSlot int    // the pointer's slot in namedBy
}

// chainFault is a bad link that ended the leaf chain. It is reported with the
// leaves the index recovers after it, and their bounds are not known until the
// chain has been walked.
type chainFault struct {
	node     uint32
	reason   SkipReason
	err      error
	low      uint32 // the last parent the chain reached, for a fault nothing follows
	reported bool
}

// catalogWalker is the state of one walk with options. Nothing in it outlives
// the walk or is shared with another, which is what keeps concurrent walks on
// one Volume apart.
type catalogWalker struct {
	v     *Volume
	ctx   context.Context
	opts  WalkOptions
	state *catalogWalkState

	// memo is set for the paths walk alone, which resolves paths and reports
	// unnamed records; the catalog walk hands records on as decoded.
	memo *pathMemo
	emit func(path string, rec CatalogRecord) error

	leaves        []indexedLeaf
	leafAt        map[uint32]int
	indexComplete bool

	visited  map[uint32]bool // leaves whose records have been handled
	viaChain map[uint32]bool // ... of those, the ones the leaf chain reached
	failed   map[uint32]bool // leaves that could not be read or used
	chainEnd *chainFault

	lastParent uint32 // the parent CNID of the last record key the walk parsed
	declared   uint64 // records the leaves walked say they hold
	nodeLost   bool   // a node-level loss, which makes the record count meaningless
}

func (v *Volume) walkCatalogWithOptions(ctx context.Context, opts WalkOptions, memo *pathMemo, emit func(string, CatalogRecord) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	state, err := v.newCatalogWalkState()
	if err != nil {
		return err
	}
	w := &catalogWalker{
		v: v, ctx: ctx, opts: opts, state: state, memo: memo, emit: emit,
		leafAt:   make(map[uint32]int),
		visited:  make(map[uint32]bool),
		viaChain: make(map[uint32]bool),
		failed:   make(map[uint32]bool),
	}
	return endWalk(w.run())
}

// run walks the catalog in four steps. The index is read first, so that its
// faults are known before any record is delivered. The leaf chain is then
// followed as the old walks follow it, which keeps a sound volume's output in
// the same order. Leaves the index names that the chain did not reach are
// read next. Last, the record count is checked against the header.
func (w *catalogWalker) run() error {
	hdr := w.state.header
	if hdr.RootNode != 0 || hdr.FirstLeafNode != 0 {
		if err := w.enumerateIndex(); err != nil {
			return err
		}
		if err := w.followChain(); err != nil {
			return err
		}
		if err := w.recoverMissedLeaves(); err != nil {
			return err
		}
	}
	return w.checkCount()
}

// skip reports one fault: as a failure for a loss under StopOnReadError, to
// OnSkip otherwise, and to the Volume's anomalies when nobody is listening.
func (w *catalogWalker) skip(path string, at SkipLocation, reason SkipReason, err error) error {
	if reason.isLoss() {
		if at.Index || at.Record == wholeNode {
			w.nodeLost = true
		}
		if w.opts.StopOnReadError {
			return &SkipError{Path: path, At: at, Reason: reason, Err: err}
		}
	}
	if w.opts.OnSkip != nil {
		return w.opts.OnSkip(path, at, reason, err)
	}
	w.v.noteAnomaly(anomalyOpCatalogWalk, int64(at.Node), skipAnomalyDetail[reason])
	return nil
}

// readFaultReason tells a node that is there but unusable from one that could
// not be read at all.
func readFaultReason(err error) SkipReason {
	if errors.Is(err, ErrInvalidBTreeNode) {
		return SkipBadNode
	}
	return SkipReadError
}

func errNodeType(node uint32, got int8, want string) error {
	return fmt.Errorf("libhfs: catalog node %d has type %d where %s belongs: %w", node, got, want, ErrInvalidBTreeNode)
}

// ---------------------------------------------------------------------------
// The index
// ---------------------------------------------------------------------------

// enumerateIndex lists the leaves the catalog index names, in key order.
func (w *catalogWalker) enumerateIndex() error {
	w.indexComplete = true
	hdr := w.state.header
	seen := map[uint32]bool{hdr.RootNode: true}
	levels := int(hdr.Depth) + btreeDepthSlack
	if err := w.enumerate(hdr.RootNode, int(hdr.Depth), levels, 0, 0, 0, wholeNode, seen); err != nil {
		return err
	}
	for i := range w.leaves {
		if i+1 < len(w.leaves) {
			w.leaves[i].high = w.leaves[i+1].low
		}
	}
	return nil
}

// indexLoss reports a fault that leaves the list of leaves incomplete.
func (w *catalogWalker) indexLoss(at SkipLocation, reason SkipReason, err error) error {
	w.indexComplete = false
	at.Index = true
	return w.skip("", at, reason, err)
}

// enumerate lists the leaves beneath index node num, which the index node by
// names in slot. height is num's height as its parent implies it; the node's
// own Height wins when it records one.
//
// Children of a height-2 node are leaves and are not read here: the chain or
// the recovery pass reads them once. Below that, a child that turns out to be
// a leaf is taken as one, so a height that overstates the tree costs reads
// rather than leaves.
func (w *catalogWalker) enumerate(num uint32, height, levelsLeft int, low, high, by uint32, slot int, seen map[uint32]bool) error {
	at := SkipLocation{Node: num, Record: wholeNode, ParentLow: low, ParentHigh: high}
	if levelsLeft <= 0 {
		return w.indexLoss(at, SkipBadNode, fmt.Errorf("libhfs: catalog index is deeper than its depth of %d allows: %w",
			w.state.header.Depth, ErrInvalidBTreeNode))
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}

	buf, desc, err := w.state.readNode(num)
	if err != nil {
		return w.indexLoss(at, readFaultReason(err), err)
	}
	switch desc.Type {
	case btreeNodeTypeLeaf:
		return w.addLeaf(num, low, by, slot)
	case btreeNodeTypeIdx:
	default:
		return w.indexLoss(at, SkipBadNode, errNodeType(num, desc.Type, "an index node"))
	}
	if desc.Height != 0 {
		height = int(desc.Height)
	}

	children, err := w.indexChildren(num, buf, desc, low, high)
	if err != nil {
		return err
	}
	for _, c := range children {
		if height <= leafParentHeight {
			if err := w.addLeaf(c.node, c.low, num, c.slot); err != nil {
				return err
			}
			continue
		}
		if seen[c.node] {
			if err := w.skip("", SkipLocation{Node: num, Index: true, Record: c.slot, ParentLow: c.low, ParentHigh: c.high},
				SkipRevisit, fmt.Errorf("libhfs: catalog index node %d names node %d a second time: %w", num, c.node, ErrCorrupt)); err != nil {
				return err
			}
			continue
		}
		seen[c.node] = true
		if err := w.enumerate(c.node, height-1, levelsLeft-1, c.low, c.high, num, c.slot, seen); err != nil {
			return err
		}
	}
	return nil
}

// indexChild is one pointer of an index node.
type indexChild struct {
	slot      int
	node      uint32
	low, high uint32
}

// slotFault is a record slot that could not be used, and why.
type slotFault struct {
	slot int
	err  error
}

// indexChildren parses the pointers of one index node, reporting each slot it
// cannot use. The children come back in slot order, which is key order.
func (w *catalogWalker) indexChildren(num uint32, buf []byte, desc BTreeNodeDescriptor, low, high uint32) ([]indexChild, error) {
	slots, dropped, err := nodeRecordSlots(buf, desc)
	if err != nil {
		return nil, w.indexLoss(SkipLocation{Node: num, Record: wholeNode, ParentLow: low, ParentHigh: high}, SkipBadNode, err)
	}

	faults := droppedSlotFaults(num, dropped)
	var children []indexChild
	for _, s := range slots {
		key, consumed, err := parseCatalogKeyForKind(w.v.kind, s.raw)
		if err == nil && consumed+nodeChildPointerSize > len(s.raw) {
			err = fmt.Errorf("libhfs: catalog index node %d record %d has no child pointer: %w", num, s.slot, ErrInvalidBTreeNode)
		}
		if err != nil {
			faults = append(faults, slotFault{s.slot, err})
			continue
		}
		child := be32(s.raw[consumed : consumed+nodeChildPointerSize])
		if child == 0 || child >= w.state.header.TotalNodes {
			faults = append(faults, slotFault{s.slot, fmt.Errorf(
				"libhfs: catalog index node %d record %d points at node %d, outside the tree: %w",
				num, s.slot, child, ErrInvalidBTreeNode)})
			continue
		}
		children = append(children, indexChild{slot: s.slot, node: child, low: key.ParentCNID})
	}

	sort.Slice(children, func(a, b int) bool { return children[a].slot < children[b].slot })
	for i := range children {
		children[i].high = high
		if i+1 < len(children) {
			children[i].high = children[i+1].low
		}
	}

	parents := make([]slotParent, len(children))
	for i, c := range children {
		parents[i] = slotParent{c.slot, c.low}
	}
	sort.Slice(faults, func(a, b int) bool { return faults[a].slot < faults[b].slot })
	for _, f := range faults {
		lo, hi := neighbourParents(parents, f.slot, low, high)
		at := SkipLocation{Node: num, Record: f.slot, ParentLow: lo, ParentHigh: hi}
		if err := w.indexLoss(at, SkipBadRecord, f.err); err != nil {
			return nil, err
		}
	}
	return children, nil
}

// addLeaf records a leaf the index names. A leaf named twice is walked once.
func (w *catalogWalker) addLeaf(node, low, by uint32, slot int) error {
	if _, dup := w.leafAt[node]; dup {
		return w.skip("", SkipLocation{Node: by, Index: true, Record: slot, ParentLow: low, ParentHigh: low},
			SkipRevisit, fmt.Errorf("libhfs: catalog index names leaf %d a second time: %w", node, ErrCorrupt))
	}
	w.leafAt[node] = len(w.leaves)
	w.leaves = append(w.leaves, indexedLeaf{node: node, low: low, namedBy: by, namedSlot: slot})
	return nil
}

// leafBounds bracket the parents of a leaf's records: from the index when it
// names the leaf, and from where the walk has got to when it does not.
func (w *catalogWalker) leafBounds(node uint32) (uint32, uint32) {
	if i, ok := w.leafAt[node]; ok {
		return w.leaves[i].low, w.leaves[i].high
	}
	return w.lastParent, 0
}

// ---------------------------------------------------------------------------
// The leaf chain and recovery through the index
// ---------------------------------------------------------------------------

// followChain walks the leaves in ForwardLink order from the header's first
// leaf. It stops at the first link it cannot follow; recoverMissedLeaves then
// reads whatever the index names beyond it.
func (w *catalogWalker) followChain() error {
	prev, n := uint32(0), w.state.header.FirstLeafNode
	for n != 0 {
		if w.visited[n] {
			w.chainEnd = &chainFault{node: prev, reason: SkipRevisit, low: w.lastParent,
				err: fmt.Errorf("libhfs: catalog leaf chain links node %d back to node %d: %w", prev, n, ErrCorrupt)}
			return nil
		}
		if err := w.ctx.Err(); err != nil {
			return err
		}

		buf, desc, err := w.readLeaf(n)
		if err != nil {
			// A leaf the index names is lost. Any other node is a link that
			// should not have been followed, unless the index is too damaged
			// to say which it is.
			if _, named := w.leafAt[n]; named || !w.indexComplete {
				return w.loseLeaf(n, err)
			}
			w.chainEnd = &chainFault{node: prev, reason: SkipBrokenLink, low: w.lastParent,
				err: fmt.Errorf("libhfs: catalog leaf chain links node %d to node %d, which is not a leaf the index names (%v): %w",
					prev, n, err, ErrCorrupt)}
			return nil
		}
		w.viaChain[n] = true
		if err := w.processLeaf(n, buf, desc); err != nil {
			return err
		}
		prev, n = n, desc.ForwardLink
	}
	return nil
}

// readLeaf reads a node that must be a leaf.
func (w *catalogWalker) readLeaf(n uint32) ([]byte, BTreeNodeDescriptor, error) {
	buf, desc, err := w.state.readNode(n)
	if err != nil {
		return nil, desc, err
	}
	if desc.Type != btreeNodeTypeLeaf {
		return nil, desc, errNodeType(n, desc.Type, "a leaf")
	}
	return buf, desc, nil
}

func (w *catalogWalker) loseLeaf(n uint32, err error) error {
	w.failed[n] = true
	lo, hi := w.leafBounds(n)
	return w.skip("", SkipLocation{Node: n, Record: wholeNode, ParentLow: lo, ParentHigh: hi}, readFaultReason(err), err)
}

// recoverMissedLeaves reads every leaf the index names that the chain did not
// reach, in index order. A leaf the node map marks free is not read: the chain
// skipping it and the map agree that its records are not live, and only the
// index disagrees.
func (w *catalogWalker) recoverMissedLeaves() error {
	allocated := w.nodeMap()
	missed := func(i int) bool {
		n := w.leaves[i].node
		return !w.visited[n] && !w.failed[n]
	}

	pred := -1 // the last leaf, in index order, the walk has dealt with
	for i := 0; i < len(w.leaves); {
		l := w.leaves[i]
		if !missed(i) {
			pred, i = i, i+1
			continue
		}
		if !allocated(l.node) {
			at := SkipLocation{Node: l.namedBy, Index: true, Record: l.namedSlot, ParentLow: l.low, ParentHigh: l.high}
			if err := w.skip("", at, SkipBrokenLink, fmt.Errorf(
				"libhfs: catalog index names node %d as a leaf, but the B-tree node map marks it free: %w",
				l.node, ErrCorrupt)); err != nil {
				return err
			}
			i++
			continue
		}

		end := i
		for end < len(w.leaves) && missed(end) && allocated(w.leaves[end].node) {
			end++
		}
		if err := w.reportMissedRun(pred, i, end); err != nil {
			return err
		}
		for k := i; k < end; k++ {
			if err := w.recoverLeaf(w.leaves[k]); err != nil {
				return err
			}
		}
		pred, i = end-1, end
	}
	return w.reportChainEnd()
}

// reportMissedRun reports the link that should have led to leaves[i:end]: the
// one leaving the leaf before them, or the header's first-leaf link when they
// start the tree. A loss already reported at that leaf covers the run, and so
// does a run before it that was itself recovered.
func (w *catalogWalker) reportMissedRun(pred, i, end int) error {
	var node uint32
	if pred >= 0 {
		node = w.leaves[pred].node
		if !w.viaChain[node] {
			return nil
		}
	}
	low, high := w.leaves[i].low, uint32(0)
	if end < len(w.leaves) {
		high = w.leaves[end].low
	}

	reason := SkipBrokenLink
	err := fmt.Errorf("libhfs: catalog leaf chain does not reach leaves %d to %d, which the index names: %w",
		w.leaves[i].node, w.leaves[end-1].node, ErrCorrupt)
	if c := w.chainEnd; c != nil && !c.reported && c.node == node {
		reason, err, c.reported = c.reason, c.err, true
	}
	return w.skip("", SkipLocation{Node: node, Record: wholeNode, ParentLow: low, ParentHigh: high}, reason, err)
}

// reportChainEnd reports a bad final link that no recovered leaf followed.
func (w *catalogWalker) reportChainEnd() error {
	c := w.chainEnd
	if c == nil || c.reported {
		return nil
	}
	c.reported = true
	return w.skip("", SkipLocation{Node: c.node, Record: wholeNode, ParentLow: c.low}, c.reason, c.err)
}

func (w *catalogWalker) recoverLeaf(l indexedLeaf) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	buf, desc, err := w.readLeaf(l.node)
	if err != nil {
		return w.loseLeaf(l.node, err)
	}
	return w.processLeaf(l.node, buf, desc)
}

// nodeMap returns whether the catalog's node map marks a node allocated. It is
// read once, and only if the walk needs it. A node beyond what the map covers,
// or any node when there is no readable map, counts as allocated: delivering a
// stale leaf is a smaller error than hiding a live one.
func (w *catalogWalker) nodeMap() func(uint32) bool {
	var bitmap []byte
	loaded := false
	return func(n uint32) bool {
		if !loaded {
			bitmap, _ = w.v.readNodeBitmap(w.state.header, w.state.nodeAt)
			loaded = true
		}
		i := int(n / 8)
		if i >= len(bitmap) {
			return true
		}
		return bitmap[i]&(1<<(7-n%8)) != 0
	}
}

// ---------------------------------------------------------------------------
// Records
// ---------------------------------------------------------------------------

// leafEntry is one record of a leaf whose key parsed.
type leafEntry struct {
	slot    int
	key     CatalogKey
	payload []byte
}

// slotParent is a parsed key's parent CNID and the slot it sits in.
type slotParent struct {
	slot   int
	parent uint32
}

// processLeaf checks every record of a leaf, reports what it cannot deliver,
// and only then delivers the rest, so that a strict walk stopping in this leaf
// has delivered none of it.
func (w *catalogWalker) processLeaf(n uint32, buf []byte, desc BTreeNodeDescriptor) error {
	w.visited[n] = true
	w.declared += uint64(desc.NumRecords)
	low, high := w.leafBounds(n)

	slots, dropped, err := nodeRecordSlots(buf, desc)
	if err != nil {
		return w.skip("", SkipLocation{Node: n, Record: wholeNode, ParentLow: low, ParentHigh: high}, SkipBadNode, err)
	}

	faults := droppedSlotFaults(n, dropped)
	entries := make([]leafEntry, 0, len(slots))
	for _, s := range slots {
		key, consumed, err := parseCatalogKeyForKind(w.v.kind, s.raw)
		if err != nil {
			faults = append(faults, slotFault{s.slot, err})
			continue
		}
		entries = append(entries, leafEntry{slot: s.slot, key: key, payload: s.raw[consumed:]})
	}

	parents := make([]slotParent, len(entries))
	for i, e := range entries {
		parents[i] = slotParent{e.slot, e.key.ParentCNID}
	}
	sort.Slice(faults, func(a, b int) bool { return faults[a].slot < faults[b].slot })
	for _, f := range faults {
		lo, hi := neighbourParents(parents, f.slot, low, high)
		if err := w.skip("", SkipLocation{Node: n, Record: f.slot, ParentLow: lo, ParentHigh: hi}, SkipBadRecord, f.err); err != nil {
			return err
		}
	}

	ready := make([]CatalogRecord, 0, len(entries))
	for _, e := range entries {
		rec, err := w.v.decodeCatalogRecord(e.key, e.payload)
		if err != nil {
			name := w.keyName(e.key)
			at := SkipLocation{Node: n, Record: e.slot, Name: name, ParentLow: e.key.ParentCNID, ParentHigh: e.key.ParentCNID}
			if err := w.skip(w.pathOf(e.key.ParentCNID, name), at, SkipDecodeError, err); err != nil {
				return err
			}
			continue
		}
		if w.memo != nil && rec.CNID != rootFolderCNID && rec.Name == "" &&
			(rec.Type == CatalogRecordFolder || rec.Type == CatalogRecordFile) {
			at := SkipLocation{Node: n, Record: e.slot, CNID: rec.CNID, ParentLow: e.key.ParentCNID, ParentHigh: e.key.ParentCNID}
			if err := w.skip("", at, SkipUnnamed, fmt.Errorf("libhfs: catalog record for CNID %d has no name: %w",
				rec.CNID, ErrCorrupt)); err != nil {
				return err
			}
			continue
		}
		ready = append(ready, rec)
	}
	if len(entries) > 0 {
		w.lastParent = entries[len(entries)-1].key.ParentCNID
	}

	for _, rec := range ready {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.deliver(rec); err != nil {
			return err
		}
	}
	return nil
}

func (w *catalogWalker) deliver(rec CatalogRecord) error {
	if w.memo == nil {
		return w.emit("", rec)
	}
	path, ok := w.v.placeRecord(rec, w.memo)
	if !ok {
		return nil
	}
	return w.emit(path, rec)
}

// pathOf is the path a record would have had, for reporting one that could not
// be delivered. It is "" for the catalog walk, which resolves no paths.
func (w *catalogWalker) pathOf(parent uint32, name string) string {
	if w.memo == nil || name == "" {
		return ""
	}
	base, ok := w.v.dirPath(parent, w.memo)
	if !ok {
		return ""
	}
	return base + "/" + name
}

// keyName decodes a key's name the way the record's own decoder would.
func (w *catalogWalker) keyName(k CatalogKey) string {
	if w.v.kind == KindHFS {
		return w.v.decodeHFSName(k.NameBytes)
	}
	return k.NameString()
}

// checkCount compares the records the leaves declare with the header's count.
// It runs only when no node was lost: a lost node's records are already
// reported, and its count would only be reported again.
func (w *catalogWalker) checkCount() error {
	want := uint64(w.state.header.LeafRecords)
	if w.nodeLost || w.declared >= want {
		return nil
	}
	return w.skip("", SkipLocation{Node: 0, Record: wholeNode}, SkipRecordCount, fmt.Errorf(
		"libhfs: catalog B-tree header counts %d leaf records, the leaves walked declare %d: %w",
		want, w.declared, ErrCorrupt))
}

func droppedSlotFaults(node uint32, dropped []int) []slotFault {
	faults := make([]slotFault, 0, len(dropped))
	for _, s := range dropped {
		faults = append(faults, slotFault{s, fmt.Errorf(
			"libhfs: catalog node %d record %d: offset lies outside the node's records or repeats another's: %w",
			node, s, ErrInvalidBTreeNode)})
	}
	return faults
}

// neighbourParents brackets the parent of a lost record between the parsed
// keys on either side of its slot, falling back to the node's own bounds.
func neighbourParents(parsed []slotParent, slot int, low, high uint32) (uint32, uint32) {
	prevSlot, nextSlot := -1, -1
	for _, p := range parsed {
		if p.slot < slot && p.slot > prevSlot {
			prevSlot, low = p.slot, p.parent
		}
		if p.slot > slot && (nextSlot < 0 || p.slot < nextSlot) {
			nextSlot, high = p.slot, p.parent
		}
	}
	return low, high
}
