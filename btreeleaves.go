package libhfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// This file reads every leaf of one B-tree and reports, through a skipper,
// everything it could not read. It serves the catalog, extents and attributes
// trees alike: they share one node format and differ only in their keys.
//
// A walk runs in four steps. The index is read first, so that its faults are
// known before any record is delivered. The leaf chain is then followed in
// ForwardLink order, which on a sound tree is key order. Leaves the index names
// that the chain did not reach are read next. Last, the records the leaves
// declare are checked against the count in the header.

// wholeNode is [SkipLocation.Record] for a fault that concerns a whole node or
// its link rather than one of its records.
const wholeNode = -1

// leafParentHeight is the height of the index nodes whose children are leaves.
// Leaves are height 1 (TN1150, "Node Structure").
const leafParentHeight = 2

// leafRecord is one record of a leaf whose key parsed.
type leafRecord[K any] struct {
	slot int
	key  K
	// lead is the key's leading CNID: the parent in the catalog, the owning
	// file in the extents and attributes trees. Keys sort on it first, which
	// is what lets a lost slot or node be bracketed by its neighbours' leads.
	lead    uint32
	payload []byte
}

// leadKeyParser parses one record's key, reporting its leading CNID and how
// many bytes it occupies.
type leadKeyParser[K any] func(raw []byte) (key K, lead uint32, consumed int, err error)

// leafVisitor handles the parsed records of one leaf, in on-disk order. Faults
// in the node and its slots have already been reported; what the records hold
// is the visitor's to check and report.
type leafVisitor[K any] func(node uint32, recs []leafRecord[K]) error

// indexedLeaf is a leaf as the index names it.
type indexedLeaf struct {
	node uint32
	// low is the lead CNID of the index key that names the leaf, and high that
	// of the next leaf the index names: together they bracket the leads of the
	// leaf's records. high is 0 after the last leaf.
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
	low      uint32 // the last lead the chain reached, for a fault nothing follows
	reported bool
}

// leafSource is the state of one read of one tree's leaves. Nothing in it
// outlives the read or is shared with another.
type leafSource[K any] struct {
	v      *Volume
	tree   BTree
	ctx    context.Context
	sk     *skipper
	header BTreeHeaderRecord
	nodeAt func(uint32, []byte) error
	parse  leadKeyParser[K]
	visit  leafVisitor[K]

	// onLeaf, when set, is handed each leaf whose records went to visit, after
	// them, with the node itself: carving reads the node's slack.
	onLeaf func(n uint32, buf []byte, desc BTreeNodeDescriptor) error

	leaves        []indexedLeaf
	leafAt        map[uint32]int
	indexComplete bool

	visited  map[uint32]bool // leaves whose records have been handled
	viaChain map[uint32]bool // ... of those, the ones the leaf chain reached
	failed   map[uint32]bool // leaves that could not be read or used
	chainEnd *chainFault

	lastLead uint32 // the lead of the last record key the read parsed
	declared uint64 // records the leaves read say they hold
	nodeLost bool   // a node-level loss, which makes the record count meaningless

	// The node map, read the first time the walk must tell a free leaf from a
	// live one. mapUnusable is set once a fault in it has been reported, after
	// which every node counts as allocated; shortReported once a node past its
	// end has been.
	bitmap        nodeBitmap
	mapRead       bool
	mapUnusable   bool
	shortReported bool
}

func newLeafSource[K any](v *Volume, ctx context.Context, sk *skipper, tree BTree, hdr BTreeHeaderRecord,
	nodeAt func(uint32, []byte) error, parse leadKeyParser[K]) *leafSource[K] {
	if ctx == nil {
		ctx = context.Background()
	}
	return &leafSource[K]{
		v: v, tree: tree, ctx: ctx, sk: sk, header: hdr, nodeAt: nodeAt, parse: parse,
		leafAt:   make(map[uint32]int),
		visited:  make(map[uint32]bool),
		viaChain: make(map[uint32]bool),
		failed:   make(map[uint32]bool),
	}
}

