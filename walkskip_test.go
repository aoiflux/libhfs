package libhfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

// These tests pin the contract of the walks with options. A strict walk either
// delivers every live entry or returns a *SkipError naming the first loss, and
// a lenient walk delivers what it can and reports every omission to OnSkip
// exactly once.
//
// Every expectation is stated against the healthy valid tree as v0.3.2 walks
// it, so "unchanged on a sound volume" and "this entry was lost" are measured
// against one reference.

// ---------------------------------------------------------------------------
// Damaging the valid tree
// ---------------------------------------------------------------------------

// errInjectedRead is what faultyReaderAt fails with, so a test can tell the
// fault it injected from any other.
var errInjectedRead = errors.New("fixture: injected read fault")

// faultyReaderAt fails every read that touches [lo, hi) once armed. It is armed
// after Open, because Open reads the catalog header itself and a fault there
// would stop the volume opening rather than test the walk.
type faultyReaderAt struct {
	inner  io.ReaderAt
	lo, hi int64
	armed  atomic.Bool
}

func (f *faultyReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if f.armed.Load() && off < f.hi && off+int64(len(p)) > f.lo {
		return 0, errInjectedRead
	}
	return f.inner.ReadAt(p, off)
}

func openImage(tb testing.TB, img []byte) *Volume {
	tb.Helper()
	vol, err := Open(bytes.NewReader(img))
	if err != nil {
		tb.Fatalf("Open failed: %v", err)
	}
	return vol
}

// openWithUnreadableNode opens an image laid out by layoutCatalogImage and then
// makes one catalog node unreadable.
func openWithUnreadableNode(tb testing.TB, img []byte, node uint32, nodeSize uint16) *Volume {
	tb.Helper()
	lo := fixtureCatalogBase + int64(node)*int64(nodeSize)
	r := &faultyReaderAt{inner: bytes.NewReader(img), lo: lo, hi: lo + int64(nodeSize)}
	vol, err := Open(r)
	if err != nil {
		tb.Fatalf("Open failed: %v", err)
	}
	r.armed.Store(true)
	return vol
}

// buildValidTreeWith is buildValidCatalogImage with the node images edited
// before they are laid out.
func buildValidTreeWith(tb testing.TB, mutate func(nodes [][]byte)) []byte {
	tb.Helper()
	nodes, nodeSize := buildValidCatalogNodes(tb)
	mutate(nodes)
	return layoutCatalogImage(nodes, nodeSize)
}

// slotEntryAt returns where slot s's entry sits in a node's offset table,
// which grows down from the end of the node.
func slotEntryAt(node []byte, s int) int {
	return len(node) - nodeRecordOffsetSize*(s+1)
}

func slotStart(node []byte, s int) int {
	return int(binary.BigEndian.Uint16(node[slotEntryAt(node, s):]))
}

func setSlotStart(node []byte, s int, start uint16) {
	binary.BigEndian.PutUint16(node[slotEntryAt(node, s):], start)
}

// hfsPlusBodyAt returns where the record in slot s begins, past its HFS+ key.
func hfsPlusBodyAt(node []byte, s int) int {
	start := slotStart(node, s)
	return start + 2 + int(binary.BigEndian.Uint16(node[start+catKeyLength:]))
}

// corruptRecordType gives the record in slot s a type no decoder accepts,
// leaving its key intact: the technique of buildOrphanedDirImage.
func corruptRecordType(node []byte, s int) {
	binary.BigEndian.PutUint16(node[hfsPlusBodyAt(node, s):], 0xFFFF)
}

// corruptKeyLength makes the key in slot s claim more bytes than the node holds.
func corruptKeyLength(node []byte, s int) {
	binary.BigEndian.PutUint16(node[slotStart(node, s)+catKeyLength:], 0xFFFF)
}

// clearKeyName makes the key in slot s carry an empty name. The key length is
// left alone, so the key still parses and the record after it still decodes.
func clearKeyName(node []byte, s int) {
	binary.BigEndian.PutUint16(node[slotStart(node, s)+2+catKeyNameLength:], 0)
}

func setNumRecords(node []byte, n uint16) {
	binary.BigEndian.PutUint16(node[nodeNumRecords:], n)
}

// offsetInsideDescriptor is a record offset no record can have: it points into
// the 14-byte node descriptor.
const offsetInsideDescriptor = uint16(4)

// headerUserDataSize is the reserved user-data record between the B-tree
// header record and the map record (TN1150, "Header Node").
const headerUserDataSize = 128

// headerNodeWithMap rebuilds a header node so that it carries a node map in
// which every node below totalNodes is allocated except free, and a leaf-record
// count of leafRecords.
func headerNodeWithMap(old []byte, totalNodes, free, leafRecords uint32) []byte {
	hdr := append([]byte(nil), old[btreeNodeDescSize:btreeNodeDescSize+btreeHeaderRecSize]...)
	binary.BigEndian.PutUint32(hdr[btHdrLeafRecords:], leafRecords)
	binary.BigEndian.PutUint32(hdr[btHdrTotalNodes:], totalNodes)
	return headerNodeWithNodeMap(uint16(len(old)), hdr, totalNodes, free)
}

// noFreeNode, as headerNodeWithNodeMap's free, marks every node allocated: no
// node has the highest number a node map could hold.
const noFreeNode = ^uint32(0)

// headerNodeRecordCount is the header record, the reserved user-data record
// and the map record (TN1150, "Header Node").
const headerNodeRecordCount = 3

// headerNodeWithNodeMap builds a header node as a real volume's is: the header
// record, the reserved user-data record, and a node map in which every node
// below totalNodes is allocated except free.
func headerNodeWithNodeMap(nodeSize uint16, hdrRec []byte, totalNodes, free uint32) []byte {
	mapSize := int(nodeSize) - btreeNodeDescSize - btreeHeaderRecSize - headerUserDataSize -
		nodeRecordOffsetSize*(headerNodeRecordCount+1)
	bitmap := make([]byte, mapSize)
	for n := range totalNodes {
		if n != free {
			bitmap[n/8] |= 1 << (7 - n%8)
		}
	}
	return makeNode(nodeSize, btreeNodeTypeHead, [][]byte{hdrRec, make([]byte, headerUserDataSize), bitmap})
}

// ---------------------------------------------------------------------------
// The reference: the healthy valid tree as v0.3.2 walks it
// ---------------------------------------------------------------------------

// vtEntry is one record of the healthy valid tree and where it lives.
type vtEntry struct {
	rec  CatalogRecord
	path string // what WalkPaths gives it; "" for a thread record
	leaf uint32
	slot int
}

func (e vtEntry) isThread() bool {
	return e.rec.Type == CatalogRecordFolderThread || e.rec.Type == CatalogRecordFileThread
}

