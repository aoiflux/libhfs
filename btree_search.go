package libhfs

import (
	"context"
	"errors"
)

// errSearchDegraded reports that keyed descent could not complete because the
// tree structure did not permit it — an unreadable node, an unparseable key, a
// cycle, or a depth blowout. It is never returned to callers: every search
// entry point falls back to an exhaustive linear walk when it sees this, so a
// damaged tree yields a slower answer rather than a wrong one.
//
// Partial corruption is the normal case on forensic images. A search that
// gives up is worse than a slow search that succeeds.
var errSearchDegraded = errors.New("libhfs: btree search degraded")

// callbackError distinguishes an error raised by a caller's callback from one
// raised by the search machinery. Callback errors must propagate; search
// errors trigger the linear fallback.
type callbackError struct{ err error }

func (e *callbackError) Error() string { return e.err.Error() }
func (e *callbackError) Unwrap() error { return e.err }

// keyOps adapts one B-tree's key format to the generic descent.
type keyOps[K any] struct {
	// parse extracts a key from a raw record, reporting how many bytes it
	// occupies so the caller can locate the payload that follows.
	parse func(raw []byte) (K, int, error)
	// compare orders two keys, returning <0, 0 or >0.
	compare func(a, b K) int
	// lead is the CNID a key leads with: the parent in the catalog, the file in
	// the extents and attributes trees. Keys ascend by it on every volume,
	// whatever order the volume gives names, so it is what a check on keys a
	// search did not ask for compares.
	lead func(k K) uint32
}

// btreeSearcher performs ordered descent over one B-tree.
type btreeSearcher[K any] struct {
	vol    *Volume
	tree   uint8
	header BTreeHeaderRecord
	ops    keyOps[K]
	// nodeAt reads node nodeNum into dst. It is supplied per tree because the
	// catalog and extents files are addressed from a flat base offset while the
	// attributes file is read through its resolved extent list.
	nodeAt func(nodeNum uint32, dst []byte) error
}

func (s *btreeSearcher[K]) readNode(nodeNum uint32) ([]byte, BTreeNodeDescriptor, error) {
	if nodeNum >= s.header.TotalNodes {
		return nil, BTreeNodeDescriptor{}, errSearchDegraded
	}

	key := nodeCacheKey{tree: s.tree, num: nodeNum}
	node, cached := s.vol.nodeCacheGet(key)
	if !cached {
		node = make([]byte, s.header.NodeSize)
		if err := s.nodeAt(nodeNum, node); err != nil {
			return nil, BTreeNodeDescriptor{}, errSearchDegraded
		}
		s.vol.nodeCachePut(key, node)
	}

	desc, err := parseBTreeNodeDescriptor(node)
	if err != nil {
		return nil, BTreeNodeDescriptor{}, errSearchDegraded
	}
	return node, desc, nil
}

// isEmpty reports whether the tree holds no records at all.
//
// A volume with no overflow extents has an empty extents tree, and one with no
// extended attributes has an empty attributes tree; both are allocated and
// formatted but carry no root node. That is ordinary, not corruption, so it
// must not be reported as a degraded tree — doing so both raised false
// anomalies and sent every lookup down the linear fallback.
//
// An empty tree says so in every field: no root, no first leaf, no records.
// A header that says so in one and not another is damaged, and taking the
// word of the one that says empty answered "absent" for records the tree
// holds. Descent instead fails on it, and the lookup reads the leaves.
func (s *btreeSearcher[K]) isEmpty() bool {
	h := s.header
	return h.RootNode == 0 && h.FirstLeafNode == 0 && h.LeafRecords == 0
}

// errNodeHeight checks a node's height against its type and its parent's. A
// height says how far above the leaves a node is, 1 for a leaf, and a node
// whose height contradicts its type or its parent's has been damaged: an index
// node retyped as a leaf, for one, ends descent above the leaves and answers
// from index keys. A height of zero is not checked, because a tree that records
// none has nothing to contradict.
func errNodeHeight(desc BTreeNodeDescriptor, parentHeight uint8) error {
	if desc.Height == 0 {
		return nil
	}
	if parentHeight != 0 && desc.Height != parentHeight-1 {
		return errSearchDegraded
	}
	if (desc.Type == btreeNodeTypeLeaf) != (desc.Height == leafNodeHeight) {
		return errSearchDegraded
	}
	return nil
}

// leafNodeHeight is a leaf's height (TN1150, "Node Descriptor").
const leafNodeHeight = 1