// catalogLeaves is a leafSource over the catalog. A header that cannot be read
// is returned as an error: there is nothing to walk from.
func (v *Volume) catalogLeaves(ctx context.Context, sk *skipper) (*leafSource[CatalogKey], error) {
	hdr, err := v.CatalogBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, &ParseError{Op: "walk_catalog_btree", Offset: 0, Err: ErrInvalidBTreeNode}
	}
	nodeAt, err := v.treeNodeReader(catalogFileCNID, v.header.CatalogFile, hdr.NodeSize, sk)
	if err != nil {
		return nil, err
	}
	return newLeafSource(v, ctx, sk, CatalogBTree, hdr, nodeAt, func(raw []byte) (CatalogKey, uint32, int, error) {
		k, n, err := parseCatalogKeyForKind(v.kind, raw)
		return k, k.ParentCNID, n, err
	}), nil
}

// extentsLeaves is a leafSource over the extents overflow file.
func (v *Volume) extentsLeaves(ctx context.Context, sk *skipper) (*leafSource[ExtentsKey], error) {
	hdr, err := v.ExtentsBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, &ParseError{Op: "walk_extents_btree", Offset: 0, Err: ErrInvalidBTreeNode}
	}
	nodeAt, err := v.treeNodeReader(extentsFileCNID, v.header.ExtentsFile, hdr.NodeSize, sk)
	if err != nil {
		return nil, err
	}
	return newLeafSource(v, ctx, sk, ExtentsBTree, hdr, nodeAt, func(raw []byte) (ExtentsKey, uint32, int, error) {
		k, n, err := parseExtentsKeyForKind(v.kind, raw)
		return k, k.FileID, n, err
	}), nil
}

// attributesLeaves is a leafSource over the attributes file. The caller checks
// that the volume has one.
func (v *Volume) attributesLeaves(ctx context.Context, sk *skipper) (*leafSource[attributesKey], error) {
	hdr, err := v.AttributesBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, &ParseError{Op: "walk_attributes_btree", Offset: 0, Err: ErrInvalidBTreeNode}
	}
	nodeAt, err := v.treeNodeReader(attributesFileCNID, v.header.AttributesFile, hdr.NodeSize, sk)
	if err != nil {
		return nil, err
	}
	return newLeafSource(v, ctx, sk, AttributesBTree, hdr, nodeAt, func(raw []byte) (attributesKey, uint32, int, error) {
		k, n, err := parseAttributesKey(raw)
		return k, k.FileID, n, err
	}), nil
}

// run reads every leaf and hands its records to visit.
func (s *leafSource[K]) run(visit leafVisitor[K]) error {
	s.visit = visit
	if s.header.RootNode != 0 || s.header.FirstLeafNode != 0 {
		if err := s.enumerateIndex(); err != nil {
			return err
		}
		if err := s.followChain(); err != nil {
			return err
		}
		if err := s.recoverMissedLeaves(); err != nil {
			return err
		}
	}
	return s.checkCount()
}

// skip reports a fault in this tree. A loss of a whole node, or anywhere in
// the index, makes the record count meaningless, because the count would only
// report again what was already reported.
func (s *leafSource[K]) skip(at SkipLocation, reason SkipReason, err error) error {
	at.Tree = s.tree
	if reason.isLoss() && (at.Index || at.Record == wholeNode) {
		s.nodeLost = true
	}
	return s.sk.skip("", at, reason, err)
}

// readFaultReason tells a node that is there but unusable from one that could
// not be read at all.
func readFaultReason(err error) SkipReason {
	if errors.Is(err, ErrInvalidBTreeNode) {
		return SkipBadNode
	}
	return SkipReadError
}