// keyParent is the parent CNID in the record's key. A thread record is filed
// under its own CNID, which decoding moves into ThreadCNID.
func (e vtEntry) keyParent() uint32 {
	if e.isThread() {
		return e.rec.ThreadCNID
	}
	return e.rec.ParentCNID
}

// vtReference lists the healthy valid tree in leaf-chain order, with each
// record's leaf and slot. packCatalogTree fills leaves in key order, so the
// i-th record the chain yields sits in slot i%recordsPerLeaf of the
// (i/recordsPerLeaf)-th leaf.
func vtReference(tb testing.TB) []vtEntry {
	tb.Helper()
	vol := openImage(tb, buildValidCatalogImage(tb))

	paths := make(map[uint32]string)
	if err := vol.WalkPaths(func(p string, r CatalogRecord) error {
		paths[r.CNID] = p
		return nil
	}); err != nil {
		tb.Fatalf("WalkPaths on the healthy tree: %v", err)
	}

	var ref []vtEntry
	if err := vol.WalkCatalog(func(r CatalogRecord) error {
		i := len(ref)
		ref = append(ref, vtEntry{
			rec:  r,
			leaf: packedFirstLeaf + uint32(i/validTreeRecordsPerLeaf),
			slot: i % validTreeRecordsPerLeaf,
		})
		return nil
	}); err != nil {
		tb.Fatalf("WalkCatalog on the healthy tree: %v", err)
	}
	if len(ref) != validTreeRecordCount {
		tb.Fatalf("healthy tree walked %d records, want %d", len(ref), validTreeRecordCount)
	}
	for i := range ref {
		if !ref[i].isThread() {
			ref[i].path = paths[ref[i].rec.CNID]
		}
	}
	return ref
}

// vtLocate finds the file or folder record with this CNID.
func vtLocate(tb testing.TB, ref []vtEntry, cnid uint32) vtEntry {
	tb.Helper()
	for _, e := range ref {
		if !e.isThread() && e.rec.CNID == cnid {
			return e
		}
	}
	tb.Fatalf("CNID %d is not in the valid tree", cnid)
	return vtEntry{}
}

// vtLeafLow is the key parent of a leaf's first record, the bound the index
// gives for that leaf. Past the last leaf there is no bound, which is 0.
func vtLeafLow(ref []vtEntry, leaf uint32) uint32 {
	for _, e := range ref {
		if e.leaf == leaf {
			return e.keyParent()
		}
	}
	return 0
}

func vtLastLeaf(ref []vtEntry) uint32 { return ref[len(ref)-1].leaf }

// leavesFrom lists the leaves from first to the last leaf of the tree.
func leavesFrom(ref []vtEntry, first uint32) []uint32 {
	var out []uint32
	for l := first; l <= vtLastLeaf(ref); l++ {
		out = append(out, l)
	}
	return out
}

// ---------------------------------------------------------------------------
// Damage cases
// ---------------------------------------------------------------------------

// allSlots, in a slotPos, means every record of the leaf.
const allSlots = -1

type slotPos struct {
	leaf uint32
	slot int
}

type wantSkip struct {
	path   string // what WalkPathsWithOptions reports; WalkCatalogWithOptions reports ""
	at     SkipLocation
	reason SkipReason
	errIs  error
}

// tolerable is the contract's split between losses and faults the walk
// recovers from, written out here rather than borrowed from the code under test.
var tolerable = map[SkipReason]bool{SkipRevisit: true, SkipBrokenLink: true}

// strictStop says what a strict walk has delivered when it stops at a loss.
type strictStop int

const (
	// stopAtFaultingLeaf: every leaf walked before the faulting one, and
	// nothing of the faulting leaf.
	stopAtFaultingLeaf strictStop = iota
	// stopBeforeDelivery: an index fault, found before any entry is delivered.
	stopBeforeDelivery
	// stopAfterDelivery: the record count, checked once everything else has
	// been delivered.
	stopAfterDelivery
)

type damageCase struct {
	name    string
	finding string // the finding this case pins, from the v0.4.0 plan
	open    func(tb testing.TB) *Volume
	skips   []wantSkip // in the order a lenient walk reports them
	lost    []slotPos
	// recovered lists the leaves the walk reaches only through the index.
	// They are delivered after the leaf chain, in this order.
	recovered []uint32
	stop      strictStop
}

func (c damageCase) firstLoss() (int, bool) {
	for i, s := range c.skips {
		if !tolerable[s.reason] {
			return i, true
		}
	}
	return 0, false
}

func (c damageCase) isLost(e vtEntry) bool {
	for _, p := range c.lost {
		if p.leaf == e.leaf && (p.slot == allSlots || p.slot == e.slot) {
			return true
		}
	}
	return false
}

// leafOrder is the order the walk reaches leaves in: the chain's, then the
// recovered ones.
func (c damageCase) leafOrder(ref []vtEntry) []uint32 {
	recovered := make(map[uint32]bool, len(c.recovered))
	for _, l := range c.recovered {
		recovered[l] = true
	}
	var order []uint32
	for _, e := range ref {
		if !recovered[e.leaf] && (len(order) == 0 || order[len(order)-1] != e.leaf) {
			order = append(order, e.leaf)
		}
	}
	return append(order, c.recovered...)
}

// delivered is every record the walk should hand to its callback, in order.
func (c damageCase) delivered(ref []vtEntry, strict bool) []vtEntry {
	order := c.leafOrder(ref)
	if i, ok := c.firstLoss(); strict && ok {
		switch c.stop {
		case stopBeforeDelivery:
			return nil
		case stopAtFaultingLeaf:
			faulting := c.skips[i].at.Node
			for k, l := range order {
				if l == faulting {
					order = order[:k]
					break
				}
			}
		}
	}

	var out []vtEntry
	for _, leaf := range order {
		for _, e := range ref {
			if e.leaf == leaf && !c.isLost(e) {
				out = append(out, e)
			}
		}
	}
	return out
}