// btreeDepthSlack is how many levels beyond the header's Depth a descent may go.
// A well-formed tree needs exactly Depth levels. The slack absorbs headers that
// under-report depth without letting a malformed tree spin.
const btreeDepthSlack = 4

// findLeaf descends from the root to the leaf node that would hold target,
// following the last index key that is <= target at each level.
func (s *btreeSearcher[K]) findLeaf(target K) (uint32, error) {
	node := s.header.RootNode
	visited := make(map[uint32]struct{})

	maxDepth := int(s.header.Depth) + btreeDepthSlack

	var parentHeight uint8
	for range maxDepth + 1 {
		if _, seen := visited[node]; seen {
			return 0, errSearchDegraded
		}
		visited[node] = struct{}{}

		buf, desc, err := s.readNode(node)
		if err != nil {
			return 0, err
		}
		if err := errNodeHeight(desc, parentHeight); err != nil {
			return 0, err
		}
		parentHeight = desc.Height

		switch desc.Type {
		case btreeNodeTypeLeaf:
			return node, nil
		case btreeNodeTypeIdx:
			next, err := s.descendIndex(buf, desc, target)
			if err != nil {
				return 0, err
			}
			node = next
		default:
			return 0, errSearchDegraded
		}
	}
	return 0, errSearchDegraded
}

// descendIndex picks the child to follow from one index node.
func (s *btreeSearcher[K]) descendIndex(buf []byte, desc BTreeNodeDescriptor, target K) (uint32, error) {
	recs, err := orderedNodeRecords(buf, desc)
	if err != nil || len(recs) == 0 {
		return 0, errSearchDegraded
	}

	var next uint32
	have := false
	for _, rec := range recs {
		k, consumed, err := s.ops.parse(rec)
		if err != nil || consumed+4 > len(rec) {
			return 0, errSearchDegraded
		}
		child := be32(rec[consumed : consumed+4])

		if !have {
			// Leftmost child is the fallback when every key exceeds target.
			next, have = child, true
			if s.ops.compare(k, target) > 0 {
				break
			}
			continue
		}
		if s.ops.compare(k, target) > 0 {
			break
		}
		next = child
	}
	if !have {
		return 0, errSearchDegraded
	}
	return next, nil
}

// recordRef names one leaf record by its node and offset-table slot. Keyed
// descent and the full leaf read number slots the same way, which is what lets
// a fallback tell the records descent already delivered from the rest.
type recordRef struct {
	node uint32
	slot int
}

// scanFrom descends to target and then walks leaf records in key order,
// following the leaf chain, starting at the first key >= target. cb reports
// whether to continue; returning false says the key is past what the caller
// wants, and stops the scan once [btreeSearcher.confirmPast] agrees.
func (s *btreeSearcher[K]) scanFrom(target K, cb func(recordRef, K, []byte) (bool, error)) error {
	if s.isEmpty() {
		return nil
	}

	leaf, err := s.findLeaf(target)
	if err != nil {
		return err
	}

	visited := make(map[uint32]struct{})
	started := false
	firstLeaf := true
	var prev uint32

	for leaf != 0 {
		if _, seen := visited[leaf]; seen {
			return errSearchDegraded
		}
		visited[leaf] = struct{}{}

		buf, desc, err := s.readNode(leaf)
		if err != nil {
			return err
		}
		if desc.Type != btreeNodeTypeLeaf {
			return errSearchDegraded
		}
		if err := s.errChainStep(leaf, prev, desc); err != nil {
			return err
		}
		recs, err := orderedNodeRecords(buf, desc)
		if err != nil {
			return errSearchDegraded
		}

		if firstLeaf {
			firstLeaf = false
			if err := s.checkLanding(leaf, desc, recs, target); err != nil {
				return err
			}
		}

		for slot, rec := range recs {
			k, consumed, err := s.ops.parse(rec)
			if err != nil || consumed > len(rec) {
				return errSearchDegraded
			}
			if !started {
				if s.ops.compare(k, target) < 0 {
					continue
				}
				started = true
			} else if s.ops.lead(k) < s.ops.lead(target) {
				// Every key after the first one at or past the target sorts
				// after it too. One that sorts back is damaged, and the keys
				// after it ascend from it, so taken for the end of the run it
				// would pass confirmPast and hide the rest of the run.
				return errSearchDegraded
			}
			cont, cbErr := cb(recordRef{node: leaf, slot: slot}, k, rec[consumed:])
			if cbErr != nil {
				return &callbackError{err: cbErr}
			}
			if !cont {
				return s.confirmPast(k, leaf, desc, recs[slot+1:])
			}
		}

		// The run goes on past this leaf, so a chain that ends here must end
		// where the tree does. One cut short answered "absent" for every
		// record in the leaves it lost.
		if desc.ForwardLink == 0 && leaf != s.header.LastLeafNode {
			return errSearchDegraded
		}
		prev = leaf
		leaf = desc.ForwardLink
	}
	return nil
}