func (s *leafSource[K]) errNodeType(node uint32, got int8, want string) error {
	return fmt.Errorf("libhfs: %s node %d has type %d where %s belongs: %w", s.tree, node, got, want, ErrInvalidBTreeNode)
}

// readNode reads one node of this tree. A node number outside the tree is an
// unusable node rather than an unreadable one.
func (s *leafSource[K]) readNode(n uint32) ([]byte, BTreeNodeDescriptor, error) {
	return readTreeNode(s.header, s.nodeAt, n)
}

func readTreeNode(hdr BTreeHeaderRecord, nodeAt func(uint32, []byte) error, n uint32) ([]byte, BTreeNodeDescriptor, error) {
	if n >= hdr.TotalNodes {
		return nil, BTreeNodeDescriptor{}, &ParseError{Op: "read_btree_node", Offset: int64(n), Err: ErrInvalidBTreeNode}
	}
	buf := make([]byte, hdr.NodeSize)
	if err := nodeAt(n, buf); err != nil {
		return nil, BTreeNodeDescriptor{}, err
	}
	desc, err := parseBTreeNodeDescriptor(buf)
	if err != nil {
		return nil, BTreeNodeDescriptor{}, err
	}
	return buf, desc, nil
}

// ---------------------------------------------------------------------------
// The index
// ---------------------------------------------------------------------------

// enumerateIndex lists the leaves the index names, in key order.
func (s *leafSource[K]) enumerateIndex() error {
	s.indexComplete = true
	hdr := s.header
	seen := map[uint32]bool{hdr.RootNode: true}
	levels := int(hdr.Depth) + btreeDepthSlack
	if err := s.enumerate(hdr.RootNode, int(hdr.Depth), levels, 0, 0, 0, wholeNode, seen); err != nil {
		return err
	}
	for i := range s.leaves {
		if i+1 < len(s.leaves) {
			s.leaves[i].high = s.leaves[i+1].low
		}
	}
	return nil
}

// indexLoss reports a fault that leaves the list of leaves incomplete.
func (s *leafSource[K]) indexLoss(at SkipLocation, reason SkipReason, err error) error {
	s.indexComplete = false
	at.Index = true
	return s.skip(at, reason, err)
}