// validTreeDamageCases damages the valid tree one way per case. Most aim at
// one leaf in the middle of the chain whose records all share a parent, so the
// parent range a skip reports is one CNID and easy to state exactly.
func validTreeDamageCases(tb testing.TB, ref []vtEntry) []damageCase {
	tb.Helper()

	target := vtLocate(tb, ref, validTreeFileCNID(5, 5))
	t := target.leaf
	parent := vtLeafLow(ref, t)
	if vtLeafLow(ref, t+1) != parent || vtLeafLow(ref, t+2) == parent {
		tb.Fatalf("fixture changed: leaf %d and the next should share parent %d and the one after should not",
			t, parent)
	}
	next, afterNext := vtLeafLow(ref, t+1), vtLeafLow(ref, t+2)

	tree := func(mutate func(nodes [][]byte)) func(tb testing.TB) *Volume {
		return func(tb testing.TB) *Volume { return openImage(tb, buildValidTreeWith(tb, mutate)) }
	}
	unreadable := func(node uint32) func(tb testing.TB) *Volume {
		return func(tb testing.TB) *Volume {
			return openWithUnreadableNode(tb, buildValidCatalogImage(tb), node, validTreeNodeSize)
		}
	}
	whole := func(at SkipLocation) SkipLocation { at.Record = allSlots; return at }

	d1 := vtLocate(tb, ref, validTreeFileCNID(2, 3))
	d2 := vtLocate(tb, ref, validTreeFileCNID(7, 8))
	decodeSkip := func(e vtEntry) wantSkip {
		return wantSkip{
			path: e.path,
			at: SkipLocation{Node: e.leaf, Record: e.slot, Name: e.rec.Name,
				ParentLow: e.keyParent(), ParentHigh: e.keyParent()},
			reason: SkipDecodeError, errIs: ErrCorrupt,
		}
	}

	indexSlot := func(leaf uint32) int { return int(leaf - packedFirstLeaf) }
	nextLeafRecords := 0
	for _, e := range ref {
		if e.leaf == t+1 {
			nextLeafRecords++
		}
	}

	return []damageCase{
		{
			name: "record fails to decode", finding: "HFS-1",
			open: tree(func(n [][]byte) {
				corruptRecordType(n[d1.leaf], d1.slot)
				corruptRecordType(n[d2.leaf], d2.slot)
			}),
			skips: []wantSkip{decodeSkip(d1), decodeSkip(d2)},
			lost:  []slotPos{{d1.leaf, d1.slot}, {d2.leaf, d2.slot}},
		},
		{
			name: "offset table invalid", finding: "HFS-2",
			open: tree(func(n [][]byte) { setSlotStart(n[t], 0, 0xFFFF) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: parent, ParentHigh: next}),
				reason: SkipBadNode, errIs: ErrInvalidBTreeNode}},
			lost: []slotPos{{t, allSlots}},
		},
		{
			name: "one slot offset invalid", finding: "HFS-2",
			open: tree(func(n [][]byte) { setSlotStart(n[t], 1, offsetInsideDescriptor) }),
			skips: []wantSkip{{at: SkipLocation{Node: t, Record: 1, ParentLow: parent, ParentHigh: parent},
				reason: SkipBadRecord, errIs: ErrInvalidBTreeNode}},
			lost: []slotPos{{t, 1}},
		},
		{
			name: "key does not parse", finding: "HFS-2",
			open: tree(func(n [][]byte) { corruptKeyLength(n[t], 2) }),
			skips: []wantSkip{{at: SkipLocation{Node: t, Record: 2, ParentLow: parent, ParentHigh: parent},
				reason: SkipBadRecord, errIs: ErrInvalidBTreeKey}},
			lost: []slotPos{{t, 2}},
		},
		{
			name: "leaf chain cycles", finding: "HFS-2",
			open: tree(func(n [][]byte) { setForwardLink(n[t], packedFirstLeaf) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: next}),
				reason: SkipRevisit, errIs: ErrCorrupt}},
			recovered: leavesFrom(ref, t+1),
		},
		{
			name: "leaf chain enters the index", finding: "HFS-2",
			open: tree(func(n [][]byte) { setForwardLink(n[t], packedIndexNode) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: next}),
				reason: SkipBrokenLink, errIs: ErrCorrupt}},
			recovered: leavesFrom(ref, t+1),
		},
		{
			name: "leaf unreadable", finding: "HFS-3",
			open: unreadable(t),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: parent, ParentHigh: next}),
				reason: SkipReadError, errIs: errInjectedRead}},
			lost:      []slotPos{{t, allSlots}},
			recovered: leavesFrom(ref, t+1),
		},
		{
			name: "leaf chain ends early", finding: "HFS-5",
			open: tree(func(n [][]byte) { setForwardLink(n[t], 0) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: next}),
				reason: SkipBrokenLink, errIs: ErrCorrupt}},
			recovered: leavesFrom(ref, t+1),
		},
		{
			name: "leaf chain skips a leaf", finding: "HFS-5",
			open: tree(func(n [][]byte) { setForwardLink(n[t], t+2) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: t, ParentLow: next, ParentHigh: afterNext}),
				reason: SkipBrokenLink, errIs: ErrCorrupt}},
			recovered: []uint32{t + 1},
		},
		{
			name: "record count too low", finding: "HFS-6",
			open: tree(func(n [][]byte) { setNumRecords(n[t], validTreeRecordsPerLeaf-1) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: packedHeaderNode}),
				reason: SkipRecordCount, errIs: ErrCorrupt}},
			lost: []slotPos{{t, validTreeRecordsPerLeaf - 1}},
			stop: stopAfterDelivery,
		},
		{
			name: "index node unreadable", finding: "HFS-3",
			open: unreadable(packedIndexNode),
			skips: []wantSkip{{at: whole(SkipLocation{Node: packedIndexNode, Index: true}),
				reason: SkipReadError, errIs: errInjectedRead}},
			stop: stopBeforeDelivery,
		},
		{
			name: "index node of the wrong type", finding: "HFS-2",
			open: tree(func(n [][]byte) { n[packedIndexNode][nodeType] = byte(btreeNodeTypeMap) }),
			skips: []wantSkip{{at: whole(SkipLocation{Node: packedIndexNode, Index: true}),
				reason: SkipBadNode, errIs: ErrInvalidBTreeNode}},
			stop: stopBeforeDelivery,
		},
		{
			name: "index key does not parse", finding: "HFS-2",
			open: tree(func(n [][]byte) { corruptKeyLength(n[packedIndexNode], indexSlot(t)) }),
			skips: []wantSkip{{at: SkipLocation{Node: packedIndexNode, Index: true, Record: indexSlot(t),
				ParentLow: vtLeafLow(ref, t-1), ParentHigh: next},
				reason: SkipBadRecord, errIs: ErrInvalidBTreeKey}},
			stop: stopBeforeDelivery,
		},
		{
			// The chain skips a leaf the node map marks free, so the link is
			// right and the index is what is stale: nothing is lost, and the
			// free leaf's records are not live.
			name: "index names a free leaf", finding: "DEC-2",
			open: tree(func(n [][]byte) {
				setForwardLink(n[t], t+2)
				n[packedHeaderNode] = headerNodeWithMap(n[packedHeaderNode], uint32(len(n)), t+1,
					uint32(validTreeRecordCount-nextLeafRecords))
			}),
			skips: []wantSkip{{at: SkipLocation{Node: packedIndexNode, Index: true, Record: indexSlot(t + 1),
				ParentLow: next, ParentHigh: afterNext},
				reason: SkipBrokenLink, errIs: ErrCorrupt}},
			lost: []slotPos{{t + 1, allSlots}},
		},
	}
}

// ---------------------------------------------------------------------------
// Running a walk
// ---------------------------------------------------------------------------