// scanLookahead is how many keys after the one that ends a scan must still
// ascend for the scan to stand. It bounds how many damaged keys in a row can
// go unnoticed; two covers any damage to two bytes, the most the fuzz targets
// make.
const scanLookahead = 2

// confirmPast checks the keys that follow last, the key that ended a scan.
// A scan ends at the first key past its target and takes everything after it
// to be further past. A damaged key that sorts past the target but sits before
// it would then answer "absent" for the target, and end a directory listing
// with entries still to come. Whatever sits between such a key and the target
// sorts before it, the target included, so the keys after a damaged one stop
// ascending within as many keys as there are damaged ones in a row. rest is
// what is left of leaf after last.
//
// Only the CNIDs the keys lead with are compared. A scan ends on a key whose
// leading CNID is past its target's (scanFrom refuses one that sorts back), so
// a damaged key that ends one too soon leads with a CNID greater than the keys
// it hides, and they lead with less than it. Names are not compared
// because no comparator here sorts them as every volume does: a
// case-insensitive catalog sorts "apple" ahead of "Banana", and a comparison
// by code unit took that sound pair for damage and sent the search to a full
// read of the catalog.
func (s *btreeSearcher[K]) confirmPast(last K, leaf uint32, desc BTreeNodeDescriptor, rest [][]byte) error {
	want := scanLookahead
	for hop := 0; ; hop++ {
		for _, rec := range rest {
			k, consumed, err := s.ops.parse(rec)
			if err != nil || consumed > len(rec) || s.ops.lead(k) < s.ops.lead(last) {
				return errSearchDegraded
			}
			if want--; want == 0 {
				return nil
			}
			last = k
		}
		if desc.ForwardLink == 0 {
			if leaf != s.header.LastLeafNode {
				return errSearchDegraded
			}
			return nil
		}
		// Every leaf the chain links to holds a record, so this many hops
		// reach enough keys unless the chain is damaged.
		if hop == scanLookahead {
			return errSearchDegraded
		}
		next := desc.ForwardLink
		buf, nextDesc, err := s.readNode(next)
		if err != nil {
			return err
		}
		if nextDesc.Type != btreeNodeTypeLeaf {
			return errSearchDegraded
		}
		if err := s.errChainStep(next, leaf, nextDesc); err != nil {
			return err
		}
		if rest, err = orderedNodeRecords(buf, nextDesc); err != nil {
			return errSearchDegraded
		}
		leaf, desc = next, nextDesc
	}
}

// errChainStep checks a leaf a scan reached, from prev when it came along the
// chain. Each check catches damage that would otherwise lose records without a
// fault:
//
//   - A leaf with no records is an empty tree's root or nothing: anywhere else,
//     or in a tree whose header counts records, its record count has been
//     damaged. A root moved onto an emptied leaf was once taken for an empty
//     tree's, and the scan went on past it calling every record it had held
//     absent.
//   - A leaf's BackwardLink names the leaf before it, so a ForwardLink damaged
//     to skip a leaf reaches one that names the leaf skipped. A BackwardLink
//     of zero is not checked: a tree that records none has nothing to
//     contradict.
func (s *btreeSearcher[K]) errChainStep(leaf, prev uint32, desc BTreeNodeDescriptor) error {
	if desc.NumRecords == 0 && (leaf != s.header.RootNode || s.header.LeafRecords != 0) {
		return errSearchDegraded
	}
	if prev != 0 && desc.BackwardLink != 0 && desc.BackwardLink != prev {
		return errSearchDegraded
	}
	return nil
}