// enumerate lists the leaves beneath index node num, which the index node by
// names in slot. height is num's height as its parent implies it; the node's
// own Height wins when it records one.
//
// Children of a height-2 node are leaves and are not read here: the chain or
// the recovery pass reads them once. Below that, a child that turns out to be
// a leaf is taken as one, so a height that overstates the tree costs reads
// rather than leaves.
func (s *leafSource[K]) enumerate(num uint32, height, levelsLeft int, low, high, by uint32, slot int, seen map[uint32]bool) error {
	at := SkipLocation{Node: num, Record: wholeNode, ParentLow: low, ParentHigh: high}
	if levelsLeft <= 0 {
		return s.indexLoss(at, SkipBadNode, fmt.Errorf("libhfs: %s index is deeper than its depth of %d allows: %w",
			s.tree, s.header.Depth, ErrInvalidBTreeNode))
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}

	buf, desc, err := s.readNode(num)
	if err != nil {
		return s.indexLoss(at, readFaultReason(err), err)
	}
	switch desc.Type {
	case btreeNodeTypeLeaf:
		return s.addLeaf(num, low, by, slot)
	case btreeNodeTypeIdx:
	default:
		return s.indexLoss(at, SkipBadNode, s.errNodeType(num, desc.Type, "an index node"))
	}
	if desc.Height != 0 {
		height = int(desc.Height)
	}

	children, err := s.indexChildren(num, buf, desc, low, high)
	if err != nil {
		return err
	}
	for _, c := range children {
		if height <= leafParentHeight {
			if err := s.addLeaf(c.node, c.low, num, c.slot); err != nil {
				return err
			}
			continue
		}
		if seen[c.node] {
			if err := s.skip(SkipLocation{Node: num, Index: true, Record: c.slot, ParentLow: c.low, ParentHigh: c.high},
				SkipRevisit, fmt.Errorf("libhfs: %s index node %d names node %d a second time: %w", s.tree, num, c.node, ErrCorrupt)); err != nil {
				return err
			}
			continue
		}
		seen[c.node] = true
		if err := s.enumerate(c.node, height-1, levelsLeft-1, c.low, c.high, num, c.slot, seen); err != nil {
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

// slotParent is a parsed key's lead CNID and the slot it sits in.
type slotParent struct {
	slot   int
	parent uint32
}

// indexChildren parses the pointers of one index node, reporting each slot it
// cannot use. The children come back in slot order, which is key order.
func (s *leafSource[K]) indexChildren(num uint32, buf []byte, desc BTreeNodeDescriptor, low, high uint32) ([]indexChild, error) {
	slots, dropped, err := nodeRecordSlots(buf, desc)
	if err != nil {
		return nil, s.indexLoss(SkipLocation{Node: num, Record: wholeNode, ParentLow: low, ParentHigh: high}, SkipBadNode, err)
	}

	faults := s.droppedSlotFaults(num, dropped)
	var children []indexChild
	for _, sl := range slots {
		_, lead, consumed, err := s.parse(sl.raw)
		if err == nil && consumed+nodeChildPointerSize > len(sl.raw) {
			err = fmt.Errorf("libhfs: %s index node %d record %d has no child pointer: %w", s.tree, num, sl.slot, ErrInvalidBTreeNode)
		}
		if err != nil {
			faults = append(faults, slotFault{sl.slot, err})
			continue
		}
		child := be32(sl.raw[consumed : consumed+nodeChildPointerSize])
		if child == 0 || child >= s.header.TotalNodes {
			faults = append(faults, slotFault{sl.slot, fmt.Errorf(
				"libhfs: %s index node %d record %d points at node %d, outside the tree: %w",
				s.tree, num, sl.slot, child, ErrInvalidBTreeNode)})
			continue
		}
		children = append(children, indexChild{slot: sl.slot, node: child, low: lead})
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
		if err := s.indexLoss(at, SkipBadRecord, f.err); err != nil {
			return nil, err
		}
	}
	return children, nil
}

// addLeaf records a leaf the index names. A leaf named twice is read once.
func (s *leafSource[K]) addLeaf(node, low, by uint32, slot int) error {
	if _, dup := s.leafAt[node]; dup {
		return s.skip(SkipLocation{Node: by, Index: true, Record: slot, ParentLow: low, ParentHigh: low},
			SkipRevisit, fmt.Errorf("libhfs: %s index names leaf %d a second time: %w", s.tree, node, ErrCorrupt))
	}
	s.leafAt[node] = len(s.leaves)
	s.leaves = append(s.leaves, indexedLeaf{node: node, low: low, namedBy: by, namedSlot: slot})
	return nil
}

// leafBounds bracket the leads of a leaf's records: from the index when it
// names the leaf, and from where the read has got to when it does not.
func (s *leafSource[K]) leafBounds(node uint32) (uint32, uint32) {
	if i, ok := s.leafAt[node]; ok {
		return s.leaves[i].low, s.leaves[i].high
	}
	return s.lastLead, 0
}

// ---------------------------------------------------------------------------
// The leaf chain and recovery through the index
// ---------------------------------------------------------------------------

// followChain reads the leaves in ForwardLink order from the header's first
// leaf. It stops at the first link it cannot follow; recoverMissedLeaves then
// reads whatever the index names beyond it.
func (s *leafSource[K]) followChain() error {
	prev, n := uint32(0), s.header.FirstLeafNode
	for n != 0 {
		if s.visited[n] {
			s.chainEnd = &chainFault{node: prev, reason: SkipRevisit, low: s.lastLead,
				err: fmt.Errorf("libhfs: %s leaf chain links node %d back to node %d: %w", s.tree, prev, n, ErrCorrupt)}
			return nil
		}
		if err := s.ctx.Err(); err != nil {
			return err
		}

		buf, desc, err := s.readLeaf(n)
		if err != nil {
			// A leaf the index names is lost. Any other node is a link that
			// should not have been followed, unless the index is too damaged
			// to say which it is.
			if _, named := s.leafAt[n]; named || !s.indexComplete {
				return s.loseLeaf(n, err)
			}
			s.chainEnd = &chainFault{node: prev, reason: SkipBrokenLink, low: s.lastLead,
				err: fmt.Errorf("libhfs: %s leaf chain links node %d to node %d, which is not a leaf the index names (%v): %w",
					s.tree, prev, n, err, ErrCorrupt)}
			return nil
		}
		if _, named := s.leafAt[n]; !named && s.indexComplete {
			// A readable leaf that a whole index does not name is a stale
			// leaf the chain should not reach. The node map decides whether
			// its records are live: a free one ends the chain here and the
			// index recovers the rest, a live one is delivered.
			live, err := s.allocated(n)
			if err != nil {
				return err
			}
			if !live {
				s.chainEnd = &chainFault{node: prev, reason: SkipBrokenLink, low: s.lastLead,
					err: fmt.Errorf("libhfs: %s leaf chain links node %d to node %d, a leaf the index does not name and the node map marks free: %w",
						s.tree, prev, n, ErrCorrupt)}
				return nil
			}
			if err := s.skip(SkipLocation{Node: prev, Record: wholeNode, ParentLow: s.lastLead}, SkipBrokenLink,
				fmt.Errorf("libhfs: %s leaf chain links node %d to node %d, a leaf the index does not name: %w",
					s.tree, prev, n, ErrCorrupt)); err != nil {
				return err
			}
		}
		s.viaChain[n] = true
		if err := s.processLeaf(n, buf, desc); err != nil {
			return err
		}
		prev, n = n, desc.ForwardLink
	}
	return nil
}

// readLeaf reads a node that must be a leaf.
func (s *leafSource[K]) readLeaf(n uint32) ([]byte, BTreeNodeDescriptor, error) {
	buf, desc, err := s.readNode(n)
	if err != nil {
		return nil, desc, err
	}
	if desc.Type != btreeNodeTypeLeaf {
		return nil, desc, s.errNodeType(n, desc.Type, "a leaf")
	}
	return buf, desc, nil
}

func (s *leafSource[K]) loseLeaf(n uint32, err error) error {
	s.failed[n] = true
	lo, hi := s.leafBounds(n)
	return s.skip(SkipLocation{Node: n, Record: wholeNode, ParentLow: lo, ParentHigh: hi}, readFaultReason(err), err)
}

// recoverMissedLeaves reads every leaf the index names that the chain did not
// reach, in index order. A leaf the node map marks free is not read: the chain
// skipping it and the map agree that its records are not live, and only the
// index disagrees.
func (s *leafSource[K]) recoverMissedLeaves() error {
	missed := func(i int) bool {
		n := s.leaves[i].node
		return !s.visited[n] && !s.failed[n]
	}

	pred := -1 // the last leaf, in index order, the read has dealt with
	for i := 0; i < len(s.leaves); {
		l := s.leaves[i]
		if !missed(i) {
			pred, i = i, i+1
			continue
		}
		live, err := s.allocated(l.node)
		if err != nil {
			return err
		}
		if !live {
			at := SkipLocation{Node: l.namedBy, Index: true, Record: l.namedSlot, ParentLow: l.low, ParentHigh: l.high}
			if err := s.skip(at, SkipBrokenLink, fmt.Errorf(
				"libhfs: %s index names node %d as a leaf, but the B-tree node map marks it free: %w",
				s.tree, l.node, ErrCorrupt)); err != nil {
				return err
			}
			i++
			continue
		}

		end := i + 1
		for end < len(s.leaves) && missed(end) {
			live, err := s.allocated(s.leaves[end].node)
			if err != nil {
				return err
			}
			if !live {
				break
			}
			end++
		}
		if err := s.reportMissedRun(pred, i, end); err != nil {
			return err
		}
		for k := i; k < end; k++ {
			if err := s.recoverLeaf(s.leaves[k]); err != nil {
				return err
			}
		}
		pred, i = end-1, end
	}
	return s.reportChainEnd()
}

// reportMissedRun reports the link that should have led to leaves[i:end]: the
// one leaving the leaf before them, or the header's first-leaf link when they
// start the tree. A loss already reported at that leaf covers the run, and so
// does a run before it that was itself recovered.
func (s *leafSource[K]) reportMissedRun(pred, i, end int) error {
	var node uint32
	if pred >= 0 {
		node = s.leaves[pred].node
		if !s.viaChain[node] {
			return nil
		}
	}
	low, high := s.leaves[i].low, uint32(0)
	if end < len(s.leaves) {
		high = s.leaves[end].low
	}

	reason := SkipBrokenLink
	err := fmt.Errorf("libhfs: %s leaf chain does not reach leaves %d to %d, which the index names: %w",
		s.tree, s.leaves[i].node, s.leaves[end-1].node, ErrCorrupt)
	if c := s.chainEnd; c != nil && !c.reported && c.node == node {
		reason, err, c.reported = c.reason, c.err, true
	}
	return s.skip(SkipLocation{Node: node, Record: wholeNode, ParentLow: low, ParentHigh: high}, reason, err)
}

// reportChainEnd reports a bad final link that no recovered leaf followed.
func (s *leafSource[K]) reportChainEnd() error {
	c := s.chainEnd
	if c == nil || c.reported {
		return nil
	}
	c.reported = true
	return s.skip(SkipLocation{Node: c.node, Record: wholeNode, ParentLow: c.low}, c.reason, c.err)
}

func (s *leafSource[K]) recoverLeaf(l indexedLeaf) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	buf, desc, err := s.readLeaf(l.node)
	if err != nil {
		return s.loseLeaf(l.node, err)
	}
	return s.processLeaf(l.node, buf, desc)
}

// allocated returns whether the tree's node map marks a node allocated. The
// map is read once, and only if the walk needs it.
//
// A map that cannot be read, or that ends before the node, is reported once as
// a loss: the walk can then no longer tell a free leaf from a live one, so a
// strict walk stops. A lenient one goes on taking the node for allocated,
// because delivering a stale leaf is a smaller error than hiding a live one,
// and the report says which choice was made.
func (s *leafSource[K]) allocated(n uint32) (bool, error) {
	if !s.mapRead {
		s.mapRead = true
		m, err := readNodeBitmap(s.header, s.nodeAt)
		if err != nil {
			s.mapUnusable = true
			var se *SkipError
			if !errors.As(err, &se) {
				se = &SkipError{At: SkipLocation{Record: wholeNode}, Reason: SkipReadError, Err: err}
			}
			return true, s.skipMap(se.At, se.Reason, se.Err)
		}
		s.bitmap = m
	}
	if s.mapUnusable {
		return true, nil
	}
	if !s.bitmap.covers(n) {
		if s.shortReported {
			return true, nil
		}
		s.shortReported = true
		return true, s.skipMap(SkipLocation{Node: s.bitmap.last, Record: wholeNode}, SkipBadNode, fmt.Errorf(
			"libhfs: %s node map covers %d nodes and node %d lies past its end: %w",
			s.tree, len(s.bitmap.bits)*8, n, ErrInvalidBTreeNode))
	}
	return s.bitmap.allocated(n), nil
}

// mapCovers reports whether the node map says anything about node n: it has
// been read, was usable, and reaches that far. allocated(n) reads it first.
func (s *leafSource[K]) mapCovers(n uint32) bool {
	return s.mapRead && !s.mapUnusable && s.bitmap.covers(n)
}

// skipMap reports a fault in the node map. It goes straight to the skipper:
// a map fault loses no records by itself, so it leaves the record count
// meaningful.
func (s *leafSource[K]) skipMap(at SkipLocation, reason SkipReason, err error) error {
	at.Tree = s.tree
	return s.sk.skip("", at, reason, err)
}

// ---------------------------------------------------------------------------
// Records
// ---------------------------------------------------------------------------

// processLeaf checks every slot and key of a leaf, reports what it cannot use,
// and only then hands the rest to the visitor, so that a strict read stopping
// in this leaf has delivered none of it.
func (s *leafSource[K]) processLeaf(n uint32, buf []byte, desc BTreeNodeDescriptor) error {
	s.visited[n] = true
	s.declared += uint64(desc.NumRecords)
	low, high := s.leafBounds(n)

	slots, dropped, err := nodeRecordSlots(buf, desc)
	if err != nil {
		return s.skip(SkipLocation{Node: n, Record: wholeNode, ParentLow: low, ParentHigh: high}, SkipBadNode, err)
	}

	faults := s.droppedSlotFaults(n, dropped)
	recs := make([]leafRecord[K], 0, len(slots))
	for _, sl := range slots {
		key, lead, consumed, err := s.parse(sl.raw)
		if err == nil && consumed > len(sl.raw) {
			err = fmt.Errorf("libhfs: %s node %d record %d: key runs past the record: %w", s.tree, n, sl.slot, ErrInvalidBTreeKey)
		}
		if err != nil {
			faults = append(faults, slotFault{sl.slot, err})
			continue
		}
		recs = append(recs, leafRecord[K]{slot: sl.slot, key: key, lead: lead, payload: sl.raw[consumed:]})
	}

	parents := make([]slotParent, len(recs))
	for i, r := range recs {
		parents[i] = slotParent{r.slot, r.lead}
	}
	sort.Slice(faults, func(a, b int) bool { return faults[a].slot < faults[b].slot })
	for _, f := range faults {
		lo, hi := neighbourParents(parents, f.slot, low, high)
		if err := s.skip(SkipLocation{Node: n, Record: f.slot, ParentLow: lo, ParentHigh: hi}, SkipBadRecord, f.err); err != nil {
			return err
		}
	}
	if len(recs) > 0 {
		s.lastLead = recs[len(recs)-1].lead
	}
	if err := s.visit(n, recs); err != nil {
		return err
	}
	if s.onLeaf != nil {
		return s.onLeaf(n, buf, desc)
	}
	return nil
}

// checkCount compares the records the leaves declare with the header's count.
// It runs only when no node was lost: a lost node's records are already
// reported, and its count would only be reported again.
func (s *leafSource[K]) checkCount() error {
	want := uint64(s.header.LeafRecords)
	if s.nodeLost || s.declared >= want {
		return nil
	}
	return s.skip(SkipLocation{Node: 0, Record: wholeNode}, SkipRecordCount, fmt.Errorf(
		"libhfs: %s B-tree header counts %d leaf records, the leaves read declare %d: %w",
		s.tree, want, s.declared, ErrCorrupt))
}

func (s *leafSource[K]) droppedSlotFaults(node uint32, dropped []int) []slotFault {
	faults := make([]slotFault, 0, len(dropped))
	for _, d := range dropped {
		faults = append(faults, slotFault{d, fmt.Errorf(
			"libhfs: %s node %d record %d: offset lies outside the node's records or repeats another's: %w",
			s.tree, node, d, ErrInvalidBTreeNode)})
	}
	return faults
}

// neighbourParents brackets the lead of a lost record between the parsed keys
// on either side of its slot, falling back to the node's own bounds.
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