type skipCall struct {
	path   string
	at     SkipLocation
	reason SkipReason
	err    error
}

type walkResult struct {
	paths []string
	recs  []CatalogRecord
	skips []skipCall
	err   error
}

// walkKind runs one of the two walks with options behind a common callback,
// so every case is checked against both.
type walkKind struct {
	name    string
	catalog bool // WalkCatalogWithOptions: thread records included, no paths
	run     func(vol *Volume, opts WalkOptions, cb func(path string, rec CatalogRecord) error) error
}

var walkKinds = []walkKind{
	{"paths", false, func(vol *Volume, opts WalkOptions, cb func(string, CatalogRecord) error) error {
		return vol.WalkPathsWithOptions(context.Background(), opts, cb)
	}},
	{"catalog", true, func(vol *Volume, opts WalkOptions, cb func(string, CatalogRecord) error) error {
		return vol.WalkCatalogWithOptions(context.Background(), opts, func(r CatalogRecord) error {
			return cb("", r)
		})
	}},
}

func (w walkKind) collect(vol *Volume, strict bool) walkResult {
	var r walkResult
	opts := WalkOptions{
		StopOnReadError: strict,
		OnSkip: func(path string, at SkipLocation, reason SkipReason, err error) error {
			r.skips = append(r.skips, skipCall{path, at, reason, err})
			return nil
		},
	}
	r.err = w.run(vol, opts, func(p string, rec CatalogRecord) error {
		r.paths = append(r.paths, p)
		r.recs = append(r.recs, rec)
		return nil
	})
	return r
}

// visible narrows reference entries to what this walk delivers.
func (w walkKind) visible(entries []vtEntry) []vtEntry {
	if w.catalog {
		return entries
	}
	var out []vtEntry
	for _, e := range entries {
		if !e.isThread() {
			out = append(out, e)
		}
	}
	return out
}

func (w walkKind) wantPath(s wantSkip) string {
	if w.catalog {
		return ""
	}
	return s.path
}

func (w walkKind) checkDelivered(t *testing.T, got walkResult, want []vtEntry) {
	t.Helper()
	want = w.visible(want)
	if len(got.recs) != len(want) {
		t.Errorf("delivered %d records, want %d", len(got.recs), len(want))
	}
	for i := range min(len(got.recs), len(want)) {
		if !reflect.DeepEqual(got.recs[i], want[i].rec) {
			t.Fatalf("record %d is %+v, want %+v (leaf %d slot %d)",
				i, got.recs[i], want[i].rec, want[i].leaf, want[i].slot)
		}
		if !w.catalog && got.paths[i] != want[i].path {
			t.Fatalf("record %d (CNID %d) has path %q, want %q",
				i, got.recs[i].CNID, got.paths[i], want[i].path)
		}
	}
}

func (w walkKind) checkSkips(t *testing.T, got []skipCall, want []wantSkip) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("OnSkip called %d times, want %d: %+v", len(got), len(want), got)
	}
	for i := range min(len(got), len(want)) {
		g, ws := got[i], want[i]
		if g.reason != ws.reason || g.at != ws.at || g.path != w.wantPath(ws) {
			t.Errorf("skip %d is %s at %+v path %q, want %s at %+v path %q",
				i, g.reason, g.at, g.path, ws.reason, ws.at, w.wantPath(ws))
		}
		if g.err == nil || !errors.Is(g.err, ws.errIs) {
			t.Errorf("skip %d has error %v, want one wrapping %v", i, g.err, ws.errIs)
		}
	}
}