// checkLanding verifies that descent landed on the leaf that holds target, or
// would, and reports errSearchDegraded when it did not.
//
// That leaf starts at or before target, and the leaf before it ends below
// target; the scan from it finds everything at or past target. Both ends are
// checked, because descent follows the root and the index entries, and damage
// to either sends it past that leaf onto a later one, where a scan calls every
// record it passed over absent. The first key alone did not show it: a later
// leaf whose first key was damaged to sort first passed that check, and a root
// moved onto such a leaf sent every search there, so the root folder listed no
// entries and gave no error. Checking the leaf before costs one node read,
// from the node cache when searches cluster, and is what places the landing.
//
// The tree's first leaf has no leaf before it, and target sorting before every
// key reaches it through the leftmost child with its first key past target.
// The header's word that a leaf is the first is taken only from a leaf that
// names no leaf before it; moved onto a later leaf, it once let a search start
// there. A tree that records no backward links leaves only the first key to
// check.
func (s *btreeSearcher[K]) checkLanding(leaf uint32, desc BTreeNodeDescriptor, recs [][]byte, target K) error {
	if len(recs) == 0 || (leaf == s.header.FirstLeafNode && desc.BackwardLink == 0) {
		return nil
	}
	k0, _, err := s.ops.parse(recs[0])
	if err != nil || s.ops.compare(k0, target) > 0 {
		return errSearchDegraded
	}
	if desc.BackwardLink == 0 {
		return nil
	}
	return s.checkBefore(desc.BackwardLink, target)
}

// checkBefore checks that prev, the leaf before the one a search landed on,
// ends below target. A leaf before the landing that holds a key at or past
// target means descent was sent past where target belongs. Its last key equal
// to target is a second record under the key, as damage that re-files a record
// makes: the search would answer with whichever of the two the index happened
// to point at, and a path climb once took such a copy for a folder's own thread
// and built a path that is not on the volume.
func (s *btreeSearcher[K]) checkBefore(prev uint32, target K) error {
	buf, desc, err := s.readNode(prev)
	if err != nil {
		return err
	}
	if desc.Type != btreeNodeTypeLeaf {
		return errSearchDegraded
	}
	recs, err := orderedNodeRecords(buf, desc)
	if err != nil || len(recs) == 0 {
		return errSearchDegraded
	}
	last, _, err := s.ops.parse(recs[len(recs)-1])
	if err != nil || s.ops.compare(last, target) >= 0 {
		return errSearchDegraded
	}
	return nil
}

// orderedNodeRecords returns exactly NumRecords records in key order.
//
// It differs from extractNodeRecords in two ways that matter for descent:
// records stay in their on-disk order rather than being sorted by offset, and
// the trailing free-space region is excluded rather than being handed back as
// an extra pseudo-record. A structurally invalid node is an error here instead
// of being silently trimmed, because descent must not follow a guess.
func orderedNodeRecords(node []byte, desc BTreeNodeDescriptor) ([][]byte, error) {
	offs, err := parseNodeRecordOffsets(node, desc.NumRecords)
	if err != nil {
		return nil, err
	}

	out := make([][]byte, 0, desc.NumRecords)
	for i := range int(desc.NumRecords) {
		start, end := int(offs[i]), int(offs[i+1])
		if start < btreeNodeDescSize || end > len(node) || end <= start {
			return nil, &ParseError{Op: "ordered_node_records", Offset: int64(start), Err: ErrInvalidBTreeNode}
		}
		out = append(out, node[start:end])
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Key comparators
// ---------------------------------------------------------------------------

// compareCatalogKeys orders catalog keys by parent CNID, then by name.
//
// The name comparison is a plain UTF-16 code-unit comparison, NOT the
// case-folding collation the volume was written with. That is sufficient
// because every descent target this package issues carries an empty name, and
// an empty name sorts first under any comparator — so the parent CNID alone
// decides where descent lands. Exact-match-by-name would need real collation
// (TN1150 FastUnicodeCompare, binary order on HFSX case-sensitive volumes, or
// the case-insensitive Mac script comparison on classic HFS); findChild
// deliberately avoids needing it by scanning the child run instead.
//
// The classic HFS case is not hypothetical. On a volume written by hfsutils one
// directory held, in leaf order, "café.txt", "empty.txt", "renamed.txt",
// "Reports", "© 2026.txt" — "renamed.txt" ahead of "Reports", which only
// happens if 'r' and 'R' compare equal. Byte order would have put "Reports"
// first. Anything that starts matching names through this comparator would
// silently stop finding records on volumes like that one.
func compareCatalogKeys(a, b CatalogKey) int {
	if a.ParentCNID != b.ParentCNID {
		if a.ParentCNID < b.ParentCNID {
			return -1
		}
		return 1
	}
	return compareUTF16(a.NameUTF16, b.NameUTF16)
}

func compareUTF16(a, b []uint16) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// compareExtentsKeys orders extents-overflow keys by file ID, then fork type,
// then start block, per TN1150.
func compareExtentsKeys(a, b ExtentsKey) int {
	if a.FileID != b.FileID {
		if a.FileID < b.FileID {
			return -1
		}
		return 1
	}
	if a.ForkType != b.ForkType {
		if a.ForkType < b.ForkType {
			return -1
		}
		return 1
	}
	if a.StartBlock != b.StartBlock {
		if a.StartBlock < b.StartBlock {
			return -1
		}
		return 1
	}
	return 0
}

// compareAttributesKeys orders attribute keys by file ID, then name, then
// start block. As with compareCatalogKeys the name ordering only has to place
// the empty name first, which every descent target here relies on.
func compareAttributesKeys(a, b attributesKey) int {
	if a.FileID != b.FileID {
		if a.FileID < b.FileID {
			return -1
		}
		return 1
	}
	if a.Name != b.Name {
		if a.Name < b.Name {
			return -1
		}
		return 1
	}
	if a.StartBlock != b.StartBlock {
		if a.StartBlock < b.StartBlock {
			return -1
		}
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// Per-tree searcher construction
// ---------------------------------------------------------------------------

// supportsKeyedSearch reports whether this volume can be searched by descent.
//
// Classic HFS qualifies for the same reason HFS+ does: every descent target
// this package issues carries an empty name, which sorts first under any
// comparator, so only the parent CNID decides where descent lands. Classic
// HFS's Mac-script collation therefore never has to be reproduced — see
// compareCatalogKeys.
func (v *Volume) supportsKeyedSearch() bool {
	return v != nil && v.kind != ""
}

func (v *Volume) catalogSearcher() (*btreeSearcher[CatalogKey], error) {
	hdr, err := v.CatalogBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, errSearchDegraded
	}
	nodeAt, err := v.catalogNodeReader(hdr.NodeSize)
	if err != nil {
		return nil, err
	}
	return &btreeSearcher[CatalogKey]{
		vol:    v,
		tree:   treeCatalog,
		header: hdr,
		ops: keyOps[CatalogKey]{
			// Classic HFS keys are length-prefixed bytes, HFS+ keys are
			// UTF-16 — the descent must parse whichever this volume uses.
			parse: func(raw []byte) (CatalogKey, int, error) {
				return parseCatalogKeyForKind(v.kind, raw)
			},
			compare: compareCatalogKeys,
			lead:    func(k CatalogKey) uint32 { return k.ParentCNID },
		},
		nodeAt: nodeAt,
	}, nil
}

func (v *Volume) extentsSearcher() (*btreeSearcher[ExtentsKey], error) {
	hdr, err := v.ExtentsBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, errSearchDegraded
	}
	nodeAt, err := v.extentsNodeReader(hdr.NodeSize)
	if err != nil {
		return nil, err
	}
	return &btreeSearcher[ExtentsKey]{
		vol:    v,
		tree:   treeExtents,
		header: hdr,
		ops: keyOps[ExtentsKey]{
			parse: func(raw []byte) (ExtentsKey, int, error) {
				return parseExtentsKeyForKind(v.kind, raw)
			},
			compare: compareExtentsKeys,
			lead:    func(k ExtentsKey) uint32 { return k.FileID },
		},
		nodeAt: nodeAt,
	}, nil
}

func (v *Volume) attributesSearcher() (*btreeSearcher[attributesKey], error) {
	hdr, err := v.AttributesBTreeHeader()
	if err != nil {
		return nil, err
	}
	if hdr.NodeSize == 0 {
		return nil, errSearchDegraded
	}
	nodeAt, err := v.attributesNodeReader(hdr.NodeSize)
	if err != nil {
		return nil, err
	}
	return &btreeSearcher[attributesKey]{
		vol:    v,
		tree:   treeAttributes,
		header: hdr,
		ops: keyOps[attributesKey]{
			parse:   parseAttributesKey,
			compare: compareAttributesKeys,
			lead:    func(k attributesKey) uint32 { return k.FileID },
		},
		nodeAt: nodeAt,
	}, nil
}

// ---------------------------------------------------------------------------
// Search entry points, each with a linear fallback
// ---------------------------------------------------------------------------

// runFallback reports whether err means "descent failed, use the linear walk".
// Callback errors are returned to the caller unchanged; everything else is
// treated as degradation.
func unwrapSearchErr(err error) (cbErr error, degraded bool) {
	if err == nil {
		return nil, false
	}
	var ce *callbackError
	if errors.As(err, &ce) {
		return ce.err, false
	}
	return nil, true
}

// leafRecordVisitor handles one leaf record a keyed search found.
type leafRecordVisitor[K any] func(ref recordRef, key K, payload []byte) error

// searchThenRead runs a keyed search and, when descent cannot complete, reads
// the whole tree through src instead, handing cb the records want accepts.
//
// Descent can fail part-way through a run, after it has delivered some of it.
// The full read then meets those records again, and they are not delivered a
// second time: a listing that degraded used to report the start of its run
// twice. Faults the full read meets go to the skipper src was made with,
// because descent stopping proves the tree is damaged.
func searchThenRead[K any](v *Volume, s *btreeSearcher[K], searchErr error, target K, keep func(K) (match, past bool),
	src func() (*leafSource[K], error), cb leafRecordVisitor[K], anomalyOp string, anomalyAt uint32, what string) error {
	delivered := make(map[recordRef]bool)
	if s != nil && searchErr == nil {
		err := s.scanFrom(target, func(ref recordRef, k K, payload []byte) (bool, error) {
			match, past := keep(k)
			if past {
				return false, nil
			}
			if !match {
				return true, nil
			}
			delivered[ref] = true
			return true, cb(ref, k, payload)
		})
		cbErr, degraded := unwrapSearchErr(err)
		if !degraded {
			return cbErr
		}
		v.noteAnomaly(anomalyOp, int64(anomalyAt), "keyed descent failed; fell back to a full "+what+" scan")
	}

	leaves, err := src()
	if err != nil {
		return err
	}
	return leaves.run(func(n uint32, recs []leafRecord[K]) error {
		for _, r := range recs {
			ref := recordRef{node: n, slot: r.slot}
			if match, _ := keep(r.key); !match || delivered[ref] {
				continue
			}
			if err := cb(ref, r.key, r.payload); err != nil {
				return err
			}
		}
		return nil
	})
}

// walkCatalogChildren invokes cb for every catalog leaf record whose key parent
// is parent, using keyed descent where possible. Faults met when descent fails
// go to sk.
func (v *Volume) walkCatalogChildren(ctx context.Context, parent uint32, sk *skipper, cb leafRecordVisitor[CatalogKey]) error {
	var s *btreeSearcher[CatalogKey]
	searchErr := errSearchDegraded
	if v.supportsKeyedSearch() {
		s, searchErr = v.catalogSearcher()
	}
	keep := func(k CatalogKey) (bool, bool) {
		return k.ParentCNID == parent, k.ParentCNID != parent
	}
	return searchThenRead(v, s, searchErr, CatalogKey{ParentCNID: parent}, keep,
		func() (*leafSource[CatalogKey], error) { return v.catalogLeaves(ctx, sk) },
		cb, "catalog_search", parent, "catalog")
}

// walkExtentsForFork invokes cb for every extents-overflow record belonging to
// the given fork of the given file. Faults met when descent fails go to sk.
func (v *Volume) walkExtentsForFork(fileID uint32, forkType uint8, sk *skipper, cb leafRecordVisitor[ExtentsKey]) error {
	var s *btreeSearcher[ExtentsKey]
	searchErr := errSearchDegraded
	if v.supportsKeyedSearch() {
		s, searchErr = v.extentsSearcher()
	}
	// Fork types for one file are contiguous, data (0x00) before resource
	// (0xFF), so a record of the other fork is passed over, not the end.
	keep := func(k ExtentsKey) (bool, bool) {
		return k.FileID == fileID && k.ForkType == forkType, k.FileID != fileID
	}
	return searchThenRead(v, s, searchErr, ExtentsKey{FileID: fileID, ForkType: forkType}, keep,
		func() (*leafSource[ExtentsKey], error) { return v.extentsLeaves(context.Background(), sk) },
		cb, "extents_search", fileID, "extents")
}

// walkAttributesForFile invokes cb for every attributes record belonging to
// the given file. Faults met when descent fails go to sk.
func (v *Volume) walkAttributesForFile(ctx context.Context, fileID uint32, sk *skipper, cb leafRecordVisitor[attributesKey]) error {
	var s *btreeSearcher[attributesKey]
	searchErr := errSearchDegraded
	if v.supportsKeyedSearch() {
		s, searchErr = v.attributesSearcher()
	}
	keep := func(k attributesKey) (bool, bool) {
		return k.FileID == fileID, k.FileID != fileID
	}
	return searchThenRead(v, s, searchErr, attributesKey{FileID: fileID}, keep,
		func() (*leafSource[attributesKey], error) { return v.attributesLeaves(ctx, sk) },
		cb, "attributes_search", fileID, "attributes")
}