func (w walkKind) checkSkipError(t *testing.T, err error, want wantSkip) {
	t.Helper()
	var se *SkipError
	if !errors.As(err, &se) {
		t.Fatalf("strict walk returned %v, want a *SkipError for %s", err, want.reason)
	}
	if se.Reason != want.reason || se.At != want.at || se.Path != w.wantPath(want) {
		t.Errorf("SkipError is %s at %+v path %q, want %s at %+v path %q",
			se.Reason, se.At, se.Path, want.reason, want.at, w.wantPath(want))
	}
	if !errors.Is(err, want.errIs) {
		t.Errorf("SkipError %v does not wrap %v", err, want.errIs)
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestWalkWithOptionsDamage runs every damage case through both walks in both
// modes, and checks that an error from OnSkip stops the walk.
func TestWalkWithOptionsDamage(t *testing.T) {
	ref := vtReference(t)

	for _, c := range validTreeDamageCases(t, ref) {
		t.Run(c.name, func(t *testing.T) {
			for _, w := range walkKinds {
				t.Run(w.name, func(t *testing.T) {
					t.Run("lenient", func(t *testing.T) {
						got := w.collect(c.open(t), false)
						if got.err != nil {
							t.Fatalf("lenient walk returned %v, want nil", got.err)
						}
						w.checkSkips(t, got.skips, c.skips)
						w.checkDelivered(t, got, c.delivered(ref, false))
					})

					t.Run("strict", func(t *testing.T) {
						got := w.collect(c.open(t), true)
						loss, ok := c.firstLoss()
						if !ok {
							if got.err != nil {
								t.Fatalf("strict walk returned %v; nothing was lost", got.err)
							}
							w.checkSkips(t, got.skips, c.skips)
							w.checkDelivered(t, got, c.delivered(ref, true))
							return
						}
						w.checkSkipError(t, got.err, c.skips[loss])
						// The faults before the loss that lose nothing still
						// reach OnSkip; the loss itself does not.
						var before []wantSkip
						for _, s := range c.skips[:loss] {
							if tolerable[s.reason] {
								before = append(before, s)
							}
						}
						w.checkSkips(t, got.skips, before)
						w.checkDelivered(t, got, c.delivered(ref, true))
					})

					t.Run("OnSkip error stops the walk", func(t *testing.T) {
						checkOnSkipErrorStops(t, w, c.open(t))
					})
				})
			}
		})
	}
}

// checkOnSkipErrorStops checks that an error from OnSkip comes back unchanged
// with nothing delivered after it, and that ErrStopWalk ends the walk cleanly.
func checkOnSkipErrorStops(t *testing.T, w walkKind, vol *Volume) {
	t.Helper()
	sentinel := errors.New("caller refuses the volume")

	for _, tc := range []struct {
		returned error
		want     error
	}{{sentinel, sentinel}, {ErrStopWalk, nil}} {
		calls, delivered, deliveredAtCall := 0, 0, 0
		opts := WalkOptions{OnSkip: func(string, SkipLocation, SkipReason, error) error {
			calls++
			deliveredAtCall = delivered
			return tc.returned
		}}
		err := w.run(vol, opts, func(string, CatalogRecord) error {
			delivered++
			return nil
		})
		if err != tc.want {
			t.Errorf("OnSkip returning %v: walk returned %v, want %v unchanged", tc.returned, err, tc.want)
		}
		if calls != 1 {
			t.Errorf("OnSkip returning %v was called %d times, want 1", tc.returned, calls)
		}
		if delivered != deliveredAtCall {
			t.Errorf("OnSkip returning %v: %d records delivered after it", tc.returned, delivered-deliveredAtCall)
		}
	}
}

// TestWalkWithOptionsUnnamedRecord covers HFS-4: a file record whose key has no
// name has no path. WalkPaths drops it without a trace; the paths walk with
// options reports it, and the catalog walk, which needs no path, delivers it.
func TestWalkWithOptionsUnnamedRecord(t *testing.T) {
	ref := vtReference(t)
	target := vtLocate(t, ref, validTreeFileCNID(5, 5))
	open := func(t *testing.T) *Volume {
		return openImage(t, buildValidTreeWith(t, func(n [][]byte) { clearKeyName(n[target.leaf], target.slot) }))
	}
	want := wantSkip{
		at: SkipLocation{Node: target.leaf, Record: target.slot, CNID: target.rec.CNID,
			ParentLow: target.keyParent(), ParentHigh: target.keyParent()},
		reason: SkipUnnamed, errIs: ErrCorrupt,
	}
	c := damageCase{skips: []wantSkip{want}, lost: []slotPos{{target.leaf, target.slot}}}
	paths := walkKinds[0]

	t.Run("lenient", func(t *testing.T) {
		got := paths.collect(open(t), false)
		if got.err != nil {
			t.Fatalf("lenient walk returned %v", got.err)
		}
		paths.checkSkips(t, got.skips, c.skips)
		paths.checkDelivered(t, got, c.delivered(ref, false))
	})
	t.Run("strict", func(t *testing.T) {
		got := paths.collect(open(t), true)
		paths.checkSkipError(t, got.err, want)
		paths.checkSkips(t, got.skips, nil)
		paths.checkDelivered(t, got, c.delivered(ref, true))
	})
	t.Run("catalog walk delivers it", func(t *testing.T) {
		got := walkKinds[1].collect(open(t), true)
		if got.err != nil || len(got.skips) != 0 {
			t.Fatalf("catalog walk returned %v with skips %+v, want nil and none", got.err, got.skips)
		}
		found := false
		for _, r := range got.recs {
			if r.CNID == target.rec.CNID && r.Type == CatalogRecordFile {
				found = r.Name == ""
			}
		}
		if !found {
			t.Errorf("catalog walk did not deliver CNID %d with its empty name", target.rec.CNID)
		}
	})
}

// classicLeafNodeOffset is where buildClassicHFSTimesImage puts its one leaf,
// node 1: the allocation blocks start at sector 4 (2048), the catalog at block
// 1 of 4096 bytes, and nodes are 512 bytes. classicAccentKeyOffset is the
// leaf's second record, past the 14-byte descriptor and the root folder record
// (an 8-byte key and a 70-byte CatDirRec). Written out as literals, per the
// classic-HFS note: deriving them from the builder would share its mistakes.
const (
	classicLeafNodeOffset  = 6656
	classicAccentKeyOffset = classicLeafNodeOffset + 92
	classicAccentKeyLength = 10 // reserved byte, parent ID, name length, "CAF\x8e"
)

// TestWalkWithOptionsClassicBadKey covers the leaf-chain loss on classic HFS,
// whose keys parse differently: an unparseable key is a bad record there too.
func TestWalkWithOptionsClassicBadKey(t *testing.T) {
	img := buildClassicHFSTimesImage(t)
	if img[classicAccentKeyOffset] != classicAccentKeyLength {
		t.Fatalf("fixture changed: byte at %d is %d, want the accented record's key length %d",
			classicAccentKeyOffset, img[classicAccentKeyOffset], classicAccentKeyLength)
	}
	img[classicAccentKeyOffset] = 0xFF

	want := wantSkip{
		at:     SkipLocation{Node: 1, Record: 1, ParentLow: rootFolderCNID, ParentHigh: rootFolderCNID},
		reason: SkipBadRecord, errIs: ErrInvalidBTreeKey,
	}
	for _, w := range walkKinds {
		t.Run(w.name, func(t *testing.T) {
			got := w.collect(openImage(t, img), false)
			if got.err != nil {
				t.Fatalf("lenient walk returned %v", got.err)
			}
			w.checkSkips(t, got.skips, []wantSkip{want})
			for _, r := range got.recs {
				if r.CNID == classicAccentedCNID {
					t.Errorf("the record whose key does not parse was delivered: %+v", r)
				}
			}

			got = w.collect(openImage(t, img), true)
			w.checkSkipError(t, got.err, want)
			if len(got.recs) != 0 {
				t.Errorf("strict walk delivered %d records of the faulting leaf, want none", len(got.recs))
			}
		})
	}
}

// healthyFixtures are the in-repo volumes with nothing wrong with their
// catalog. The damaged ones (orphaned, moved with its outer directory broken)
// are left out: they are damage cases, not baselines.
func healthyFixtures() []struct {
	name  string
	build func(tb testing.TB) []byte
} {
	return []struct {
		name  string
		build func(tb testing.TB) []byte
	}{
		{"valid", buildValidCatalogImage},
		{"fragmented", buildFragmentedCatalogImage},
		{"deep", buildDeepCatalogImage},
		{"moved", func(tb testing.TB) []byte { return buildMovedDirImage(tb, false) }},
		{"classic", buildClassicHFSTimesImage},
		{"classic threads", buildClassicHFSThreadImage},
		{"xattr", buildXAttrImage},
		{"hard links", buildLinkImage},
		{"directory links", func(tb testing.TB) []byte {
			return buildDirLinkImage(tb, dlOpts{stubFlags: hfsHasLinkChainMask})
		}},
	}
}

// TestWalkWithOptionsHealthyMatchesLegacy pins "no change to what a healthy
// volume returns": both walks, in both modes, deliver exactly what v0.3.2's
// walks deliver, in the same order, and report nothing.
func TestWalkWithOptionsHealthyMatchesLegacy(t *testing.T) {
	for _, fx := range healthyFixtures() {
		t.Run(fx.name, func(t *testing.T) {
			img := fx.build(t)

			legacy := openImage(t, img)
			var want walkResult
			if err := legacy.WalkPaths(func(p string, r CatalogRecord) error {
				want.paths = append(want.paths, p)
				want.recs = append(want.recs, r)
				return nil
			}); err != nil {
				t.Fatalf("WalkPaths: %v", err)
			}
			var wantCatalog []CatalogRecord
			if err := legacy.WalkCatalog(func(r CatalogRecord) error {
				wantCatalog = append(wantCatalog, r)
				return nil
			}); err != nil {
				t.Fatalf("WalkCatalog: %v", err)
			}

			for _, strict := range []bool{false, true} {
				got := walkKinds[0].collect(openImage(t, img), strict)
				if got.err != nil || len(got.skips) != 0 {
					t.Fatalf("paths walk (strict %v) returned %v with skips %+v", strict, got.err, got.skips)
				}
				if !reflect.DeepEqual(got.paths, want.paths) || !reflect.DeepEqual(got.recs, want.recs) {
					t.Errorf("paths walk (strict %v) differs from WalkPaths: got %d entries, want %d",
						strict, len(got.recs), len(want.recs))
				}

				got = walkKinds[1].collect(openImage(t, img), strict)
				if got.err != nil || len(got.skips) != 0 {
					t.Fatalf("catalog walk (strict %v) returned %v with skips %+v", strict, got.err, got.skips)
				}
				if !reflect.DeepEqual(got.recs, wantCatalog) {
					t.Errorf("catalog walk (strict %v) differs from WalkCatalog: got %d records, want %d",
						strict, len(got.recs), len(wantCatalog))
				}
			}

			// With OnSkip nil the walk records on the Volume, so a sound
			// volume must leave the anomaly count where the old walks leave it.
			quiet := openImage(t, img)
			for _, w := range walkKinds {
				if err := w.run(quiet, WalkOptions{StopOnReadError: true}, func(string, CatalogRecord) error {
					return nil
				}); err != nil {
					t.Fatalf("%s walk without OnSkip: %v", w.name, err)
				}
			}
			if got, want := quiet.AnomalyCount(), legacy.AnomalyCount(); got != want {
				t.Errorf("anomaly count after the walks with options is %d, after the old walks %d: %+v",
					got, want, quiet.Anomalies())
			}
		})
	}
}

// TestWalkOptionsConcurrentWalksDoNotMix runs lenient walks on one volume at
// once. Each must see exactly its own skips, and none may land on the Volume:
// OnSkip is per walk.
func TestWalkOptionsConcurrentWalksDoNotMix(t *testing.T) {
	const walkers = 8

	ref := vtReference(t)
	var decode damageCase
	for _, c := range validTreeDamageCases(t, ref) {
		if c.finding == "HFS-1" {
			decode = c
		}
	}
	vol := decode.open(t)

	var wg sync.WaitGroup
	results := make([]walkResult, walkers)
	for i := range walkers {
		wg.Go(func() {
			results[i] = walkKinds[i%len(walkKinds)].collect(vol, false)
		})
	}
	wg.Wait()

	for i, r := range results {
		w := walkKinds[i%len(walkKinds)]
		if r.err != nil {
			t.Errorf("walker %d returned %v", i, r.err)
		}
		w.checkSkips(t, r.skips, decode.skips)
	}
	if n := vol.AnomalyCount(); n != 0 {
		t.Errorf("walks with OnSkip set recorded %d anomalies on the Volume: %+v", n, vol.Anomalies())
	}
}

// TestWalkWithOptionsCallbackAndContext pins the conventions the walks share
// with the rest of the package.
func TestWalkWithOptionsCallbackAndContext(t *testing.T) {
	vol := openImage(t, buildValidCatalogImage(t))

	if err := vol.WalkPathsWithOptions(context.Background(), WalkOptions{}, nil); err != nil {
		t.Errorf("WalkPathsWithOptions with a nil callback returned %v, want nil", err)
	}
	if err := vol.WalkCatalogWithOptions(context.Background(), WalkOptions{}, nil); err != nil {
		t.Errorf("WalkCatalogWithOptions with a nil callback returned %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := vol.WalkPathsWithOptions(ctx, WalkOptions{}, func(string, CatalogRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("WalkPathsWithOptions with a cancelled context returned %v", err)
	}
	if err := vol.WalkCatalogWithOptions(ctx, WalkOptions{}, func(CatalogRecord) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("WalkCatalogWithOptions with a cancelled context returned %v", err)
	}

	var unset context.Context // what a caller that never built one passes
	if err := vol.WalkCatalogWithOptions(unset, WalkOptions{}, func(CatalogRecord) error { return nil }); err != nil {
		t.Errorf("WalkCatalogWithOptions with a nil context returned %v", err)
	}
}

func TestSkipErrorMessage(t *testing.T) {
	inner := &ParseError{Op: "read", Offset: 10, Err: ErrShortRead}
	e := &SkipError{
		Path:   "/dir05/file005",
		At:     SkipLocation{Node: 20, Record: 1},
		Reason: SkipReadError,
		Err:    inner,
	}
	msg := e.Error()
	for _, part := range []string{"node 20", "record 1", "/dir05/file005", string(SkipReadError), inner.Error()} {
		if !bytes.Contains([]byte(msg), []byte(part)) {
			t.Errorf("SkipError message %q does not mention %q", msg, part)
		}
	}
	if !errors.Is(e, ErrShortRead) || IsCorrupt(e) {
		t.Errorf("SkipError does not unwrap to its cause: Is(ErrShortRead)=%v IsCorrupt=%v",
			errors.Is(e, ErrShortRead), IsCorrupt(e))
	}
	whole := (&SkipError{At: SkipLocation{Node: 3, Record: allSlots}, Reason: SkipBadNode, Err: ErrInvalidBTreeNode}).Error()
	if bytes.Contains([]byte(whole), []byte("record")) {
		t.Errorf("message for a whole node %q names a record", whole)
	}
}

// ---------------------------------------------------------------------------
// Mutation oracle: the strict guarantee over arbitrary single-byte damage
// ---------------------------------------------------------------------------

// recordIdentity is what makes two catalog records the same entry.
type recordIdentity struct {
	Type       CatalogRecordType
	CNID       uint32
	ThreadCNID uint32
	ParentCNID uint32
	Name       string
}

func identityOf(r CatalogRecord) recordIdentity {
	return recordIdentity{r.Type, r.CNID, r.ThreadCNID, r.ParentCNID, r.Name}
}

// oracleRecord is one record of a healthy fixture with the image bytes it
// owns: its key and body, and its leaf's record-count field.
type oracleRecord struct {
	id           recordIdentity
	lo, hi       int
	numRecordsAt int
}

// walkOracle holds a healthy fixture and what a strict walk of any damaged copy
// of it must still deliver.
type walkOracle struct {
	img                []byte
	records            []oracleRecord
	structural         []int // every byte of every descriptor, offset table, header record and index node
	leafRecordsAt      int   // the header's leaf-record count
	headerLo, headerHi int   // the B-tree header record
	lookups            []oracleLookup
}

// oracleLookup is a record the lookups are asked for, with the records each
// lookup reads to find it: by CNID, its thread and itself; by path, the root's
// thread and every folder record from the root down to it.
type oracleLookup struct {
	id     recordIdentity
	path   string
	byCNID []oracleRecord
	byPath []oracleRecord
}

// oracleLookupSamples is how many records each damaged copy is looked up by,
// spread from the first to the last: both ends of the catalog and between.
const oracleLookupSamples = 4

// newWalkOracle reads the layout of a layoutCatalogImage fixture straight from
// its bytes, so that the oracle does not depend on the parsers under test.
func newWalkOracle(tb testing.TB, img []byte) *walkOracle {
	tb.Helper()
	base := int(fixtureCatalogBase)
	hdr := img[base+btreeNodeDescSize:]
	nodeSize := int(binary.BigEndian.Uint16(hdr[btHdrNodeSize:]))
	totalNodes := int(binary.BigEndian.Uint32(hdr[btHdrTotalNodes:]))
	first := int(binary.BigEndian.Uint32(hdr[btHdrFirstLeafNode:]))

	o := &walkOracle{
		img:           img,
		leafRecordsAt: base + btreeNodeDescSize + btHdrLeafRecords,
		headerLo:      base + btreeNodeDescSize,
		headerHi:      base + btreeNodeDescSize + btreeHeaderRecSize,
	}
	node := func(n int) []byte { return img[base+n*nodeSize : base+(n+1)*nodeSize] }

	for n := range totalNodes {
		nb, nd := base+n*nodeSize, node(n)
		count := int(binary.BigEndian.Uint16(nd[nodeNumRecords:]))
		for b := range btreeNodeDescSize {
			o.structural = append(o.structural, nb+b)
		}
		for b := nodeSize - nodeRecordOffsetSize*(count+1); b < nodeSize; b++ {
			o.structural = append(o.structural, nb+b)
		}
		switch int8(nd[nodeType]) {
		case btreeNodeTypeHead:
			for b := btreeNodeDescSize; b < btreeNodeDescSize+btreeHeaderRecSize; b++ {
				o.structural = append(o.structural, nb+b)
			}
		case btreeNodeTypeIdx:
			for b := btreeNodeDescSize; b < slotStart(nd, count); b++ {
				o.structural = append(o.structural, nb+b)
			}
		}
	}

	var spans []oracleRecord
	for n := first; n != 0; n = int(binary.BigEndian.Uint32(node(n)[nodeForwardLink:])) {
		nd := node(n)
		count := int(binary.BigEndian.Uint16(nd[nodeNumRecords:]))
		for s := range count {
			spans = append(spans, oracleRecord{
				lo:           base + n*nodeSize + slotStart(nd, s),
				hi:           base + n*nodeSize + slotStart(nd, s+1),
				numRecordsAt: base + n*nodeSize + nodeNumRecords,
			})
		}
	}

	vol := openImage(tb, img)
	i := 0
	if err := vol.WalkCatalog(func(r CatalogRecord) error {
		if i < len(spans) {
			spans[i].id = identityOf(r)
		}
		i++
		return nil
	}); err != nil {
		tb.Fatalf("WalkCatalog on the healthy fixture: %v", err)
	}
	if i != len(spans) {
		tb.Fatalf("healthy fixture walked %d records but its leaves hold %d", i, len(spans))
	}
	o.records = spans
	o.lookups = oracleLookups(tb, vol, spans)
	return o
}

// oracleLookups picks the records the lookups are asked for and works out,
// from the healthy fixture, what each lookup reads to find them.
func oracleLookups(tb testing.TB, vol *Volume, recs []oracleRecord) []oracleLookup {
	tb.Helper()
	paths := make(map[recordIdentity]string)
	if err := vol.WalkPaths(func(p string, r CatalogRecord) error {
		paths[identityOf(r)] = p
		return nil
	}); err != nil {
		tb.Fatalf("WalkPaths on the healthy fixture: %v", err)
	}
	folders := make(map[uint32]oracleRecord)
	threads := make(map[uint32]oracleRecord)
	var entries []oracleRecord
	for _, r := range recs {
		switch r.id.Type {
		case CatalogRecordFolder:
			folders[r.id.CNID] = r
			entries = append(entries, r)
		case CatalogRecordFile:
			entries = append(entries, r)
		case CatalogRecordFolderThread, CatalogRecordFileThread:
			threads[r.id.ThreadCNID] = r
		}
	}

	var out []oracleLookup
	for k := range oracleLookupSamples {
		r := entries[k*(len(entries)-1)/(oracleLookupSamples-1)]
		l := oracleLookup{id: r.id, path: paths[r.id], byCNID: []oracleRecord{r, threads[r.id.CNID]}}
		l.byPath = []oracleRecord{threads[rootFolderCNID], r}
		for cur := r; cur.id.CNID != rootFolderCNID; {
			parent, ok := folders[cur.id.ParentCNID]
			if !ok {
				tb.Fatalf("healthy fixture: no folder record for CNID %d", cur.id.ParentCNID)
			}
			l.byPath = append(l.byPath, parent)
			cur = parent
		}
		out = append(out, l)
	}
	return out
}

func touches(mutated []int, lo, hi int) bool {
	for _, m := range mutated {
		if m >= lo && m < hi {
			return true
		}
	}
	return false
}

// exempt reports whether the mutations may legitimately cost this record.
//
// Its own bytes are the obvious case: a changed key or body is a different
// record, not a lost one.
//
// The rest follow from the header's leaf-record count being the one witness to
// a loss that leaves no structural trace, and the walk's promise being made
// relative to the header. Damage the count together with the record's leaf
// count and the pair is exactly what a deletion looks like. Damage it together
// with another header field (the node size, the root, the first leaf) and the
// walk reads a different tree that the header vouches for: FuzzWalkWithOptions
// found a node size of 2243 with a count of 0, which misreads every node and
// leaves nothing to say that anything is missing. No walk can see through
// either pair, so the oracle does not ask it to.
func (o *walkOracle) exempt(r oracleRecord, mutated []int) bool {
	if touches(mutated, r.lo, r.hi) {
		return true
	}
	if !touches(mutated, o.leafRecordsAt, o.leafRecordsAt+4) {
		return false
	}
	if touches(mutated, r.numRecordsAt, r.numRecordsAt+2) {
		return true
	}
	for _, m := range mutated {
		inHeader := m >= o.headerLo && m < o.headerHi
		inCount := m >= o.leafRecordsAt && m < o.leafRecordsAt+4
		if inHeader && !inCount {
			return true
		}
	}
	return false
}

// check walks a damaged copy, and looks records up in it, and returns a
// description of any broken promise, or "" if none.
func (o *walkOracle) check(img []byte, mutated []int) string {
	if msg := o.checkWalks(img, mutated); msg != "" {
		return msg
	}
	return o.checkLookups(img, mutated)
}

// checkWalks holds the strict walks, in both their forms, to delivering every
// record the damage did not touch. Lenient walks are run as well, for the
// panic they must not raise, and because a loss they return rather than hand
// to OnSkip is one a caller that asked to hear about each was not told about.
func (o *walkOracle) checkWalks(img []byte, mutated []int) string {
	vol, err := Open(bytes.NewReader(img))
	if err != nil {
		return "" // a volume that does not open has nothing to walk
	}
	ctx := context.Background()
	noop := func(string, SkipLocation, SkipReason, error) error { return nil }
	lenient := WalkOptions{OnSkip: noop}
	var se *SkipError
	if err := vol.WalkPathsWithOptions(ctx, lenient, func(string, CatalogRecord) error { return nil }); errors.As(err, &se) {
		return fmt.Sprintf("lenient paths walk returned a loss instead of reporting it: %v", err)
	}
	if err := vol.WalkCatalogWithOptions(ctx, lenient, func(CatalogRecord) error { return nil }); errors.As(err, &se) {
		return fmt.Sprintf("lenient catalog walk returned a loss instead of reporting it: %v", err)
	}

	missing := func(what string, entriesOnly bool, walk func(func(CatalogRecord)) error) string {
		got := make(map[recordIdentity]bool)
		if err := walk(func(r CatalogRecord) { got[identityOf(r)] = true }); err != nil {
			return ""
		}
		for _, r := range o.records {
			isEntry := r.id.Type == CatalogRecordFolder || r.id.Type == CatalogRecordFile
			if (isEntry || !entriesOnly) && !got[r.id] && !o.exempt(r, mutated) {
				return fmt.Sprintf("%s returned nil without %+v", what, r.id)
			}
		}
		return ""
	}
	strict := WalkOptions{StopOnReadError: true, OnSkip: noop}
	for _, c := range []struct {
		what        string
		entriesOnly bool
		walk        func(func(CatalogRecord)) error
	}{
		{"strict catalog walk", false, func(f func(CatalogRecord)) error {
			return vol.WalkCatalogWithOptions(ctx, strict, func(r CatalogRecord) error { f(r); return nil })
		}},
		{"WalkCatalog", false, func(f func(CatalogRecord)) error {
			return vol.WalkCatalog(func(r CatalogRecord) error { f(r); return nil })
		}},
		{"strict paths walk", true, func(f func(CatalogRecord)) error {
			return vol.WalkPathsWithOptions(ctx, strict, func(_ string, r CatalogRecord) error { f(r); return nil })
		}},
		{"WalkPaths", true, func(f func(CatalogRecord)) error {
			return vol.WalkPaths(func(_ string, r CatalogRecord) error { f(r); return nil })
		}},
	} {
		if msg := missing(c.what, c.entriesOnly, c.walk); msg != "" {
			return msg
		}
	}
	return ""
}

// checkLookups holds lookups to never calling a record absent that is still on
// the volume: each sampled record whose own bytes, and those of the records a
// lookup reads to find it, were not touched is found, or the lookup fails with
// an error that is not ErrNotFound.
func (o *walkOracle) checkLookups(img []byte, mutated []int) string {
	vol, err := Open(bytes.NewReader(img))
	if err != nil {
		return ""
	}
	for _, l := range o.lookups {
		if !o.exemptAny(l.byCNID, mutated) {
			rec, err := vol.OpenCNID(l.id.CNID)
			if msg := lookupBroken(fmt.Sprintf("OpenCNID(%d)", l.id.CNID), rec, err, l.id); msg != "" {
				return msg
			}
		}
		if !o.exemptAny(l.byPath, mutated) {
			rec, err := vol.OpenPath(l.path)
			if msg := lookupBroken(fmt.Sprintf("OpenPath(%q)", l.path), rec, err, l.id); msg != "" {
				return msg
			}
		}
	}
	return ""
}

func (o *walkOracle) exemptAny(recs []oracleRecord, mutated []int) bool {
	for _, r := range recs {
		if o.exempt(r, mutated) {
			return true
		}
	}
	return false
}

// lookupBroken describes a lookup that called a record absent, or found
// another in its place, or returns "". An error a caller would take for
// ErrNotFound counts as absent, whatever else it is.
func lookupBroken(what string, rec CatalogRecord, err error, want recordIdentity) string {
	switch {
	case err == nil && identityOf(rec) != want:
		return fmt.Sprintf("%s returned %+v, want %+v", what, identityOf(rec), want)
	case errors.Is(err, ErrNotFound):
		return fmt.Sprintf("%s called a record on the volume absent: %v", what, err)
	}
	return ""
}

// sweepValues are the replacements tried for each structural byte: all bits
// clear, all set, and the lowest bit flipped.
func sweepValues(orig byte) []byte {
	var out []byte
	for _, v := range []byte{0x00, 0xFF, orig ^ 1} {
		if v != orig {
			out = append(out, v)
		}
	}
	return out
}

// oracleFixtures are the fixtures the oracle can read: catalogs laid out by
// layoutCatalogImage.
var oracleFixtures = []struct {
	name  string
	build func(tb testing.TB) []byte
}{
	{"valid", buildValidCatalogImage},
	{"deep", buildDeepCatalogImage},
	{"moved", func(tb testing.TB) []byte { return buildMovedDirImage(tb, false) }},
}

// TestWalkStrictStructuralByteSweep damages every structural byte of each
// fixture in turn. A strict walk that returns nil must have delivered every
// record the damage did not touch.
//
// The bytes are split into chunks swept in parallel: each damaged copy is
// walked four times, and on one core the valid tree alone takes half a minute,
// several times that under the race detector.
func TestWalkStrictStructuralByteSweep(t *testing.T) {
	if testing.Short() {
		t.Skip("walks the fixtures once per structural byte and value")
	}
	const (
		chunks         = 16
		maxPerChunk    = 5 // failures reported per chunk before it gives up
		minChunkLength = 1
	)

	for _, fx := range oracleFixtures {
		t.Run(fx.name, func(t *testing.T) {
			o := newWalkOracle(t, fx.build(t))
			size := max(minChunkLength, (len(o.structural)+chunks-1)/chunks)
			for start := 0; start < len(o.structural); start += size {
				part := o.structural[start:min(start+size, len(o.structural))]
				t.Run(fmt.Sprintf("bytes %d-%d", part[0], part[len(part)-1]), func(t *testing.T) {
					t.Parallel()
					sweepStructuralBytes(t, o, part, maxPerChunk)
				})
			}
		})
	}
}

func sweepStructuralBytes(t *testing.T, o *walkOracle, offsets []int, maxFailures int) {
	img := append([]byte(nil), o.img...)
	failures := 0
	for _, off := range offsets {
		orig := img[off]
		for _, val := range sweepValues(orig) {
			img[off] = val
			if msg := o.check(img, []int{off}); msg != "" {
				t.Errorf("byte %d set to %#02x (was %#02x): %s", off, val, orig, msg)
				if failures++; failures >= maxFailures {
					t.Fatalf("stopping after %d failures", failures)
				}
			}
		}
		img[off] = orig
	}
}
