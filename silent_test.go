package libhfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf16"
)

// These tests pin the rule the v0.4.0 release holds every operation to: it
// returns what the volume holds, or an error saying what it could not read, and
// it steps over damage only for a caller whose OnSkip hears about each step.
// Each test names the finding it covers (HFS-11 and on, in the release plan).

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// headerMapNodes is how many nodes a one-byte header map record covers.
const headerMapNodes = 8

// headerNodeWithMapNode rebuilds a header node whose own map record is one byte,
// all allocated, and whose ForwardLink names mapNode, where the map continues
// (TN1150, "Map Nodes").
func headerNodeWithMapNode(old []byte, totalNodes, leafRecords, mapNode uint32) []byte {
	hdr := append([]byte(nil), old[btreeNodeDescSize:btreeNodeDescSize+btreeHeaderRecSize]...)
	binary.BigEndian.PutUint32(hdr[btHdrLeafRecords:], leafRecords)
	binary.BigEndian.PutUint32(hdr[btHdrTotalNodes:], totalNodes)
	node := makeNode(uint16(len(old)), btreeNodeTypeHead, [][]byte{hdr, make([]byte, headerUserDataSize), {0xFF}})
	setForwardLink(node, mapNode)
	return node
}

// mapNodeFrom builds a map node continuing a map whose earlier records cover
// the nodes below from: each node from there to totalNodes is allocated except
// free. A map node holds one record, the rest of the map.
func mapNodeFrom(nodeSize int, from, totalNodes, free uint32) []byte {
	const mapNodeRecords = 1
	bitmap := make([]byte, nodeSize-btreeNodeDescSize-nodeRecordOffsetSize*(mapNodeRecords+1))
	for n := from; n < totalNodes; n++ {
		if n != free {
			i := n - from
			bitmap[i/8] |= 1 << (7 - i%8)
		}
	}
	return makeNode(uint16(nodeSize), btreeNodeTypeMap, [][]byte{bitmap})
}

// vtDamageGeometry is the leaf most damage aims at, the leaf-low bounds of it
// and the two after it, and how many records the next leaf holds.
type vtDamageGeometry struct {
	t, next, afterNext uint32
	nextRecords        int
}

func vtGeometry(tb testing.TB, ref []vtEntry) vtDamageGeometry {
	tb.Helper()
	t := vtLocate(tb, ref, validTreeFileCNID(5, 5)).leaf
	g := vtDamageGeometry{t: t, next: vtLeafLow(ref, t+1), afterNext: vtLeafLow(ref, t+2)}
	for _, e := range ref {
		if e.leaf == t+1 {
			g.nextRecords++
		}
	}
	if t+1 < headerMapNodes {
		tb.Fatalf("fixture changed: leaf %d lies inside the one-byte header map", t+1)
	}
	return g
}

// mapNodeTree is the valid tree with its chain broken at leaf t, so that a walk
// must ask the node map about leaf t+1, and with a map that continues past the
// header into a map node appended after the leaves: only the map node says
// whether t+1 is live.
func mapNodeTree(tb testing.TB, g vtDamageGeometry, t1Free bool) ([]byte, uint32) {
	tb.Helper()
	nodes, nodeSize := buildValidCatalogNodes(tb)
	mapNode := uint32(len(nodes))
	total := mapNode + 1
	setForwardLink(nodes[g.t], g.t+2)

	free, leafRecords := noFreeNode, uint32(validTreeRecordCount)
	if t1Free {
		free, leafRecords = g.t+1, uint32(validTreeRecordCount-g.nextRecords)
	}
	nodes[packedHeaderNode] = headerNodeWithMapNode(nodes[packedHeaderNode], total, leafRecords, mapNode)
	nodes = append(nodes, mapNodeFrom(int(nodeSize), headerMapNodes, total, free))
	return layoutCatalogImage(nodes, nodeSize), mapNode
}

// entriesInLeaves lists the reference entries of the given leaves, in order.
func entriesInLeaves(ref []vtEntry, leaves ...uint32) []vtEntry {
	var out []vtEntry
	for _, l := range leaves {
		for _, e := range ref {
			if e.leaf == l {
				out = append(out, e)
			}
		}
	}
	return out
}

func leafRange(first, last uint32) []uint32 {
	var out []uint32
	for l := first; l <= last; l++ {
		out = append(out, l)
	}
	return out
}

// runBothModes checks a walk of each kind in both modes against what each mode
// should report and deliver.
func runBothModes(t *testing.T, open func(tb testing.TB) *Volume,
	lenientSkips []wantSkip, lenientDelivered []vtEntry,
	strictErr *wantSkip, strictSkips []wantSkip, strictDelivered []vtEntry) {
	t.Helper()
	for _, w := range walkKinds {
		t.Run(w.name, func(t *testing.T) {
			got := w.collect(open(t), false)
			if got.err != nil {
				t.Fatalf("lenient walk returned %v, want nil", got.err)
			}
			w.checkSkips(t, got.skips, lenientSkips)
			w.checkDelivered(t, got, lenientDelivered)

			got = w.collect(open(t), true)
			if strictErr != nil {
				w.checkSkipError(t, got.err, *strictErr)
			} else if got.err != nil {
				t.Fatalf("strict walk returned %v; nothing was lost", got.err)
			}
			w.checkSkips(t, got.skips, strictSkips)
			w.checkDelivered(t, got, strictDelivered)
		})
	}
}

// ---------------------------------------------------------------------------
// HFS-11: the node map
// ---------------------------------------------------------------------------

// TestNodeMapContinuesIntoMapNodes: a map too big for the header node goes on
// in map nodes. Reading only the header's map took every node past it for
// allocated, so a free leaf the index still names came back as live.
func TestNodeMapContinuesIntoMapNodes(t *testing.T) {
	ref := vtReference(t)
	g := vtGeometry(t, ref)
	img, _ := mapNodeTree(t, g, true)
	open := func(tb testing.TB) *Volume { return openImage(tb, img) }

	skips := []wantSkip{{at: SkipLocation{Node: packedIndexNode, Index: true, Record: int(g.t + 1 - packedFirstLeaf),
		ParentLow: g.next, ParentHigh: g.afterNext}, reason: SkipBrokenLink, errIs: ErrCorrupt}}
	chain := append(leafRange(packedFirstLeaf, g.t), leafRange(g.t+2, vtLastLeaf(ref))...)
	delivered := entriesInLeaves(ref, chain...)
	runBothModes(t, open, skips, delivered, nil, skips, delivered)
}

// TestNodeMapNodeUnreadable: a map node that cannot be read leaves the walk
// unable to tell a free leaf from a live one. That was dropped without a word.
func TestNodeMapNodeUnreadable(t *testing.T) {
	ref := vtReference(t)
	g := vtGeometry(t, ref)
	img, mapNode := mapNodeTree(t, g, true)
	open := func(tb testing.TB) *Volume { return openWithUnreadableNode(tb, img, mapNode, validTreeNodeSize) }

	mapLoss := wantSkip{at: SkipLocation{Node: mapNode, Record: wholeNode}, reason: SkipReadError, errIs: errInjectedRead}
	missed := wantSkip{at: SkipLocation{Node: g.t, Record: wholeNode, ParentLow: g.next, ParentHigh: g.afterNext},
		reason: SkipBrokenLink, errIs: ErrCorrupt}
	chain := append(leafRange(packedFirstLeaf, g.t), leafRange(g.t+2, vtLastLeaf(ref))...)
	runBothModes(t, open,
		[]wantSkip{mapLoss, missed}, entriesInLeaves(ref, append(chain, g.t+1)...),
		&mapLoss, nil, entriesInLeaves(ref, chain...))
}

// TestNodeMapMissing: a header node with no map record says nothing about
// which nodes are live, and that was taken to mean every node is.
func TestNodeMapMissing(t *testing.T) {
	ref := vtReference(t)
	g := vtGeometry(t, ref)
	img := buildValidTreeWith(t, func(n [][]byte) {
		setForwardLink(n[g.t], g.t+2)
		hdr := n[packedHeaderNode][btreeNodeDescSize : btreeNodeDescSize+btreeHeaderRecSize]
		n[packedHeaderNode] = makeNode(validTreeNodeSize, btreeNodeTypeHead, [][]byte{hdr})
	})
	open := func(tb testing.TB) *Volume { return openImage(tb, img) }

	noMap := wantSkip{at: SkipLocation{Node: packedHeaderNode, Record: wholeNode}, reason: SkipBadNode, errIs: ErrInvalidBTreeNode}
	missed := wantSkip{at: SkipLocation{Node: g.t, Record: wholeNode, ParentLow: g.next, ParentHigh: g.afterNext},
		reason: SkipBrokenLink, errIs: ErrCorrupt}
	chain := append(leafRange(packedFirstLeaf, g.t), leafRange(g.t+2, vtLastLeaf(ref))...)
	runBothModes(t, open,
		[]wantSkip{noMap, missed}, entriesInLeaves(ref, append(chain, g.t+1)...),
		&noMap, nil, entriesInLeaves(ref, chain...))
}

// ---------------------------------------------------------------------------
// HFS-13: a chain that reaches a leaf the index does not name
// ---------------------------------------------------------------------------

// staleLeafTree links leaf t to a copy of leaf t+1 appended past the leaves,
// whose ForwardLink rejoins the chain at t+2, so the chain reaches a readable
// leaf the index does not name and never reaches t+1 itself.
func staleLeafTree(tb testing.TB, g vtDamageGeometry, staleFree bool) []byte {
	tb.Helper()
	nodes, nodeSize := buildValidCatalogNodes(tb)
	stale := uint32(len(nodes))
	nodes = append(nodes, append([]byte(nil), nodes[g.t+1]...))
	setForwardLink(nodes[g.t], stale)
	free := noFreeNode
	if staleFree {
		free = stale
	}
	nodes[packedHeaderNode] = headerNodeWithMap(nodes[packedHeaderNode], stale+1, free, validTreeRecordCount)
	return layoutCatalogImage(nodes, nodeSize)
}

func TestChainReachesLeafIndexDoesNotName(t *testing.T) {
	ref := vtReference(t)
	g := vtGeometry(t, ref)
	last := vtLastLeaf(ref)

	t.Run("free", func(t *testing.T) {
		// The map agrees with the index that the stale copy is not live, so
		// it is not delivered and the chain ends at the link into it.
		img := staleLeafTree(t, g, true)
		open := func(tb testing.TB) *Volume { return openImage(tb, img) }
		skips := []wantSkip{{at: SkipLocation{Node: g.t, Record: wholeNode, ParentLow: g.next},
			reason: SkipBrokenLink, errIs: ErrCorrupt}}
		delivered := entriesInLeaves(ref, append(leafRange(packedFirstLeaf, g.t), leafRange(g.t+1, last)...)...)
		runBothModes(t, open, skips, delivered, nil, skips, delivered)
	})

	t.Run("allocated", func(t *testing.T) {
		// The map says the copy is live, so it is delivered, but the link into
		// it is still reported, and so is the leaf the chain then missed.
		img := staleLeafTree(t, g, false)
		open := func(tb testing.TB) *Volume { return openImage(tb, img) }
		lastKey := ref[len(entriesInLeaves(ref, leafRange(packedFirstLeaf, g.t)...))-1].keyParent()
		skips := []wantSkip{
			{at: SkipLocation{Node: g.t, Record: wholeNode, ParentLow: lastKey}, reason: SkipBrokenLink, errIs: ErrCorrupt},
			{at: SkipLocation{Node: g.t, Record: wholeNode, ParentLow: g.next, ParentHigh: g.afterNext},
				reason: SkipBrokenLink, errIs: ErrCorrupt},
		}
		order := append(append(leafRange(packedFirstLeaf, g.t), g.t+1), leafRange(g.t+2, last)...)
		delivered := entriesInLeaves(ref, append(order, g.t+1)...)
		runBothModes(t, open, skips, delivered, nil, skips, delivered)
	})
}

// ---------------------------------------------------------------------------
// HFS-14: names outside the Basic Multilingual Plane
// ---------------------------------------------------------------------------

const (
	astralName     = "a\U0001F600" // "a😀": the emoji is a UTF-16 surrogate pair
	astralFileCNID = uint32(20)
	astralVolName  = "astral"
)

func buildAstralNameImage(tb testing.TB) []byte {
	tb.Helper()
	entries := []catalogEntry{
		{buildCatalogKey(1, astralVolName), buildFolderRecord(rootFolderCNID, 1)},
		{buildCatalogKey(rootFolderCNID, ""), buildThreadRecord(catalogRecordFolderThread, 1, astralVolName)},
		{buildCatalogKey(rootFolderCNID, astralName), buildFileRecord(astralFileCNID)},
		{buildCatalogKey(astralFileCNID, ""), buildThreadRecord(catalogRecordFileThread, rootFolderCNID, astralName)},
	}
	return layoutCatalogImage(packCatalogTree(tb, entries, validTreeNodeSize, validTreeRecordsPerLeaf))
}

func TestNameOutsideBasicMultilingualPlane(t *testing.T) {
	k := CatalogKey{NameUTF16: utf16.Encode([]rune(astralName))}
	if got := k.NameString(); got != astralName {
		t.Errorf("NameString of a surrogate pair is %q, want %q", got, astralName)
	}

	vol := openImage(t, buildAstralNameImage(t))
	want := "/" + astralName
	var got string
	if err := vol.WalkPaths(func(p string, r CatalogRecord) error {
		if r.CNID == astralFileCNID {
			got = p
		}
		return nil
	}); err != nil {
		t.Fatalf("WalkPaths: %v", err)
	}
	if got != want {
		t.Errorf("WalkPaths gives %q, want %q", got, want)
	}
	if rec, err := vol.OpenPath(want); err != nil || rec.CNID != astralFileCNID {
		t.Errorf("OpenPath(%q) = CNID %d, %v; want CNID %d", want, rec.CNID, err, astralFileCNID)
	}
	if p, err := vol.PathForCNID(astralFileCNID); err != nil || p != want {
		t.Errorf("PathForCNID = %q, %v; want %q", p, err, want)
	}
}

// ---------------------------------------------------------------------------
// HFS-12: paths that cannot be resolved
// ---------------------------------------------------------------------------

// movedLeafOfFile is where buildMovedDirImage puts the file record: the first
// slot of the second leaf. The thread that places its directory sits in the
// first leaf, which the walk has already passed when it climbs for the file.
const (
	movedThreadLeaf = packedFirstLeaf
	movedFileLeaf   = packedFirstLeaf + 1
	movedFileSlot   = 0
)

// TestWalkPathsClimbReadError: a thread record the walk could not read while
// resolving a path made the entry an orphan, as if the volume had no thread
// for it, and the reason went nowhere a caller could see.
func TestWalkPathsClimbReadError(t *testing.T) {
	open := func(t *testing.T) (*Volume, *faultyReaderAt) {
		lo := fixtureCatalogBase + int64(movedThreadLeaf)*int64(validTreeNodeSize)
		r := &faultyReaderAt{inner: bytes.NewReader(buildMovedDirImage(t, false)), lo: lo, hi: lo + int64(validTreeNodeSize)}
		vol, err := Open(r)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		vol.SetNodeCacheSize(0)
		return vol, r
	}
	want := wantSkip{at: SkipLocation{Node: movedFileLeaf, Record: movedFileSlot, Name: movedFileName,
		CNID: movedFileCNID, ParentLow: movedInnerCNID, ParentHigh: movedInnerCNID},
		reason: SkipReadError, errIs: errInjectedRead}
	paths := walkKinds[0]

	for _, strict := range []bool{false, true} {
		vol, r := open(t)
		var skips []skipCall
		var filePath *string
		err := vol.WalkPathsWithOptions(context.Background(), WalkOptions{
			StopOnReadError: strict,
			OnSkip: func(p string, at SkipLocation, reason SkipReason, err error) error {
				skips = append(skips, skipCall{p, at, reason, err})
				return nil
			},
		}, func(p string, rec CatalogRecord) error {
			if p == movedOuterPath {
				r.armed.Store(true) // the climb, not the walk, meets the fault
			}
			if rec.CNID == movedFileCNID {
				filePath = &p
			}
			return nil
		})
		if strict {
			paths.checkSkipError(t, err, want)
			if filePath != nil {
				t.Errorf("strict walk delivered the file it could not place")
			}
			continue
		}
		if err != nil {
			t.Fatalf("lenient walk returned %v", err)
		}
		paths.checkSkips(t, skips, []wantSkip{want})
		if filePath == nil || *filePath != "" {
			t.Errorf("lenient walk delivered the file at %v, want the empty path", filePath)
		}
	}
}

// buildCleanOrphanImage holds a file whose parent has neither a record nor a
// thread, on a catalog that is otherwise sound: a true orphan, which loses
// nothing, as opposed to one made by damage.
const (
	orphanKeptCNID   = uint32(20)
	orphanKeptFile   = uint32(40)
	orphanLostParent = uint32(30)
	orphanLostFile   = uint32(50)
	orphanLostName   = "lost.txt"
	orphanLostLeaf   = packedFirstLeaf + 1
	orphanLostSlot   = 1
)

func buildCleanOrphanImage(tb testing.TB) []byte {
	tb.Helper()
	entries := []catalogEntry{
		{buildCatalogKey(1, "orphanvol"), buildFolderRecord(rootFolderCNID, 1)},
		{buildCatalogKey(rootFolderCNID, ""), buildThreadRecord(catalogRecordFolderThread, 1, "orphanvol")},
		{buildCatalogKey(rootFolderCNID, "kept"), buildFolderRecord(orphanKeptCNID, 1)},
		{buildCatalogKey(orphanKeptCNID, ""), buildThreadRecord(catalogRecordFolderThread, rootFolderCNID, "kept")},
		{buildCatalogKey(orphanKeptCNID, "a.txt"), buildFileRecord(orphanKeptFile)},
		{buildCatalogKey(orphanLostParent, orphanLostName), buildFileRecord(orphanLostFile)},
		{buildCatalogKey(orphanKeptFile, ""), buildThreadRecord(catalogRecordFileThread, orphanKeptCNID, "a.txt")},
		{buildCatalogKey(orphanLostFile, ""), buildThreadRecord(catalogRecordFileThread, orphanLostParent, orphanLostName)},
	}
	return layoutCatalogImage(packCatalogTree(tb, entries, validTreeNodeSize, validTreeRecordsPerLeaf))
}

// TestWalkPathsReportsOrphans (DEC-8): an orphan is delivered with an empty
// path in both modes and reported to OnSkip, which never heard of it before.
func TestWalkPathsReportsOrphans(t *testing.T) {
	img := buildCleanOrphanImage(t)
	want := wantSkip{at: SkipLocation{Node: orphanLostLeaf, Record: orphanLostSlot, Name: orphanLostName,
		CNID: orphanLostFile, ParentLow: orphanLostParent, ParentHigh: orphanLostParent},
		reason: SkipOrphan, errIs: ErrNotFound}
	wantPaths := map[uint32]string{rootFolderCNID: "/", orphanKeptCNID: "/kept", orphanKeptFile: "/kept/a.txt", orphanLostFile: ""}
	paths := walkKinds[0]

	for _, strict := range []bool{false, true} {
		got := paths.collect(openImage(t, img), strict)
		if got.err != nil {
			t.Fatalf("walk (strict %v) returned %v; an orphan loses nothing", strict, got.err)
		}
		paths.checkSkips(t, got.skips, []wantSkip{want})
		gotPaths := make(map[uint32]string)
		for i, r := range got.recs {
			gotPaths[r.CNID] = got.paths[i]
		}
		if !reflect.DeepEqual(gotPaths, wantPaths) {
			t.Errorf("walk (strict %v) delivered %v, want %v", strict, gotPaths, wantPaths)
		}
	}

	// Without OnSkip the walk is strict, and the orphan is recorded on the
	// Volume as WalkPaths has always recorded it.
	vol := openImage(t, img)
	if err := vol.WalkPaths(func(string, CatalogRecord) error { return nil }); err != nil {
		t.Fatalf("WalkPaths returned %v", err)
	}
	if !hasAnomaly(vol, anomalyOpWalkPath) {
		t.Errorf("no %q anomaly for the orphan: %+v", anomalyOpWalkPath, vol.Anomalies())
	}
}

// ---------------------------------------------------------------------------
// DEC-10 and DEC-11: no walk steps over a loss unless OnSkip hears of it
// ---------------------------------------------------------------------------

// anomalyOpCatalogWalk is the Op a catalog walk without OnSkip records the
// faults it recovered from under.
const anomalyOpCatalogWalk = "catalog" + anomalyOpWalkSuffix

// legacyWalks are the walks without options, each behind the paths walk's
// callback shape.
var legacyWalks = []struct {
	name    string
	catalog bool
	run     func(vol *Volume) (int, error)
}{
	{"WalkPaths", false, func(vol *Volume) (int, error) {
		n := 0
		return n, vol.WalkPaths(func(string, CatalogRecord) error { n++; return nil })
	}},
	{"WalkPathsContext", false, func(vol *Volume) (int, error) {
		n := 0
		return n, vol.WalkPathsContext(context.Background(), func(string, CatalogRecord) error { n++; return nil })
	}},
	{"PathRecords", false, func(vol *Volume) (int, error) {
		recs, err := vol.PathRecords()
		return len(recs), err
	}},
	{"WalkCatalog", true, func(vol *Volume) (int, error) {
		n := 0
		return n, vol.WalkCatalog(func(CatalogRecord) error { n++; return nil })
	}},
	{"WalkCatalogContext", true, func(vol *Volume) (int, error) {
		n := 0
		return n, vol.WalkCatalogContext(context.Background(), func(CatalogRecord) error { n++; return nil })
	}},
	{"CatalogRecords", true, func(vol *Volume) (int, error) {
		recs, err := vol.CatalogRecords()
		return len(recs), err
	}},
	{"zero WalkOptions", false, func(vol *Volume) (int, error) {
		n := 0
		return n, vol.WalkPathsWithOptions(context.Background(), WalkOptions{}, func(string, CatalogRecord) error { n++; return nil })
	}},
}

// TestWalksWithoutOnSkipAreStrict: the walks without options, and a walk whose
// options set no OnSkip, stepped over every loss and returned nil.
func TestWalksWithoutOnSkipAreStrict(t *testing.T) {
	ref := vtReference(t)
	for _, c := range validTreeDamageCases(t, ref) {
		t.Run(c.name, func(t *testing.T) {
			for _, lw := range legacyWalks {
				w := walkKinds[0]
				if lw.catalog {
					w = walkKinds[1]
				}
				vol := c.open(t)
				n, err := lw.run(vol)
				loss, lost := c.firstLoss()
				if lost {
					w.checkSkipError(t, err, c.skips[loss])
					continue
				}
				// Nothing was lost: the walk recovers through the index, delivers
				// everything a strict walk with options does, and records the
				// faults it recovered from on the Volume.
				if err != nil {
					t.Fatalf("%s returned %v; nothing was lost", lw.name, err)
				}
				if want := len(w.visible(c.delivered(ref, true))); n != want {
					t.Errorf("%s delivered %d records, want %d", lw.name, n, want)
				}
				if !hasAnomaly(vol, anomalyOpCatalogWalk) {
					t.Errorf("%s recorded no %q anomaly: %+v", lw.name, anomalyOpCatalogWalk, vol.Anomalies())
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// HFS-10: a lookup says "not found" only after a search that was whole
// ---------------------------------------------------------------------------

// wantSkipErr checks that err is a *SkipError for reason in tree.
func wantSkipErr(t *testing.T, what string, err error, tree BTree, reason SkipReason) *SkipError {
	t.Helper()
	var se *SkipError
	if !errors.As(err, &se) {
		t.Fatalf("%s returned %v, want a *SkipError for %s", what, err, reason)
	}
	if se.Reason != reason || se.At.Tree != tree {
		t.Errorf("%s: SkipError is %s in the %s tree, want %s in the %s tree: %v",
			what, se.Reason, se.At.Tree, reason, tree, err)
	}
	return se
}

func TestLookupsAfterAnIncompleteSearch(t *testing.T) {
	ref := vtReference(t)
	target := vtLocate(t, ref, validTreeFileCNID(5, 5))
	elsewhere := validTreeFileCNID(2, 3)

	t.Run("OpenCNID with the record's key unparseable", func(t *testing.T) {
		vol := openImage(t, buildValidTreeWith(t, func(n [][]byte) { corruptKeyLength(n[target.leaf], target.slot) }))
		_, err := vol.OpenCNID(target.rec.CNID)
		se := wantSkipErr(t, "OpenCNID", err, CatalogBTree, SkipBadRecord)
		if se.At.Node != target.leaf || se.At.Record != target.slot {
			t.Errorf("SkipError names node %d record %d, want node %d record %d",
				se.At.Node, se.At.Record, target.leaf, target.slot)
		}
		// Damage the lookup never needed does not touch it.
		if rec, err := vol.OpenCNID(elsewhere); err != nil || rec.CNID != elsewhere {
			t.Errorf("OpenCNID(%d), away from the damage, = %d, %v", elsewhere, rec.CNID, err)
		}
	})

	t.Run("OpenPath with the record undecodable", func(t *testing.T) {
		vol := openImage(t, buildValidTreeWith(t, func(n [][]byte) { corruptRecordType(n[target.leaf], target.slot) }))
		_, err := vol.OpenPath(validTreeFilePath(5, 5))
		se := wantSkipErr(t, "OpenPath", err, CatalogBTree, SkipDecodeError)
		if se.At.Name != validTreeFileName(5) {
			t.Errorf("SkipError names %q, want %q", se.At.Name, validTreeFileName(5))
		}
		if _, err := vol.OpenPath(validTreeFilePath(5, 4)); err != nil {
			t.Errorf("OpenPath of the record's undamaged neighbour: %v", err)
		}
	})

	t.Run("PathForCNID with a directory thread undecodable", func(t *testing.T) {
		img := buildValidCatalogImage(t)
		corruptLeafRecordType(t, img, buildCatalogKey(validTreeDirCNID(5), ""), "directory thread")
		vol := openImage(t, img)
		_, err := vol.PathForCNID(target.rec.CNID)
		wantSkipErr(t, "PathForCNID", err, CatalogBTree, SkipDecodeError)
	})

	t.Run("a clean miss is still not found", func(t *testing.T) {
		vol := openImage(t, buildValidCatalogImage(t))
		const absent = uint32(99999)
		if _, err := vol.OpenCNID(absent); !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenCNID(%d) = %v, want ErrNotFound", absent, err)
		}
		if _, err := vol.OpenPath("/dir05/nothing"); !errors.Is(err, ErrNotFound) {
			t.Errorf("OpenPath of an absent name = %v, want ErrNotFound", err)
		}
		if vol.AnomalyCount() != 0 {
			t.Errorf("clean misses recorded anomalies: %+v", vol.Anomalies())
		}
	})
}

// ---------------------------------------------------------------------------
// HFS-25: a key out of place does not end a keyed search early
// ---------------------------------------------------------------------------

// outOfPlaceParent is a parent CNID past every one the valid tree holds, so a
// key given it sorts after every record that follows it.
const outOfPlaceParent = uint32(0x7F000000)

// setKeyParent files the key in slot s of node under parent.
func setKeyParent(node []byte, s int, parent uint32) {
	const keyBody = catKeyLength + 2 // past the UInt16 key length
	binary.BigEndian.PutUint32(node[slotStart(node, s)+keyBody+catKeyParentID:], parent)
}

// outOfPlaceSibling finds a file at least two slots into its leaf with a
// sibling in slot 1, so damage to the sibling's key lies between where descent
// lands and the file.
func outOfPlaceSibling(tb testing.TB, ref []vtEntry) (target, sibling vtEntry) {
	tb.Helper()
	type place struct {
		leaf uint32
		slot int
	}
	at := make(map[place]vtEntry, len(ref))
	for _, e := range ref {
		at[place{e.leaf, e.slot}] = e
	}
	for _, e := range ref {
		if e.rec.Type != CatalogRecordFile || e.slot < 2 {
			continue
		}
		s := at[place{e.leaf, 1}]
		if s.rec.Type == CatalogRecordFile && s.keyParent() == e.keyParent() {
			return e, s
		}
	}
	tb.Fatal("the valid tree has no file two slots past a sibling in its leaf")
	return vtEntry{}, vtEntry{}
}

// TestKeyedSearchPastAKeyOutOfPlace: a keyed search stops at the first key
// past its target. A damaged key that sorted past the target but sat before it
// made a lookup answer "not found" and a directory listing end early, with the
// record still on the volume and nothing said.
func TestKeyedSearchPastAKeyOutOfPlace(t *testing.T) {
	checkSearchPastDamagedKeyParent(t, outOfPlaceParent)
}

// checkSearchPastDamagedKeyParent files a sibling ahead of a file under
// damagedParent, then looks the file up and lists their folder.
func checkSearchPastDamagedKeyParent(t *testing.T, damagedParent uint32) {
	t.Helper()
	ref := vtReference(t)
	target, sibling := outOfPlaceSibling(t, ref)
	parent := target.keyParent()
	vol := openImage(t, buildValidTreeWith(t, func(n [][]byte) { setKeyParent(n[sibling.leaf], sibling.slot, damagedParent) }))

	if rec, err := vol.OpenPath(target.path); err != nil || rec.CNID != target.rec.CNID {
		t.Errorf("OpenPath(%q) = CNID %d, %v; want CNID %d", target.path, rec.CNID, err, target.rec.CNID)
	}
	if rec, err := vol.OpenCNID(target.rec.CNID); err != nil || rec.CNID != target.rec.CNID {
		t.Errorf("OpenCNID(%d) = CNID %d, %v", target.rec.CNID, rec.CNID, err)
	}

	var want []uint32
	for _, e := range ref {
		if !e.isThread() && e.keyParent() == parent && e.rec.CNID != sibling.rec.CNID {
			want = append(want, e.rec.CNID)
		}
	}
	var got []uint32
	if err := vol.WalkDirCNID(parent, func(d DirEntry) error {
		got = append(got, d.CNID)
		return nil
	}); err != nil {
		t.Fatalf("WalkDirCNID(%d): %v", parent, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("WalkDirCNID(%d) listed %v; want every child but the damaged one, %v", parent, got, want)
	}
}

// ---------------------------------------------------------------------------
// HFS-15: hard links whose private directory cannot be searched
// ---------------------------------------------------------------------------

func TestHardLinkPrivateDirectoryUnreadable(t *testing.T) {
	img := buildLinkImage(t)
	corruptLeafRecordType(t, img, buildCatalogKey(rootFolderCNID, lnkPrivDirName), "private directory record")
	vol := openImage(t, img)

	// The inode is found by name in the private directory, and the CNID is
	// only a fallback for a volume that has none. A directory that could not
	// be read is not one that is absent: resolving by CNID then could land on
	// an unrelated record. The second call checks that the failed search was
	// not remembered as "no private directory".
	for i := range 2 {
		_, err := vol.OpenCNID(lnkHardCNID)
		wantSkipErr(t, fmt.Sprintf("OpenCNID of the hard link, call %d,", i+1), err, CatalogBTree, SkipDecodeError)
	}
}

// ---------------------------------------------------------------------------
// HFS-16: extents overflow records that do not decode
// ---------------------------------------------------------------------------

// extOverflowNode and extOverflowRecordSize are where
// buildExtentsOverflowTestImage puts its one overflow record, and how long it
// is: a 12-byte key and a 64-byte extent record.
const (
	extOverflowBlock      = 3
	extOverflowNodeSize   = 512
	extOverflowNode       = 2
	extOverflowFileCNID   = uint32(101)
	extOverflowKeySize    = 12
	extOverflowRecordSize = extOverflowKeySize + 64
	shortExtentPayload    = 10
)

func TestExtentsOverflowRecordUndecodable(t *testing.T) {
	img := buildExtentsOverflowTestImage(t, true)
	node := img[extOverflowBlock*4096+extOverflowNode*extOverflowNodeSize:][:extOverflowNodeSize]
	// End the record early by moving the free-space offset, so its extent
	// record is too short to decode while its key still parses.
	start := slotStart(node, 0)
	if got := slotStart(node, 1) - start; got != extOverflowRecordSize {
		t.Fatalf("fixture changed: overflow record is %d bytes, want %d", got, extOverflowRecordSize)
	}
	setSlotStart(node, 1, uint16(start+extOverflowKeySize+shortExtentPayload))
	vol := openImage(t, img)

	_, err := vol.ResolveDataForkExtents(extOverflowFileCNID)
	se := wantSkipErr(t, "ResolveDataForkExtents", err, ExtentsBTree, SkipDecodeError)
	if errors.Is(err, ErrMissingExtent) {
		t.Errorf("the error claims a missing extent when the extent record was there and did not decode: %v", err)
	}
	if se.At.Node != extOverflowNode || se.At.Record != 0 {
		t.Errorf("SkipError names node %d record %d, want node %d record 0", se.At.Node, se.At.Record, extOverflowNode)
	}
}

// ---------------------------------------------------------------------------
// HFS-7: a directory listing whose keyed descent degrades part-way
// ---------------------------------------------------------------------------

// TestWalkDirDeliversEachEntryOnce swaps two slot offsets in the third leaf of
// a directory's run. The offsets still name every record, which a full scan
// accepts, but keyed descent wants them in key order and falls back to the
// full scan after delivering the first two leaves of the run, which then
// delivered those entries again.
func TestWalkDirDeliversEachEntryOnce(t *testing.T) {
	ref := vtReference(t)
	leaf := vtLocate(t, ref, validTreeFileCNID(5, 5)).leaf
	vol := openImage(t, buildValidTreeWith(t, func(n [][]byte) {
		a, b := slotStart(n[leaf], 0), slotStart(n[leaf], 1)
		setSlotStart(n[leaf], 0, uint16(b))
		setSlotStart(n[leaf], 1, uint16(a))
	}))

	seen := map[string]int{}
	if err := vol.WalkDirCNID(validTreeDirCNID(5), func(e DirEntry) error {
		seen[e.Name]++
		return nil
	}); err != nil {
		t.Fatalf("WalkDirCNID: %v", err)
	}
	if len(seen) != validTreeFilesPerDir {
		t.Errorf("listed %d names, want %d: %v", len(seen), validTreeFilesPerDir, seen)
	}
	for name, n := range seen {
		if n != 1 {
			t.Errorf("%q delivered %d times, want once", name, n)
		}
	}
}

// listDir runs WalkDirWithOptions, collecting entry names and skips.
func listDir(vol *Volume, path string, opts WalkOptions) (names []string, skips []skipCall, err error) {
	if opts.OnSkip == nil && !opts.StopOnReadError {
		opts.OnSkip = func(p string, at SkipLocation, reason SkipReason, err error) error {
			skips = append(skips, skipCall{p, at, reason, err})
			return nil
		}
	}
	err = vol.WalkDirWithOptions(context.Background(), path, opts, func(e DirEntry) error {
		names = append(names, e.Name)
		return nil
	})
	return names, skips, err
}

// TestWalkDirWithOptions: a listing that met a record it could not decode
// returned the rest as if the directory were whole.
func TestWalkDirWithOptions(t *testing.T) {
	ref := vtReference(t)
	target := vtLocate(t, ref, validTreeFileCNID(5, 5))
	dir := "/" + validTreeDirName(5)
	open := func(t *testing.T) *Volume {
		return openImage(t, buildValidTreeWith(t, func(n [][]byte) { corruptRecordType(n[target.leaf], target.slot) }))
	}
	wantAt := SkipLocation{Node: target.leaf, Record: target.slot, Name: validTreeFileName(5),
		ParentLow: validTreeDirCNID(5), ParentHigh: validTreeDirCNID(5)}
	wantPath := validTreeFilePath(5, 5)

	t.Run("strict", func(t *testing.T) {
		strict := map[string]func(*Volume) error{
			"WalkDir": func(v *Volume) error { return v.WalkDir(dir, func(DirEntry) error { return nil }) },
			"ReadDir": func(v *Volume) error { _, err := v.ReadDir(dir); return err },
			"WalkDirCNID": func(v *Volume) error {
				return v.WalkDirCNID(validTreeDirCNID(5), func(DirEntry) error { return nil })
			},
			"ReadDirCNID": func(v *Volume) error { _, err := v.ReadDirCNID(validTreeDirCNID(5)); return err },
			"zero WalkOptions": func(v *Volume) error {
				_, _, err := listDir(v, dir, WalkOptions{StopOnReadError: true})
				return err
			},
		}
		for name, run := range strict {
			se := wantSkipErr(t, name, run(open(t)), CatalogBTree, SkipDecodeError)
			if se.At != wantAt {
				t.Errorf("%s: SkipError at %+v, want %+v", name, se.At, wantAt)
			}
		}

		called := false
		_, _, err := listDir(open(t), dir, WalkOptions{StopOnReadError: true,
			OnSkip: func(string, SkipLocation, SkipReason, error) error { called = true; return nil }})
		if se := wantSkipErr(t, "StopOnReadError with OnSkip", err, CatalogBTree, SkipDecodeError); se.Path != wantPath {
			t.Errorf("SkipError names path %q, want %q", se.Path, wantPath)
		}
		if called {
			t.Error("OnSkip was called for the loss a strict listing returned")
		}
	})

	t.Run("lenient", func(t *testing.T) {
		vol := open(t)
		names, skips, err := listDir(vol, dir, WalkOptions{})
		if err != nil {
			t.Fatalf("lenient listing returned %v", err)
		}
		if len(names) != validTreeFilesPerDir-1 {
			t.Errorf("delivered %d entries, want %d: %v", len(names), validTreeFilesPerDir-1, names)
		}
		if len(skips) != 1 {
			t.Fatalf("OnSkip called %d times, want once: %+v", len(skips), skips)
		}
		s := skips[0]
		if s.path != wantPath || s.at != wantAt || s.reason != SkipDecodeError || s.err == nil {
			t.Errorf("OnSkip got (%q, %+v, %s, %v), want (%q, %+v, %s, an error)",
				s.path, s.at, s.reason, s.err, wantPath, wantAt, SkipDecodeError)
		}
		if vol.AnomalyCount() != 0 {
			t.Errorf("a listing with OnSkip recorded anomalies on the Volume: %+v", vol.Anomalies())
		}
	})

	t.Run("an error from OnSkip stops the listing", func(t *testing.T) {
		stop := errors.New("stop here")
		_, _, err := listDir(open(t), dir, WalkOptions{OnSkip: func(string, SkipLocation, SkipReason, error) error { return stop }})
		if err != stop {
			t.Errorf("listing returned %v, want the callback's error unchanged", err)
		}
	})

	t.Run("damage elsewhere met by a full read", func(t *testing.T) {
		// Disorder in the listed directory's own leaf stops keyed descent, so
		// the listing reads the whole catalog, and meets a bad key in another
		// directory. That cannot cost this listing an entry.
		elsewhere := vtLocate(t, ref, validTreeFileCNID(2, 5))
		vol := openImage(t, buildValidTreeWith(t, func(n [][]byte) {
			a, b := slotStart(n[target.leaf], 0), slotStart(n[target.leaf], 1)
			setSlotStart(n[target.leaf], 0, uint16(b))
			setSlotStart(n[target.leaf], 1, uint16(a))
			corruptKeyLength(n[elsewhere.leaf], elsewhere.slot)
		}))
		names, skips, err := listDir(vol, dir, WalkOptions{StopOnReadError: true})
		if err != nil {
			t.Fatalf("strict listing returned %v for damage in another directory", err)
		}
		if len(names) != validTreeFilesPerDir || len(skips) != 0 {
			t.Errorf("delivered %d entries with skips %+v, want %d and none", len(names), skips, validTreeFilesPerDir)
		}
		if !hasAnomaly(vol, anomalyOpCatalogWalk) {
			t.Errorf("the bad key the full read met was not recorded: %+v", vol.Anomalies())
		}
	})
}

// buildUnnamedChildImage holds a directory with one named file and one file
// record whose key has no name.
const (
	unnamedDirCNID   = uint32(20)
	unnamedDirName   = "dir"
	unnamedFileCNID  = uint32(41)
	unnamedNamedCNID = uint32(40)
)

func buildUnnamedChildImage(tb testing.TB) []byte {
	tb.Helper()
	entries := []catalogEntry{
		{buildCatalogKey(1, "unnamedvol"), buildFolderRecord(rootFolderCNID, 1)},
		{buildCatalogKey(rootFolderCNID, ""), buildThreadRecord(catalogRecordFolderThread, 1, "unnamedvol")},
		{buildCatalogKey(rootFolderCNID, unnamedDirName), buildFolderRecord(unnamedDirCNID, 2)},
		{buildCatalogKey(unnamedDirCNID, ""), buildThreadRecord(catalogRecordFolderThread, rootFolderCNID, unnamedDirName)},
		{buildCatalogKey(unnamedDirCNID, ""), buildFileRecord(unnamedFileCNID)},
		{buildCatalogKey(unnamedDirCNID, "a.txt"), buildFileRecord(unnamedNamedCNID)},
		{buildCatalogKey(unnamedNamedCNID, ""), buildThreadRecord(catalogRecordFileThread, unnamedDirCNID, "a.txt")},
	}
	return layoutCatalogImage(packCatalogTree(tb, entries, validTreeNodeSize, validTreeRecordsPerLeaf))
}

// TestWalkDirReportsUnnamedChild: a child with no name was left out of the
// listing without a word.
func TestWalkDirReportsUnnamedChild(t *testing.T) {
	img := buildUnnamedChildImage(t)
	dir := "/" + unnamedDirName

	se := wantSkipErr(t, "WalkDir", openImage(t, img).WalkDir(dir, func(DirEntry) error { return nil }), CatalogBTree, SkipUnnamed)
	if se.At.CNID != unnamedFileCNID {
		t.Errorf("SkipError names CNID %d, want %d", se.At.CNID, unnamedFileCNID)
	}

	names, skips, err := listDir(openImage(t, img), dir, WalkOptions{})
	if err != nil {
		t.Fatalf("lenient listing returned %v", err)
	}
	if !reflect.DeepEqual(names, []string{"a.txt"}) {
		t.Errorf("delivered %v, want [a.txt]", names)
	}
	if len(skips) != 1 || skips[0].reason != SkipUnnamed || skips[0].at.CNID != unnamedFileCNID {
		t.Errorf("skips = %+v, want one %s for CNID %d", skips, SkipUnnamed, unnamedFileCNID)
	}
}

// ---------------------------------------------------------------------------
// HFS-9: attribute records that do not decode
// ---------------------------------------------------------------------------

// Where buildXAttrImage puts its attributes leaf, and which slot holds what.
const (
	xaLeafNode      = uint32(1)
	xaSlotInline    = 0 // xaInlineCNID's one attribute
	xaSlotFork      = 1 // xaForkCNID's fork-data record
	xaSlotExtension = 2 // ... and its extension record
	xaSlotB         = 4 // xaManyCNID's "b.attr"
	xaSlotC         = 5 // xaManyCNID's "c.attr", the leaf's last record
	xaAttrCount     = 5 // attributes on the volume
)

func xaLeaf(img []byte) []byte {
	off := int(xaAttrBlock)*int(xaBlockSize) + int(xaLeafNode)*int(xaNodeSize)
	return img[off : off+int(xaNodeSize)]
}

// xaDamage is one way to damage one attribute record, and what it costs.
type xaDamage struct {
	name   string
	cnid   uint32 // the file whose attribute is lost
	attr   string // ... and which; "" when the key itself is lost
	slot   int
	reason SkipReason
	mutate func(leaf []byte)
}

func xaDamageCases() []xaDamage {
	return []xaDamage{
		{"inline value longer than its record", xaInlineCNID, xaInlineName, xaSlotInline, SkipDecodeError, func(l []byte) {
			body := hfsPlusBodyAt(l, xaSlotInline)
			binary.BigEndian.PutUint32(l[body+12:], uint32(len(xaInlineValue)+1))
		}},
		{"unknown record type", xaManyCNID, "b.attr", xaSlotB, SkipDecodeError, func(l []byte) { corruptRecordType(l, xaSlotB) }},
		{"extension record of unknown type", xaForkCNID, xaForkName, xaSlotExtension, SkipDecodeError, func(l []byte) {
			corruptRecordType(l, xaSlotExtension)
		}},
		// The extension record after it has no fork-data record to extend, and
		// is not reported a second time.
		{"fork-data record of unknown type", xaForkCNID, xaForkName, xaSlotFork, SkipDecodeError, func(l []byte) {
			corruptRecordType(l, xaSlotFork)
		}},
		{"record too short for its header", xaManyCNID, "c.attr", xaSlotC, SkipDecodeError, func(l []byte) {
			const shortPayload = attrInlineHeaderSize - 6
			setSlotStart(l, xaSlotC+1, uint16(hfsPlusBodyAt(l, xaSlotC)+shortPayload))
		}},
		{"key unparseable", xaManyCNID, "", xaSlotB, SkipBadRecord, func(l []byte) { corruptKeyLength(l, xaSlotB) }},
	}
}

func (c xaDamage) open(t *testing.T) *Volume {
	img := buildXAttrImage(t)
	c.mutate(xaLeaf(img))
	return openImage(t, img)
}

func (c xaDamage) checkAt(t *testing.T, what string, err error) {
	t.Helper()
	se := wantSkipErr(t, what, err, AttributesBTree, c.reason)
	if se.At.Node != xaLeafNode || se.At.Record != c.slot || se.At.Name != c.attr {
		t.Errorf("%s: SkipError at node %d record %d name %q, want node %d record %d name %q",
			what, se.At.Node, se.At.Record, se.At.Name, xaLeafNode, c.slot, c.attr)
	}
}

// TestXAttrRecordDamage: every attribute API stepped over a record it could not
// decode, so a damaged attribute read as absent, or as shorter than it is.
func TestXAttrRecordDamage(t *testing.T) {
	for _, c := range xaDamageCases() {
		t.Run(c.name, func(t *testing.T) {
			_, err := c.open(t).ListXAttrs(c.cnid)
			c.checkAt(t, "ListXAttrs", err)

			c.checkAt(t, "WalkXAttrs", c.open(t).WalkXAttrs(func(XAttr) error { return nil }))

			if c.attr != "" {
				_, err = c.open(t).GetXAttr(c.cnid, c.attr)
				c.checkAt(t, "GetXAttr", err)
				_, err = c.open(t).ReadXAttr(c.cnid, c.attr)
				c.checkAt(t, "ReadXAttr", err)
			}
		})
	}

	// A lookup by name is not charged with another attribute's damage.
	b := xaDamageCases()[1]
	vol := b.open(t)
	if a, err := vol.GetXAttr(xaManyCNID, "a.attr"); err != nil || a.Name != "a.attr" {
		t.Errorf("GetXAttr of an undamaged neighbour = %+v, %v", a, err)
	}
	if v, err := vol.ReadXAttr(xaManyCNID, "c.attr"); err != nil || string(v) != "CCC" {
		t.Errorf("ReadXAttr of an undamaged neighbour = %q, %v", v, err)
	}
	if _, err := vol.GetXAttr(xaManyCNID, "d.attr"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetXAttr of an absent name next to unrelated damage = %v, want ErrNotFound", err)
	}
}

// walkXAttrsCollect runs WalkXAttrsWithOptions, collecting attributes and skips.
func walkXAttrsCollect(vol *Volume, strict bool) (attrs []XAttr, skips []skipCall, err error) {
	err = vol.WalkXAttrsWithOptions(context.Background(), WalkOptions{
		StopOnReadError: strict,
		OnSkip: func(p string, at SkipLocation, reason SkipReason, err error) error {
			skips = append(skips, skipCall{p, at, reason, err})
			return nil
		},
	}, func(a XAttr) error {
		attrs = append(attrs, a)
		return nil
	})
	return attrs, skips, err
}

func TestWalkXAttrsWithOptions(t *testing.T) {
	var want []XAttr
	if err := openXAttrFixture(t).WalkXAttrs(func(a XAttr) error { want = append(want, a); return nil }); err != nil {
		t.Fatalf("WalkXAttrs on the sound fixture: %v", err)
	}
	if len(want) != xaAttrCount {
		t.Fatalf("sound fixture holds %d attributes, want %d", len(want), xaAttrCount)
	}
	for _, strict := range []bool{false, true} {
		got, skips, err := walkXAttrsCollect(openXAttrFixture(t), strict)
		if err != nil || len(skips) != 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("sound fixture (strict %v): %d attributes, skips %+v, err %v; want WalkXAttrs's %d", strict, len(got), skips, err, len(want))
		}
	}

	for _, c := range xaDamageCases() {
		t.Run(c.name, func(t *testing.T) {
			vol := c.open(t)
			got, skips, err := walkXAttrsCollect(vol, false)
			if err != nil {
				t.Fatalf("lenient walk returned %v", err)
			}
			if len(skips) != 1 {
				t.Fatalf("OnSkip called %d times, want once: %+v", len(skips), skips)
			}
			s := skips[0]
			if s.reason != c.reason || s.err == nil || s.at.Tree != AttributesBTree || s.at.Node != xaLeafNode ||
				s.at.Record != c.slot || s.at.Name != c.attr {
				t.Errorf("OnSkip got (%+v, %s, %v), want %s at node %d record %d name %q",
					s.at, s.reason, s.err, c.reason, xaLeafNode, c.slot, c.attr)
			}
			if len(got) != xaAttrCount-1 {
				t.Errorf("delivered %d attributes, want %d: %+v", len(got), xaAttrCount-1, got)
			}
			for _, a := range got {
				if a.CNID == c.cnid && (a.Name == c.attr || c.attr == "" && a.Name == "b.attr") {
					t.Errorf("the lost attribute was delivered: %+v", a)
				}
			}
			if vol.AnomalyCount() != 0 {
				t.Errorf("a walk with OnSkip recorded anomalies on the Volume: %+v", vol.Anomalies())
			}

			called := false
			err = c.open(t).WalkXAttrsWithOptions(context.Background(), WalkOptions{StopOnReadError: true,
				OnSkip: func(string, SkipLocation, SkipReason, error) error { called = true; return nil }},
				func(XAttr) error { return nil })
			c.checkAt(t, "strict walk", err)
			if called {
				t.Error("OnSkip was called for the loss a strict walk returned")
			}

			stop := errors.New("stop here")
			err = c.open(t).WalkXAttrsWithOptions(context.Background(), WalkOptions{
				OnSkip: func(string, SkipLocation, SkipReason, error) error { return stop }},
				func(XAttr) error { return nil })
			if err != stop {
				t.Errorf("walk returned %v, want OnSkip's error unchanged", err)
			}
		})
	}
}

// TestXAttrNilVolume: ReadXAttr on a nil volume said the attribute was absent.
func TestXAttrNilVolume(t *testing.T) {
	var vol *Volume
	if _, err := vol.ReadXAttr(xaInlineCNID, xaInlineName); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("ReadXAttr on a nil volume = %v, want an error that is not ErrNotFound", err)
	}
	if _, err := vol.GetXAttr(xaInlineCNID, xaInlineName); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("GetXAttr on a nil volume = %v, want an error that is not ErrNotFound", err)
	}
}

// TestSkipLocationTree pins the tree a fault names and how its message reads.
func TestSkipLocationTree(t *testing.T) {
	for tree, want := range map[BTree]string{CatalogBTree: "catalog", ExtentsBTree: "extents",
		AttributesBTree: "attributes", NoBTree: "allocation"} {
		if tree.String() != want {
			t.Errorf("BTree(%d).String() = %q, want %q", tree, tree.String(), want)
		}
	}
	msg := (&SkipError{At: SkipLocation{Tree: NoBTree, Block: 77, Record: wholeNode}, Reason: SkipReadError,
		Err: errInjectedRead}).Error()
	if !bytes.Contains([]byte(msg), []byte("allocation block 77")) {
		t.Errorf("message %q does not name the block", msg)
	}
	msg = (&SkipError{At: SkipLocation{Tree: ExtentsBTree, Node: 4, Record: 2}, Reason: SkipBadRecord,
		Err: ErrInvalidBTreeKey}).Error()
	if !bytes.Contains([]byte(msg), []byte("extents node 4 record 2")) {
		t.Errorf("message %q does not name the tree and node", msg)
	}
	if !errors.Is(&SkipError{Err: errInjectedRead}, errInjectedRead) {
		t.Errorf("SkipError does not unwrap")
	}
}

// ---------------------------------------------------------------------------
// HFS-18: a compressed file reads as its contents, or fails
// ---------------------------------------------------------------------------

// Where buildDecmpfsImage puts its records: each tree has one leaf, node 1.
const (
	dcLeafNode       = uint32(1)
	dcAttrSlotInline = 0 // dcInlineCNID's com.apple.decmpfs
	dcCatSlotInline  = 2 // dcInlineCNID's file record, the catalog leaf's last

	// ufCompressedFlag is UF_COMPRESSED from <sys/stat.h>, in the BSD owner
	// flags: decmpfs holds the file's contents.
	ufCompressedFlag = 0x20
	ownerFlagsAt     = catPermissions + bsdOwnerFlags
)

func dcLeaf(img []byte, treeBlock uint32) []byte {
	off := int(treeBlock)*int(dcBlockSize) + int(dcLeafNode)*int(dcNodeSize)
	return img[off : off+int(dcNodeSize)]
}

// TestDecmpfsAttributeDamage: an attribute that did not decode, or did not
// hold a decmpfs header, read as "not compressed", so the file read as empty.
func TestDecmpfsAttributeDamage(t *testing.T) {
	for _, c := range []struct {
		name   string
		mutate func(attrLeaf []byte)
	}{
		{"inline value longer than its record", func(l []byte) {
			at := hfsPlusBodyAt(l, dcAttrSlotInline) + attrInlineSizeOffset
			binary.BigEndian.PutUint32(l[at:], binary.BigEndian.Uint32(l[at:])+1)
		}},
		{"value is not a decmpfs header", func(l []byte) {
			l[hfsPlusBodyAt(l, dcAttrSlotInline)+attrInlineHeaderSize] ^= 0xFF // the magic's first byte
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			img := buildDecmpfsImage(t)
			c.mutate(dcLeaf(img, dcAttrBlock))
			vol := openImage(t, img)

			rec, err := vol.OpenCNID(dcInlineCNID)
			if err == nil {
				t.Fatalf("OpenCNID = %d-byte file, compressed %v, nil error; want a *SkipError",
					rec.DataFork.LogicalSize, rec.Compressed)
			}
			se := wantSkipErr(t, "OpenCNID", err, AttributesBTree, SkipDecodeError)
			if se.At.Node != dcLeafNode || se.At.Record != dcAttrSlotInline || se.At.Name != decmpfsAttrName {
				t.Errorf("SkipError at node %d record %d name %q, want node %d record %d name %q",
					se.At.Node, se.At.Record, se.At.Name, dcLeafNode, dcAttrSlotInline, decmpfsAttrName)
			}
			_, err = vol.OpenFileByCNID(dcInlineCNID)
			wantSkipErr(t, "OpenFileByCNID", err, AttributesBTree, SkipDecodeError)

			// The other file's attribute is sound, and a listing needs nothing
			// decmpfs decides.
			if rec, err := vol.OpenCNID(dcUnsupportedCNID); err != nil || !rec.Compressed {
				t.Errorf("OpenCNID of the undamaged file = compressed %v, %v", rec.Compressed, err)
			}
			names, skips, err := listDir(vol, "/", WalkOptions{})
			if err != nil || len(skips) != 0 || len(names) != 2 {
				t.Errorf("listing / = %q, skips %+v, %v; want both files", names, skips, err)
			}
		})
	}
}

// TestCompressedFlagWithoutAttribute: a file flagged UF_COMPRESSED whose
// decmpfs attribute is gone read as an empty file.
func TestCompressedFlagWithoutAttribute(t *testing.T) {
	open := func(t *testing.T, flagged bool) *Volume {
		img := buildDecmpfsImage(t)
		// File the attribute under the CNID between the two files', so key
		// order holds and it belongs to no file.
		attr := dcLeaf(img, dcAttrBlock)
		binary.BigEndian.PutUint32(attr[slotStart(attr, dcAttrSlotInline)+4:], dcInlineCNID+1)
		if flagged {
			cat := dcLeaf(img, dcCatalogBlock)
			cat[hfsPlusBodyAt(cat, dcCatSlotInline)+ownerFlagsAt] |= ufCompressedFlag
		}
		return openImage(t, img)
	}

	rec, err := open(t, true).OpenCNID(dcInlineCNID)
	if err == nil {
		t.Errorf("OpenCNID of a flagged file with no attribute = %d bytes, compressed %v, nil error",
			rec.DataFork.LogicalSize, rec.Compressed)
	} else if !IsCorrupt(err) {
		t.Errorf("OpenCNID = %v, want an error IsCorrupt accepts", err)
	}
	if _, err := open(t, true).OpenFileByCNID(dcInlineCNID); err == nil {
		t.Error("OpenFileByCNID of a flagged file with no attribute succeeded")
	}

	// Without the flag, an empty data fork and no attribute is an empty file.
	rec, err = open(t, false).OpenCNID(dcInlineCNID)
	if err != nil || rec.Compressed || rec.DataFork.LogicalSize != 0 {
		t.Errorf("unflagged file = %d bytes, compressed %v, %v; want an empty uncompressed file",
			rec.DataFork.LogicalSize, rec.Compressed, err)
	}
}

// errCodecPanicked marks a codec call that panicked instead of returning.
var errCodecPanicked = errors.New("codec call panicked")

func codecCall(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v", errCodecPanicked, r)
		}
	}()
	return f()
}

func wantCorruptNoPanic(t *testing.T, what string, err error) {
	t.Helper()
	switch {
	case errors.Is(err, errCodecPanicked):
		t.Errorf("%s: %v", what, err)
	case err == nil:
		t.Errorf("%s: accepted", what)
	case !IsCorrupt(err):
		t.Errorf("%s: %v, want an error IsCorrupt accepts", what, err)
	}
}

// TestDecmpfsInlineOutputSize: an inline payload that decoded to more than the
// file's size was cut down to it, and a codec's count was trusted.
func TestDecmpfsInlineOutputSize(t *testing.T) {
	vol := &Volume{maxAlloc: DefaultMaxAlloc}
	payload := bytes.Repeat([]byte("inline payload; "), 40)
	size := uint64(len(payload))
	const excess = 10

	badSum := zlibCompress(t, payload)
	badSum[len(badSum)-1] ^= 0xFF // the Adler-32 trailer's last byte

	for _, c := range []struct {
		name string
		h    decmpfsHeader
		raw  []byte
	}{
		{"zlib stream longer than the file", decmpfsHeader{CompressionZlibInline, size - excess}, zlibCompress(t, payload)},
		{"stored chunk longer than the file", decmpfsHeader{CompressionZlibInline, size - excess}, append([]byte{0x0F}, payload...)},
		{"zlib checksum wrong", decmpfsHeader{CompressionZlibInline, size}, badSum},
	} {
		got, err := vol.decodeInlinePayload(c.h, c.raw)
		if err == nil {
			t.Errorf("%s: decoded %d bytes, nil error", c.name, len(got))
		}
	}

	const codecType = uint32(9998)
	for _, c := range []struct {
		name  string
		count func(dst []byte) int
	}{
		{"codec short", func(dst []byte) int { return len(dst) - 1 }},
		{"codec claims more than dst holds", func(dst []byte) int { return len(dst) + 1 }},
	} {
		vol.RegisterDecompressor(codecType, DecompressorFunc(func(dst, src []byte) (int, error) {
			copy(dst, src)
			return c.count(dst), nil
		}))
		err := codecCall(func() error {
			_, err := vol.decodeInlinePayload(decmpfsHeader{codecType, size}, payload)
			return err
		})
		wantCorruptNoPanic(t, c.name, err)
	}
}

// TestDecmpfsForkPayloadDamage: the resource-fork path cut chunks down to
// size, replaced the codec's error, and read a bad data offset as 0x100.
func TestDecmpfsForkPayloadDamage(t *testing.T) {
	payload := dcfPayload()
	size := uint64(len(payload))

	t.Run("raw chunk longer than its data", func(t *testing.T) {
		padded := func(_ testing.TB, in []byte) []byte { return append(append([]byte(nil), in...), 0xAB) }
		fork := buildDecmpfsResourceForkEnc(t, payload, resourceHeaderSize, padded)
		vol := openDecmpfsForkVolume(t, CompressionRawFork, payload, fork)
		_, err := vol.OpenFileByCNID(dcfCNID)
		wantCorruptNoPanic(t, "OpenFileByCNID", err)
	})

	t.Run("codec claims more than dst holds", func(t *testing.T) {
		fork := buildDecmpfsResourceForkEnc(t, payload, resourceHeaderSize, rawChunk)
		vol := openDecmpfsForkVolume(t, CompressionLZFSEFork, payload, fork)
		vol.RegisterDecompressor(CompressionLZFSEFork, DecompressorFunc(func(dst, src []byte) (int, error) {
			return copy(dst, src) + 1, nil
		}))
		err := codecCall(func() error {
			_, err := vol.OpenFileByCNID(dcfCNID)
			return err
		})
		wantCorruptNoPanic(t, "OpenFileByCNID", err)
	})

	t.Run("codec error kept", func(t *testing.T) {
		said := errors.New("the codec's own reason")
		_, err := decodeDecmpfsResourceFork(buildDecmpfsResourceFork(t, payload), size,
			func([]byte, int) ([]byte, error) { return nil, said })
		if !errors.Is(err, said) || !IsCorrupt(err) {
			t.Errorf("decodeDecmpfsResourceFork = %v; want it to wrap both the codec's error and ErrCorrupt", err)
		}
	})

	for _, c := range []struct {
		name   string
		offset func(fork []byte) uint32
	}{
		{"data offset past the fork", func(fork []byte) uint32 { return uint32(len(fork)) }},
		{"data offset zero", func([]byte) uint32 { return 0 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			fork := buildDecmpfsResourceFork(t, payload)
			binary.BigEndian.PutUint32(fork[resourceDataOffsetField:], c.offset(fork))
			got, err := decodeDecmpfsResourceFork(fork, size, inflateZlib)
			if err == nil {
				t.Errorf("decoded %d bytes from the conventional offset, nil error", len(got))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// HFS-19: a file record too short for its forks
// ---------------------------------------------------------------------------

func TestFileRecordShorterThanItsForks(t *testing.T) {
	whole := buildFileRecord(validTreeFileCNID(0, 0))
	for _, n := range []int{catFolderRecordSize, catRsrcFork, catFileRecordSize - 1} {
		rec, err := decodeCatalogRecord(CatalogKey{ParentCNID: rootFolderCNID}, whole[:n])
		if err == nil {
			t.Errorf("a %d-byte file record decoded, resource fork %+v", n, rec.RsrcFork)
		}
	}

	// Through a lookup: the catalog leaf's last record loses its resource fork.
	img := buildDecmpfsImage(t)
	cat := dcLeaf(img, dcCatalogBlock)
	setSlotStart(cat, dcCatSlotInline+1, uint16(hfsPlusBodyAt(cat, dcCatSlotInline)+catRsrcFork))
	_, err := openImage(t, img).OpenCNID(dcInlineCNID)
	se := wantSkipErr(t, "OpenCNID", err, CatalogBTree, SkipDecodeError)
	if se.At.Node != dcLeafNode || se.At.Record != dcCatSlotInline {
		t.Errorf("SkipError at node %d record %d, want node %d record %d", se.At.Node, se.At.Record, dcLeafNode, dcCatSlotInline)
	}
}

// ---------------------------------------------------------------------------
// HFS-20: a fork whose extents end before its data does
// ---------------------------------------------------------------------------

const (
	seCNID     = uint32(101)
	seName     = "short.bin"
	seDataAt   = uint32(1) // between the volume header and the catalog
	seBlocks   = uint32(1)
	seNodeSize = uint16(1024)
	seHeld     = int64(seBlocks) * int64(fixtureBlockSize)
	seSize     = uint64(2 * seHeld) // twice what its one extent holds
)

func buildShortExtentsImage(tb testing.TB) []byte {
	tb.Helper()
	nodes, nodeSize := packCatalogTree(tb, []catalogEntry{
		{buildCatalogKey(1, "shortvol"), buildFolderRecord(rootFolderCNID, 1)},
		{buildCatalogKey(rootFolderCNID, ""), buildThreadRecord(catalogRecordFolderThread, 1, "shortvol")},
		{buildCatalogKey(rootFolderCNID, seName), buildFileRecordWithFork(seCNID, seSize, seDataAt, seBlocks, seBlocks)},
		{buildCatalogKey(seCNID, ""), buildThreadRecord(catalogRecordFileThread, rootFolderCNID, seName)},
	}, seNodeSize, 4)
	img := layoutCatalogImage(nodes, nodeSize)
	data := img[int64(seDataAt)*int64(fixtureBlockSize):][:seHeld]
	for i := range data {
		data[i] = byte(i % 251)
	}
	return img
}

// TestForkExtentsShorterThanFile: reading such a fork ended early with io.EOF,
// ReadAll returned what the extents held as the whole file, and the ranges
// were cut down to the extents.
func TestForkExtentsShorterThanFile(t *testing.T) {
	vol := openImage(t, buildShortExtentsImage(t))
	f, err := vol.OpenFileByCNID(seCNID)
	if err != nil {
		t.Fatalf("OpenFileByCNID: %v", err)
	}

	// What the extent holds still reads.
	held := make([]byte, seHeld)
	if n, err := f.ReadAt(held, 0); int64(n) != seHeld || err != nil && err != io.EOF {
		t.Errorf("ReadAt of the extent's bytes = %d, %v", n, err)
	}
	if n, err := f.ReadAt(make([]byte, 16), seHeld); !errors.Is(err, ErrMissingExtent) {
		t.Errorf("ReadAt past the extents = %d, %v; want ErrMissingExtent", n, err)
	}
	if got, err := f.ReadAll(); !errors.Is(err, ErrMissingExtent) {
		t.Errorf("ReadAll = %d of %d bytes, %v; want ErrMissingExtent", len(got), seSize, err)
	}
	if rs, err := vol.DataForkRanges(seCNID); !errors.Is(err, ErrMissingExtent) {
		t.Errorf("DataForkRanges = %+v, %v; want ErrMissingExtent", rs, err)
	}

	t.Run("fork-backed attribute", func(t *testing.T) {
		a, err := openXAttrFixture(t).GetXAttr(xaForkCNID, xaForkName)
		if err != nil {
			t.Fatalf("GetXAttr on the sound fixture: %v", err)
		}
		var blocks uint64
		for _, e := range a.Extents {
			blocks += uint64(e.BlockCount)
		}
		img := buildXAttrImage(t)
		leaf := xaLeaf(img)
		binary.BigEndian.PutUint64(leaf[hfsPlusBodyAt(leaf, xaSlotFork)+attrForkDataOffset:], blocks*uint64(xaBlockSize)+1)
		vol := openImage(t, img)
		if v, err := vol.ReadXAttr(xaForkCNID, xaForkName); !errors.Is(err, ErrMissingExtent) {
			t.Errorf("ReadXAttr = %d bytes, %v; want ErrMissingExtent", len(v), err)
		}
		if rs, err := vol.XAttrRanges(xaForkCNID, xaForkName); !errors.Is(err, ErrMissingExtent) {
			t.Errorf("XAttrRanges = %+v, %v; want ErrMissingExtent", rs, err)
		}
	})
}

// ---------------------------------------------------------------------------
// HFS-21: a wrapper that announces an HFS+ volume it does not locate
// ---------------------------------------------------------------------------

// wrapperOwnBlocks gives the wrapper's own classic volume a block count, so
// the extent is the only thing wrong with it.
const wrapperOwnBlocks = uint16(100)

// TestWrapperWithoutEmbeddedExtent: such a wrapper opened as classic HFS, so
// the embedded volume, which holds the files, was silently not there.
func TestWrapperWithoutEmbeddedExtent(t *testing.T) {
	open := func(announce bool) (*Volume, error) {
		img := buildWrappedHFSPlusImage(t)
		mdb := img[volumeHeaderOffset : volumeHeaderOffset+volumeHeaderSize]
		binary.BigEndian.PutUint16(mdb[hfsMDBOffTotalBlocks:], wrapperOwnBlocks)
		binary.BigEndian.PutUint16(mdb[hfsMDBOffEmbedExtent+2:], 0)
		if !announce {
			binary.BigEndian.PutUint16(mdb[hfsMDBOffEmbedSigWord:], 0)
		}
		return Open(bytes.NewReader(img))
	}

	vol, err := open(true)
	if !errors.Is(err, ErrMissingExtent) || !IsCorrupt(err) {
		kind := FileSystemKind("")
		if vol != nil {
			kind = vol.Kind()
		}
		t.Errorf("Open = %q volume, %v; want ErrMissingExtent", kind, err)
	}

	// Without the embedded signature it is a plain classic volume.
	if vol, err := open(false); err != nil || vol.Kind() != KindHFS {
		t.Errorf("Open of the plain classic volume = %v", err)
	}
}

// ---------------------------------------------------------------------------
// HFS-17: carving reports what it could not search
// ---------------------------------------------------------------------------

// The carving fixture: a sound volume with one deleted record for each source.
// Its catalog has a live leaf with a deleted record in its slack and a free
// node holding a former leaf; an unallocated block holds another former leaf;
// and its allocation file says blocks 0 to 2 are in use.
const (
	cvBlockSize    = uint32(4096)
	cvNodeSize     = uint16(1024)
	cvAllocBlock   = uint32(1)
	cvCatalogBlock = uint32(2)
	cvTotalNodes   = uint32(4) // the catalog's one block of nodes
	cvLiveLeaf     = uint32(1)
	cvFreeLeaf     = uint32(2)
	cvLiveRecords  = 4
	cvDataBlock    = uint32(4) // what each deleted record's data fork points at
	cvCarveBlock   = uint32(6)
	cvTotalBlocks  = uint32(8)
	cvInUseBits    = byte(0xE0) // blocks 0, 1 and 2, most significant bit first
	cvNextCNID     = uint32(1000)

	cvSlackCNID  = uint32(400)
	cvFreeCNID   = uint32(401)
	cvCarvedCNID = uint32(402)
)

// cvDamage edits the fixture before it is opened. unreadable, when hi > lo, is
// a byte range of the image that fails every read once the volume is open.
type cvDamage struct {
	mutate     func(img []byte)
	unreadable [2]int64
	extent     *ExtentDescriptor // the slack record's data extent, when not the usual
}

func cvCatalogNode(img []byte, n uint32) []byte {
	off := int(cvCatalogBlock)*int(cvBlockSize) + int(n)*int(cvNodeSize)
	return img[off : off+int(cvNodeSize)]
}

func cvNodeBytes(n uint32) [2]int64 {
	lo := int64(cvCatalogBlock)*int64(cvBlockSize) + int64(n)*int64(cvNodeSize)
	return [2]int64{lo, lo + int64(cvNodeSize)}
}

func cvBlockBytes(b uint32) [2]int64 {
	lo := int64(b) * int64(cvBlockSize)
	return [2]int64{lo, lo + int64(cvBlockSize)}
}

func cvDeletedRecord(name string, cnid uint32, ext ExtentDescriptor) []byte {
	rec := buildFileRecordWithFork(cnid, uint64(cvBlockSize), ext.StartBlock, ext.BlockCount, 1)
	return append(buildCatalogKey(rootFolderCNID, name), rec...)
}

func buildCarveImage(tb testing.TB, d cvDamage) []byte {
	tb.Helper()
	img := make([]byte, int(cvTotalBlocks)*int(cvBlockSize))

	vh := img[volumeHeaderOffset : volumeHeaderOffset+volumeHeaderSize]
	binary.BigEndian.PutUint16(vh[volHdrSignature:], signatureHFSP)
	binary.BigEndian.PutUint16(vh[volHdrVersion:], versionHFSPlus)
	binary.BigEndian.PutUint32(vh[volHdrBlockSize:], cvBlockSize)
	binary.BigEndian.PutUint32(vh[volHdrTotalBlocks:], cvTotalBlocks)
	binary.BigEndian.PutUint32(vh[volHdrFreeBlocks:], cvTotalBlocks-3)
	binary.BigEndian.PutUint32(vh[volHdrNextCatalogID:], cvNextCNID)
	putOneBlockFork := func(at int, block uint32) {
		fork := vh[at : at+forkDataSize]
		binary.BigEndian.PutUint64(fork[forkDataLogicalSize:], uint64(cvBlockSize))
		binary.BigEndian.PutUint32(fork[forkDataTotalBlocks:], 1)
		binary.BigEndian.PutUint32(fork[forkDataExtents:], block)
		binary.BigEndian.PutUint32(fork[forkDataExtents+4:], 1)
	}
	putOneBlockFork(volHdrAllocationFile, cvAllocBlock)
	putOneBlockFork(volHdrCatalogFile, cvCatalogBlock)
	img[int(cvAllocBlock)*int(cvBlockSize)] = cvInUseBits

	hdrRec := buildBTreeHeaderRecordBytesAt(cvNodeSize, cvTotalNodes, cvLiveLeaf, cvLiveLeaf)
	binary.BigEndian.PutUint16(hdrRec[btHdrDepth:], 1)
	binary.BigEndian.PutUint32(hdrRec[btHdrLeafRecords:], cvLiveRecords)
	// Nodes 0 and 1 are in use; 2 and 3 are free.
	copy(cvCatalogNode(img, 0), headerNodeWithNodeMap(cvNodeSize, hdrRec, cvLiveLeaf+1, noFreeNode))

	live := makeNode(cvNodeSize, btreeNodeTypeLeaf, [][]byte{
		append(buildCatalogKey(1, "cvvol"), buildFolderRecord(rootFolderCNID, 1)...),
		append(buildCatalogKey(rootFolderCNID, ""), buildThreadRecord(catalogRecordFolderThread, 1, "cvvol")...),
		append(buildCatalogKey(rootFolderCNID, "kept.txt"), buildFileRecord(300)...),
		append(buildCatalogKey(300, ""), buildThreadRecord(catalogRecordFileThread, rootFolderCNID, "kept.txt")...),
	})
	ext := ExtentDescriptor{StartBlock: cvDataBlock, BlockCount: 1}
	slackExt := ext
	if d.extent != nil {
		slackExt = *d.extent
	}
	copy(live[slotStart(live, cvLiveRecords):], cvDeletedRecord("slack.txt", cvSlackCNID, slackExt))
	copy(cvCatalogNode(img, cvLiveLeaf), live)

	copy(cvCatalogNode(img, cvFreeLeaf), makeNode(cvNodeSize, btreeNodeTypeLeaf,
		[][]byte{cvDeletedRecord("freed.txt", cvFreeCNID, ext)}))
	copy(img[int(cvCarveBlock)*int(cvBlockSize):], makeNode(cvNodeSize, btreeNodeTypeLeaf,
		[][]byte{cvDeletedRecord("carved.txt", cvCarvedCNID, ext)}))
	copy(img[int(cvDataBlock)*int(cvBlockSize):], "content the deleted records point at")

	if d.mutate != nil {
		d.mutate(img)
	}
	return img
}

func openCarveImage(tb testing.TB, d cvDamage) *Volume {
	tb.Helper()
	img := buildCarveImage(tb, d)
	r := &faultyReaderAt{inner: bytes.NewReader(img), lo: d.unreadable[0], hi: d.unreadable[1]}
	vol, err := Open(r)
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	r.armed.Store(true)
	return vol
}

func cvRecovered(recs []DeletedRecord) map[uint32]DeletedRecord {
	out := make(map[uint32]DeletedRecord, len(recs))
	for _, r := range recs {
		out[r.Record.CNID] = r
	}
	return out
}

var cvAllSources = &RecoveryOptions{ScanNodeSlack: true, ScanFreeNodes: true, ScanUnallocated: true}

// TestCarvingFixtureRecoversEachSource is the sound fixture's reference: one
// record from each source, each graded high.
func TestCarvingFixtureRecoversEachSource(t *testing.T) {
	recs, err := openCarveImage(t, cvDamage{}).RecoverDeleted(cvAllSources)
	if err != nil {
		t.Fatalf("RecoverDeleted: %v", err)
	}
	got := cvRecovered(recs)
	for cnid, src := range map[uint32]RecoverySource{cvSlackCNID: RecoveredFromNodeSlack,
		cvFreeCNID: RecoveredFromFreeNode, cvCarvedCNID: RecoveredFromUnallocated} {
		r, ok := got[cnid]
		if !ok || r.Source != src || r.Confidence != ConfidenceHigh || r.Overwritten {
			t.Errorf("CNID %d = %+v (found %v); want it from %v, high, not overwritten", cnid, r, ok, src)
		}
	}
	if len(recs) != 3 {
		t.Errorf("recovered %d records, want 3: %+v", len(recs), recs)
	}
}

// cvDamageCases are the faults carving stepped over, each costing the search
// part of the volume, and what each must now report.
func cvDamageCases() []struct {
	name   string
	d      cvDamage
	at     SkipLocation
	reason SkipReason
	lost   uint32 // the record the fault hides from the search
} {
	return []struct {
		name   string
		d      cvDamage
		at     SkipLocation
		reason SkipReason
		lost   uint32
	}{
		{"node map unusable", cvDamage{mutate: func(img []byte) {
			setNumRecords(cvCatalogNode(img, 0), headerNodeRecordCount-1)
		}}, SkipLocation{Tree: CatalogBTree, Node: 0, Record: wholeNode}, SkipBadNode, cvFreeCNID},
		{"free node unreadable", cvDamage{unreadable: cvNodeBytes(cvFreeLeaf)},
			SkipLocation{Tree: CatalogBTree, Node: cvFreeLeaf, Record: wholeNode}, SkipReadError, cvFreeCNID},
		{"unallocated block unreadable", cvDamage{unreadable: cvBlockBytes(cvCarveBlock)},
			SkipLocation{Tree: NoBTree, Block: cvCarveBlock, Record: wholeNode}, SkipReadError, cvCarvedCNID},
		{"free-space offset invalid", cvDamage{mutate: func(img []byte) {
			leaf := cvCatalogNode(img, cvLiveLeaf)
			setSlotStart(leaf, cvLiveRecords, btreeNodeDescSize/2)
		}}, SkipLocation{Tree: CatalogBTree, Node: cvLiveLeaf, Record: wholeNode}, SkipBadNode, cvSlackCNID},
	}
}

// TestCarvingStrict: each fault ended a source's search without a word, and
// RecoverDeleted returned what it had as all there was.
func TestCarvingStrict(t *testing.T) {
	for _, c := range cvDamageCases() {
		t.Run(c.name, func(t *testing.T) {
			recs, err := openCarveImage(t, c.d).RecoverDeleted(cvAllSources)
			if err == nil {
				t.Fatalf("RecoverDeleted = %d records, nil error; want a *SkipError", len(recs))
			}
			se := wantSkipErr(t, "RecoverDeleted", err, c.at.Tree, c.reason)
			if se.At.Node != c.at.Node || se.At.Block != c.at.Block || se.At.Record != c.at.Record {
				t.Errorf("SkipError at %+v, want %+v", se.At, c.at)
			}
		})
	}
}

// TestCarvingGradeBitmapUnreadable: an allocation bitmap that could not be read
// while grading left Overwritten false, the claim that the content is intact.
func TestCarvingGradeBitmapUnreadable(t *testing.T) {
	recs, err := openCarveImage(t, cvDamage{unreadable: cvBlockBytes(cvAllocBlock)}).RecoverDeleted(nil)
	if err == nil {
		t.Fatalf("RecoverDeleted = %+v, nil error; want a *SkipError", recs)
	}
	se := wantSkipErr(t, "RecoverDeleted", err, NoBTree, SkipReadError)
	if se.At.Block != cvDataBlock {
		t.Errorf("SkipError names block %d, want the graded block %d", se.At.Block, cvDataBlock)
	}
}

// TestCarvingGradeExtentWraps: an extent whose end wrapped past 2^32 passed the
// bounds check, and its record was graded high.
func TestCarvingGradeExtentWraps(t *testing.T) {
	wraps := ExtentDescriptor{StartBlock: cvDataBlock, BlockCount: ^uint32(0)}
	recs, err := openCarveImage(t, cvDamage{extent: &wraps}).RecoverDeleted(nil)
	if err != nil {
		t.Fatalf("RecoverDeleted: %v", err)
	}
	r, ok := cvRecovered(recs)[cvSlackCNID]
	if !ok {
		t.Fatalf("the slack record was not recovered: %+v", recs)
	}
	if r.Confidence == ConfidenceHigh {
		t.Errorf("a record whose extent runs past the volume was graded high")
	}
}

// cvRecoverLenient recovers from opts' sources with an OnSkip that records each
// call and returns onSkipErr.
func cvRecoverLenient(vol *Volume, opts RecoveryOptions, onSkipErr error) ([]DeletedRecord, []skipCall, error) {
	var skips []skipCall
	opts.OnSkip = func(path string, at SkipLocation, reason SkipReason, err error) error {
		skips = append(skips, skipCall{path, at, reason, err})
		return onSkipErr
	}
	recs, err := vol.RecoverDeleted(&opts)
	return recs, skips, err
}

func cvSkipMatches(s skipCall, at SkipLocation, reason SkipReason) bool {
	return s.path == "" && s.err != nil && s.reason == reason && s.at.Tree == at.Tree &&
		s.at.Node == at.Node && s.at.Block == at.Block && s.at.Record == at.Record
}

// TestCarvingLenient: with OnSkip set, each fault is reported once, where it
// is, and the search goes on to recover everything the fault did not hide. An
// error from OnSkip comes back unchanged, and StopOnReadError makes the fault
// a failure again without calling OnSkip.
func TestCarvingLenient(t *testing.T) {
	sentinel := errors.New("caller refuses the volume")
	for _, c := range cvDamageCases() {
		t.Run(c.name, func(t *testing.T) {
			recs, skips, err := cvRecoverLenient(openCarveImage(t, c.d), *cvAllSources, nil)
			if err != nil {
				t.Fatalf("RecoverDeleted: %v", err)
			}
			if len(skips) != 1 || !cvSkipMatches(skips[0], c.at, c.reason) {
				t.Fatalf("OnSkip calls %+v, want one for %s at %+v", skips, c.reason, c.at)
			}
			got := cvRecovered(recs)
			for _, cnid := range []uint32{cvSlackCNID, cvFreeCNID, cvCarvedCNID} {
				if _, ok := got[cnid]; ok != (cnid != c.lost) {
					t.Errorf("CNID %d recovered = %v, want %v", cnid, ok, cnid != c.lost)
				}
			}

			for returned, want := range map[error]error{sentinel: sentinel, ErrStopWalk: nil} {
				if _, _, err := cvRecoverLenient(openCarveImage(t, c.d), *cvAllSources, returned); err != want {
					t.Errorf("OnSkip returning %v: RecoverDeleted returned %v, want %v", returned, err, want)
				}
			}

			stop := *cvAllSources
			stop.StopOnReadError = true
			_, skips, err = cvRecoverLenient(openCarveImage(t, c.d), stop, nil)
			wantSkipErr(t, "RecoverDeleted with StopOnReadError", err, c.at.Tree, c.reason)
			if len(skips) != 0 {
				t.Errorf("with StopOnReadError OnSkip was called %d times, want never", len(skips))
			}
		})
	}
}

// TestCarvingGradeBitmapUnreadableLenient: a lenient walk delivers every
// record, each claimed overwritten because nothing shows its block is free,
// and reports the unreadable allocation state once, though each grade met it.
func TestCarvingGradeBitmapUnreadableLenient(t *testing.T) {
	vol := openCarveImage(t, cvDamage{unreadable: cvBlockBytes(cvAllocBlock)})
	recs, skips, err := cvRecoverLenient(vol, *DefaultRecoveryOptions(), nil)
	if err != nil {
		t.Fatalf("RecoverDeleted: %v", err)
	}
	want := SkipLocation{Tree: NoBTree, Block: cvDataBlock, Record: wholeNode}
	if len(skips) != 1 || !cvSkipMatches(skips[0], want, SkipReadError) {
		t.Errorf("OnSkip calls %+v, want one read-error at %+v", skips, want)
	}
	got := cvRecovered(recs)
	for _, cnid := range []uint32{cvSlackCNID, cvFreeCNID} {
		r, ok := got[cnid]
		if !ok || !r.Overwritten || r.Confidence == ConfidenceHigh {
			t.Errorf("CNID %d = %+v (found %v); want it delivered, overwritten, below high", cnid, r, ok)
		}
	}
}

// cvBreakRootFolder gives the root folder's record, the live leaf's slot 0, a
// record type no volume writes. Every recovered record names the root as its
// parent, so each grade's parent lookup reads past it.
func cvBreakRootFolder(img []byte) {
	leaf := cvCatalogNode(img, cvLiveLeaf)
	typeAt := slotStart(leaf, 0) + len(buildCatalogKey(1, "cvvol"))
	binary.BigEndian.PutUint16(leaf[typeAt:], cvUnknownRecordType)
}

const cvUnknownRecordType = uint16(0x00FF)

// TestCarvingStrictOnUndecodableLiveRecord: the live set was built by a walk
// that stepped over a record it could not decode, so a slack copy of that
// record would have been reported as deleted, and nothing said so.
func TestCarvingStrictOnUndecodableLiveRecord(t *testing.T) {
	_, err := openCarveImage(t, cvDamage{mutate: cvBreakRootFolder}).RecoverDeleted(cvAllSources)
	se := wantSkipErr(t, "RecoverDeleted", err, CatalogBTree, SkipDecodeError)
	if se.At.Node != cvLiveLeaf || se.At.Record != 0 {
		t.Errorf("SkipError at %+v, want node %d record 0", se.At, cvLiveLeaf)
	}
}

// TestCarvingReportsACatalogFaultOnce: the walk meets the record that will not
// decode, and so does each grade's parent lookup. It is one fault, reported
// once, and the parent it hides counts as not live.
func TestCarvingReportsACatalogFaultOnce(t *testing.T) {
	vol := openCarveImage(t, cvDamage{mutate: cvBreakRootFolder})
	recs, skips, err := cvRecoverLenient(vol, *cvAllSources, nil)
	if err != nil {
		t.Fatalf("RecoverDeleted: %v", err)
	}
	want := SkipLocation{Tree: CatalogBTree, Node: cvLiveLeaf, Record: 0}
	if len(skips) != 1 || !cvSkipMatches(skips[0], want, SkipDecodeError) {
		t.Errorf("OnSkip calls %+v, want one decode-error at %+v", skips, want)
	}
	got := cvRecovered(recs)
	for _, cnid := range []uint32{cvSlackCNID, cvFreeCNID, cvCarvedCNID} {
		if r, ok := got[cnid]; !ok || r.Confidence == ConfidenceHigh {
			t.Errorf("CNID %d = %+v (found %v); want it delivered, below high", cnid, r, ok)
		}
	}
}

// TestCarvingSoundVolumeReportsNothing: OnSkip set on the sound fixture is never
// called, and changes nothing that is recovered.
func TestCarvingSoundVolumeReportsNothing(t *testing.T) {
	recs, skips, err := cvRecoverLenient(openCarveImage(t, cvDamage{}), *cvAllSources, nil)
	if err != nil {
		t.Fatalf("RecoverDeleted: %v", err)
	}
	if len(skips) != 0 {
		t.Errorf("OnSkip called on a sound volume: %+v", skips)
	}
	strict, err := openCarveImage(t, cvDamage{}).RecoverDeleted(cvAllSources)
	if err != nil {
		t.Fatalf("RecoverDeleted without OnSkip: %v", err)
	}
	if !reflect.DeepEqual(recs, strict) {
		t.Errorf("OnSkip changed what is recovered:\n with %+v\n without %+v", recs, strict)
	}
}

// ---------------------------------------------------------------------------
// HFS-22: the report says what it could not read
// ---------------------------------------------------------------------------

// Where buildCatalogTestImageWithOptions puts the catalog's header node: at
// block 2 of 4096-byte blocks, in 512-byte nodes.
const (
	hxCatalogHeader = int64(2 * 4096)
	hxNodeSize      = int64(512)
)

func hfsxSensitiveReader(t *testing.T) *faultyReaderAt {
	img := buildCatalogTestImageWithOptions(t, signatureHFSX, versionHFSX, btreeCompTypeSensitive, "Etc")
	return &faultyReaderAt{inner: bytes.NewReader(img), lo: hxCatalogHeader, hi: hxCatalogHeader + hxNodeSize}
}

// TestHFSXCaseSensitivityIsReadAtOpen: Capabilities read the catalog header
// each time it was asked, and took one it could not read for a header saying
// names compare case-insensitively.
func TestHFSXCaseSensitivityIsReadAtOpen(t *testing.T) {
	r := hfsxSensitiveReader(t)
	vol, err := Open(r)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	r.armed.Store(true)
	if !vol.Capabilities().CaseSensitive {
		t.Error("a case-sensitive HFSX volume reports case-insensitive once its catalog header cannot be read")
	}
}

// TestHFSXOpenRefusesUnreadableCatalogHeader: an HFSX volume whose catalog
// header could not be read opened, with no way to know how its names compare.
func TestHFSXOpenRefusesUnreadableCatalogHeader(t *testing.T) {
	r := hfsxSensitiveReader(t)
	r.armed.Store(true)
	if vol, err := Open(r); err == nil {
		t.Errorf("Open succeeded; Capabilities says case-sensitive %v", vol.Capabilities().CaseSensitive)
	}
}

// reportSkipsSchema is the first ReportVersion with a skips list.
const reportSkipsSchema = 2

// wantReportSkips checks a report's skips against want, by where each fault is
// and what it is; each must carry an error's text.
func wantReportSkips(t *testing.T, got, want []SkipSummary) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("report skips %+v, want %d: %+v", got, len(want), want)
	}
	for i, w := range want {
		g := got[i]
		if g.Source != w.Source || g.Path != w.Path || g.Tree != w.Tree || g.Node != w.Node ||
			g.Record != w.Record || g.Block != w.Block || g.Reason != w.Reason || g.Error == "" {
			t.Errorf("skip %d = %+v, want %+v with an error", i, g, w)
		}
	}
}

func reportPaths(rep Report) []string {
	var out []string
	for _, f := range rep.Files {
		out = append(out, f.Path)
	}
	return out
}

// TestReportListsWhatItCouldNotRead: a report on a damaged catalog left the
// volume's name empty, and the record that would not decode out of its
// listing, and said neither. It lists each now, with where the fault is.
func TestReportListsWhatItCouldNotRead(t *testing.T) {
	rep, err := openCarveImage(t, cvDamage{mutate: cvBreakRootFolder}).Report(&ReportOptions{IncludeFiles: true})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if rep.SchemaVersion != reportSkipsSchema {
		t.Errorf("SchemaVersion = %d, want %d", rep.SchemaVersion, reportSkipsSchema)
	}
	fault := SkipSummary{Tree: CatalogBTree.String(), Node: cvLiveLeaf, Record: 0, Reason: string(SkipDecodeError)}
	name, files := fault, fault
	name.Source, files.Source = SkipSourceVolumeName, SkipSourceFiles
	wantReportSkips(t, rep.Skips, []SkipSummary{name, files})
	if got := reportPaths(rep); !reflect.DeepEqual(got, []string{"/kept.txt"}) {
		t.Errorf("listed %q, want the one file the fault spares", got)
	}
}

// TestReportListsCompressionItCouldNotRead: a file whose compression state could
// not be read is listed as the catalog records it, and the report says its
// size and compression are not the file's.
func TestReportListsCompressionItCouldNotRead(t *testing.T) {
	img := buildDecmpfsImage(t)
	attr := dcLeaf(img, dcAttrBlock)
	attr[hfsPlusBodyAt(attr, dcAttrSlotInline)+attrInlineHeaderSize] ^= 0xFF // the magic's first byte
	rep, err := openImage(t, img).Report(&ReportOptions{IncludeFiles: true})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	wantReportSkips(t, rep.Skips, []SkipSummary{{
		Source: SkipSourceFileCompression, Path: "/small.txt", Tree: AttributesBTree.String(),
		Node: dcLeafNode, Record: dcAttrSlotInline, Reason: string(SkipDecodeError),
	}})
	if len(rep.Skips) == 1 && rep.Skips[0].CNID != dcInlineCNID {
		t.Errorf("skip names CNID %d, want %d", rep.Skips[0].CNID, dcInlineCNID)
	}
	if got := reportPaths(rep); !reflect.DeepEqual(got, []string{"/", "/big.bin", "/small.txt"}) {
		t.Errorf("listed %q, want the root and both files", got)
	}
}

// TestReportWithUnreadableCatalog: a catalog whose header cannot be read gives
// no listing at all; the report is still made, and says why it is empty.
func TestReportWithUnreadableCatalog(t *testing.T) {
	img := buildCatalogTestImageWithOptions(t, signatureHFSP, versionHFSPlus, btreeCompTypeInsensitive, "etc")
	r := &faultyReaderAt{inner: bytes.NewReader(img), lo: hxCatalogHeader, hi: hxCatalogHeader + hxNodeSize}
	vol, err := Open(r)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	r.armed.Store(true)
	rep, err := vol.Report(&ReportOptions{IncludeFiles: true})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	unplaced := SkipSummary{Record: wholeNode, Reason: string(SkipReadError)}
	name, files := unplaced, unplaced
	name.Source, files.Source = SkipSourceVolumeName, SkipSourceFiles
	wantReportSkips(t, rep.Skips, []SkipSummary{name, files})
	if len(rep.Files) != 0 {
		t.Errorf("listed %q from a catalog that cannot be read", reportPaths(rep))
	}
}

// TestReportOnSoundVolumeListsNoSkips: a sound volume's report says in so many
// words that nothing was skipped, with or without a listing.
func TestReportOnSoundVolumeListsNoSkips(t *testing.T) {
	vol := openImage(t, buildDecmpfsImage(t))
	for _, files := range []bool{false, true} {
		rep, err := vol.Report(&ReportOptions{IncludeFiles: files})
		if err != nil {
			t.Fatalf("Report(files %v): %v", files, err)
		}
		raw, err := json.Marshal(rep)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if !strings.Contains(string(raw), `"skips":[]`) {
			t.Errorf("Report(files %v) JSON has no empty skips list: %s", files, raw)
		}
	}
}

// ---------------------------------------------------------------------------
// HFS-26: an emptied leaf is not an empty tree
// ---------------------------------------------------------------------------

// TestKeyedSearchRefusesAnEmptiedLeafAtTheRoot: a header whose root names a
// leaf whose record count was zeroed. Keyed descent took that leaf for an
// empty tree's root, scanned on past it, and called every record the leaf held
// absent. An empty tree counts no records, so the leaf is damage, and the
// lookup has to read the leaves and say what it could not find there.
func TestKeyedSearchRefusesAnEmptiedLeafAtTheRoot(t *testing.T) {
	const emptied = uint32(20)
	var held []vtEntry
	for _, e := range vtReference(t) {
		if e.leaf == emptied && !e.isThread() && e.path != "" {
			held = append(held, e)
		}
	}
	if len(held) == 0 {
		t.Fatalf("leaf %d holds no file or folder record, so this test proves nothing", emptied)
	}

	img := buildValidCatalogImage(t)
	hdr := img[fixtureCatalogBase+btreeNodeDescSize:]
	binary.BigEndian.PutUint32(hdr[btHdrRootNode:], emptied)
	leaf := img[fixtureCatalogBase+int64(emptied)*int64(validTreeNodeSize):]
	binary.BigEndian.PutUint16(leaf[nodeNumRecords:], 0)
	vol := openImage(t, img)

	for _, e := range held {
		want := identityOf(e.rec)
		rec, err := vol.OpenCNID(e.rec.CNID)
		if msg := lookupBroken(fmt.Sprintf("OpenCNID(%d)", e.rec.CNID), rec, err, want); msg != "" {
			t.Error(msg)
		}
		rec, err = vol.OpenPath(e.path)
		if msg := lookupBroken(fmt.Sprintf("OpenPath(%q)", e.path), rec, err, want); msg != "" {
			t.Error(msg)
		}
	}
}

// ---------------------------------------------------------------------------
// HFS-27: a tree whose file's extents cannot all be read
// ---------------------------------------------------------------------------

// lostOverflowRoot is the extents tree's root in catalogOverflowLostImage: a
// node number past the tree's TotalNodes, so no search of it can be whole.
const lostOverflowRoot = uint32(99)

// catalogOverflowLostImage is a classic volume whose catalog file is one block
// longer than its extent record names, so reading the catalog needs an
// overflow record for the catalog file itself, from an extents tree that
// cannot be searched whole. The catalog's two nodes both lie in the block the
// extent record does name.
func catalogOverflowLostImage(tb testing.TB) []byte {
	tb.Helper()
	img := buildClassicHFSOverflowImage(tb, lostOverflowRoot)
	mdb := img[volumeHeaderOffset : volumeHeaderOffset+volumeHeaderSize]
	binary.BigEndian.PutUint32(mdb[0x92:0x96], 2*ovfBlockSize) // drCTFlSize
	return img
}

// TestWalkReadsTheCatalogExtentsItHas: a strict walk stops on the fault that
// hides part of the catalog file. A lenient one returned that same fault
// before reading anything, a loss its caller had asked to hear about. It now
// reports it and reads what the extents found reach, which here is the whole
// catalog. A lookup reads that part too, and still returns the fault: the part
// it could not reach could hold a second record under the name (HFS-29).
func TestWalkReadsTheCatalogExtentsItHas(t *testing.T) {
	ref := openImage(t, buildClassicHFSOverflowImage(t, lostOverflowRoot))
	var want []string
	if err := ref.WalkPaths(func(p string, _ CatalogRecord) error {
		want = append(want, p)
		return nil
	}); err != nil {
		t.Fatalf("reference WalkPaths: %v", err)
	}

	vol := openImage(t, catalogOverflowLostImage(t))
	lost := SkipLocation{Tree: ExtentsBTree, Node: lostOverflowRoot, Index: true, Record: wholeNode}

	err := vol.WalkPaths(func(string, CatalogRecord) error { return nil })
	var se *SkipError
	if !errors.As(err, &se) || se.At != lost || se.Reason != SkipBadNode {
		t.Errorf("strict WalkPaths = %v, want a *SkipError for %+v, bad-node", err, lost)
	}

	var got []string
	var skips []SkipLocation
	err = vol.WalkPathsWithOptions(context.Background(), WalkOptions{
		OnSkip: func(_ string, at SkipLocation, reason SkipReason, err error) error {
			if reason != SkipBadNode || err == nil {
				t.Errorf("OnSkip(%+v, %s, %v), want bad-node with its error", at, reason, err)
			}
			skips = append(skips, at)
			return nil
		},
	}, func(p string, _ CatalogRecord) error {
		got = append(got, p)
		return nil
	})
	if err != nil {
		t.Fatalf("lenient WalkPathsWithOptions = %v, want nil: OnSkip hears about a loss", err)
	}
	if !reflect.DeepEqual(skips, []SkipLocation{lost}) {
		t.Errorf("OnSkip heard %+v, want only %+v", skips, lost)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lenient walk delivered %q, want %q", got, want)
	}

	_, err = vol.OpenPath("/" + ovfFileName)
	if !errors.As(err, &se) || se.At != lost || se.Reason != SkipBadNode {
		t.Errorf("OpenPath(%q) = %v, want a *SkipError for %+v, bad-node", "/"+ovfFileName, err, lost)
	}
}

// ---------------------------------------------------------------------------
// HFS-28: the free-node scan ends where the node map does
// ---------------------------------------------------------------------------

// errStepBudget is what a stepBudget context returns once its steps are spent.
var errStepBudget = errors.New("step budget spent")

// stepBudget is a context whose Err fails after a fixed number of calls.
// Scans check their context once per step, so it bounds a scan by the work it
// does rather than by the clock, which a loaded machine would make flaky.
type stepBudget struct {
	context.Context
	left atomic.Int64
}

func newStepBudget(steps int64) *stepBudget {
	c := &stepBudget{Context: context.Background()}
	c.left.Store(steps)
	return c
}

func (c *stepBudget) Err() error {
	if c.left.Add(-1) < 0 {
		return errStepBudget
	}
	return nil
}

// carveStepBudget is far more steps than carving the four-node fixture takes,
// and far fewer than counting to a TotalNodes near 2^32.
const carveStepBudget = 1 << 20

// TestCarvingFreeNodeScanEndsWithTheMap: a header whose TotalNodes runs far
// past the node map, with the map short or unusable. A lenient scan reported
// the map once and then counted on through every node number TotalNodes
// names, billions of steps that could find nothing, because past the map no
// node is marked free. It now ends there, as the strict scan always has.
func TestCarvingFreeNodeScanEndsWithTheMap(t *testing.T) {
	setHeader := func(img []byte, numRecords uint16) {
		node := cvCatalogNode(img, 0)
		binary.BigEndian.PutUint32(node[btreeNodeDescSize+btHdrTotalNodes:], math.MaxUint32)
		if numRecords != 0 {
			binary.BigEndian.PutUint16(node[nodeNumRecords:], numRecords)
		}
	}
	for _, tc := range []struct {
		name       string
		numRecords uint16 // of the header node; 0 leaves it as built
	}{
		{"map shorter than the tree", 0},
		{"no map record", headerNodeRecordCount - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vol := openCarveImage(t, cvDamage{mutate: func(img []byte) { setHeader(img, tc.numRecords) }})
			mapFaults := 0
			opts := &RecoveryOptions{ScanFreeNodes: true,
				OnSkip: func(_ string, at SkipLocation, reason SkipReason, _ error) error {
					if at.Tree == CatalogBTree && at.Node == 0 && reason == SkipBadNode {
						mapFaults++
					}
					return nil
				}}
			err := vol.WalkDeletedContext(newStepBudget(carveStepBudget), opts, func(DeletedRecord) error { return nil })
			if errors.Is(err, errStepBudget) {
				t.Fatalf("the free-node scan was still going after %d steps over a four-node catalog", carveStepBudget)
			}
			if err != nil {
				t.Fatalf("lenient WalkDeletedContext: %v", err)
			}
			if mapFaults != 1 {
				t.Errorf("the node map fault was reported %d times, want once", mapFaults)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// HFS-29: a record that only claims another's identity
// ---------------------------------------------------------------------------

// claimCNID makes the record in slot s of node claim cnid, as damage to its
// CNID field can. Its key, and so its place in the tree, does not change.
func claimCNID(node []byte, s int, cnid uint32) {
	binary.BigEndian.PutUint32(node[hfsPlusBodyAt(node, s)+catNodeID:], cnid)
}

// renameKey gives the key in slot s of node another name of the same length,
// as damage to the name's bytes can, leaving the key length alone.
func renameKey(tb testing.TB, node []byte, s int, name string) {
	tb.Helper()
	at := slotStart(node, s) + 2 // past the key length
	if got := int(binary.BigEndian.Uint16(node[at+catKeyNameLength:])); got != len(utf16.Encode([]rune(name))) {
		tb.Fatalf("renameKey: the key's name is %d units long, %q is not", got, name)
	}
	for i, u := range utf16.Encode([]rune(name)) {
		binary.BigEndian.PutUint16(node[at+catKeyName+2*i:], u)
	}
}

// vtNode is node n of an image laid out by layoutCatalogImage.
func vtNode(img []byte, n uint32) []byte {
	off := fixtureCatalogBase + int64(n)*int64(validTreeNodeSize)
	return img[off : off+int64(validTreeNodeSize)]
}

// vtSiblingFiles returns two files of one folder in key order: in one leaf
// when sameLeaf, in different leaves otherwise.
func vtSiblingFiles(tb testing.TB, ref []vtEntry, sameLeaf bool) (first, second vtEntry) {
	tb.Helper()
	for i, a := range ref {
		if a.isThread() || a.rec.Type != CatalogRecordFile {
			continue
		}
		for _, b := range ref[i+1:] {
			if !b.isThread() && b.rec.Type == CatalogRecordFile && b.keyParent() == a.keyParent() &&
				(a.leaf == b.leaf) == sameLeaf {
				return a, b
			}
		}
	}
	tb.Fatalf("the valid tree has no two files of one folder with sameLeaf %v", sameLeaf)
	return vtEntry{}, vtEntry{}
}

// TestOpenCNIDTakesTheRecordItsThreadNames: the thread names a record's parent
// and name, but the lookup took the first of the parent's children whose CNID
// field matched. A sibling damaged to claim the CNID, sorting first, was
// returned in the record's place.
func TestOpenCNIDTakesTheRecordItsThreadNames(t *testing.T) {
	impostor, target := vtSiblingFiles(t, vtReference(t), false)
	img := buildValidCatalogImage(t)
	claimCNID(vtNode(img, impostor.leaf), impostor.slot, target.rec.CNID)
	vol := openImage(t, img)

	rec, err := vol.OpenCNID(target.rec.CNID)
	if msg := lookupBroken(fmt.Sprintf("OpenCNID(%d)", target.rec.CNID), rec, err, identityOf(target.rec)); msg != "" {
		t.Error(msg)
	}
	if err != nil {
		t.Errorf("OpenCNID(%d): %v; the thread and the record it names are whole", target.rec.CNID, err)
	}
}

// TestLinearCNIDLookupRefusesTwoClaimants: a scan for a CNID took the first
// record whose CNID field matched. A CNID field is not a key, so two records
// can claim one once either is damaged, and the scan cannot tell which is
// right: that is an error, not the first one's answer.
func TestLinearCNIDLookupRefusesTwoClaimants(t *testing.T) {
	impostor, target := vtSiblingFiles(t, vtReference(t), false)
	img := buildValidCatalogImage(t)
	claimCNID(vtNode(img, impostor.leaf), impostor.slot, target.rec.CNID)
	vol := openImage(t, img)

	rec, err := vol.lookupCNIDLinear(target.rec.CNID)
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("lookupCNIDLinear(%d) = %+v, %v; want an error wrapping ErrCorrupt for two claimants",
			target.rec.CNID, identityOf(rec), err)
	}
}

// TestOpenCNIDRefusesAClaimItCannotCheck: with the record's thread unreadable,
// the lookup fell back to the CNID scan, which returned a record damaged to
// claim the CNID. With part of the catalog unread, the scan cannot know the
// claimant it found is the only one.
func TestOpenCNIDRefusesAClaimItCannotCheck(t *testing.T) {
	ref := vtReference(t)
	impostor, target := vtSiblingFiles(t, ref, false)
	var thread vtEntry
	for _, e := range ref {
		if e.isThread() && e.keyParent() == target.rec.CNID {
			thread = e
		}
	}
	if thread.leaf == 0 || thread.leaf == impostor.leaf || thread.leaf == target.leaf {
		t.Fatalf("thread of CNID %d is in leaf %d, which this test needs apart from leaves %d and %d",
			target.rec.CNID, thread.leaf, impostor.leaf, target.leaf)
	}
	img := buildValidCatalogImage(t)
	claimCNID(vtNode(img, impostor.leaf), impostor.slot, target.rec.CNID)
	lo := fixtureCatalogBase + int64(thread.leaf)*int64(validTreeNodeSize)
	r := &faultyReaderAt{inner: bytes.NewReader(img), lo: lo, hi: lo + int64(validTreeNodeSize)}
	vol, err := Open(r)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	r.armed.Store(true)

	rec, err := vol.OpenCNID(target.rec.CNID)
	if msg := lookupBroken(fmt.Sprintf("OpenCNID(%d)", target.rec.CNID), rec, err, identityOf(target.rec)); msg != "" {
		t.Error(msg)
	}
}

// TestOpenPathRefusesASiblingRenamedOntoIt: a sibling earlier in the same leaf
// whose key name was damaged into the record's own. A key is unique only while
// it is whole, and the lookup took the first key that matched.
func TestOpenPathRefusesASiblingRenamedOntoIt(t *testing.T) {
	impostor, target := vtSiblingFiles(t, vtReference(t), true)
	img := buildValidCatalogImage(t)
	renameKey(t, vtNode(img, impostor.leaf), impostor.slot, target.rec.Name)
	vol := openImage(t, img)

	rec, err := vol.OpenPath(target.path)
	if msg := lookupBroken(fmt.Sprintf("OpenPath(%q)", target.path), rec, err, identityOf(target.rec)); msg != "" {
		t.Error(msg)
	}
}

// TestOpenPathRefusesAClaimItCannotCheck: a sibling in an earlier leaf whose
// key name was damaged into the record's own, with the record's own leaf
// unreadable. The lookup took the first name that matched and never reached
// the leaf it could not read, which could hold, and here does hold, the
// record the path names.
func TestOpenPathRefusesAClaimItCannotCheck(t *testing.T) {
	impostor, target := vtSiblingFiles(t, vtReference(t), false)
	img := buildValidCatalogImage(t)
	renameKey(t, vtNode(img, impostor.leaf), impostor.slot, target.rec.Name)
	lo := fixtureCatalogBase + int64(target.leaf)*int64(validTreeNodeSize)
	r := &faultyReaderAt{inner: bytes.NewReader(img), lo: lo, hi: lo + int64(validTreeNodeSize)}
	vol, err := Open(r)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	r.armed.Store(true)

	rec, err := vol.OpenPath(target.path)
	if msg := lookupBroken(fmt.Sprintf("OpenPath(%q)", target.path), rec, err, identityOf(target.rec)); msg != "" {
		t.Error(msg)
	}
}

// lnkRecordIndex is where the record filed under key sits in the link
// fixture's leaf records.
func lnkRecordIndex(tb testing.TB, recs [][]byte, key []byte) int {
	tb.Helper()
	for i, r := range recs {
		if bytes.HasPrefix(r, key) {
			return i
		}
	}
	tb.Fatalf("the link fixture files no record under key % x", key)
	return 0
}

// insertRecords puts more before recs[at].
func insertRecords(recs [][]byte, at int, more ...[]byte) [][]byte {
	out := append([][]byte{}, recs[:at]...)
	out = append(out, more...)
	return append(out, recs[at:]...)
}

// TestHardLinkRefusesAnInodeNamedTwice: two records in the private directory
// answer to one inode name, which only damage makes. Resolution took the first,
// here an empty file in the inode's place, and reported its content as the
// link's.
func TestHardLinkRefusesAnInodeNamedTwice(t *testing.T) {
	const strayCNID = uint32(19)
	img := buildLinkImageWith(t, func(recs [][]byte) [][]byte {
		key := buildCatalogKey(lnkPrivDirCNID, lnkInodeName)
		stray := append(key, buildLinkFileRecord(strayCNID, 0, 0, sIFREG|0644, lnkLinkCount, 0, 0)...)
		return insertRecords(recs, lnkRecordIndex(t, recs, key), stray)
	})
	vol := openImage(t, img)

	rec, err := vol.OpenCNID(lnkHardCNID)
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("OpenCNID of the hard link = CNID %d with a %d-byte fork, %v; want an error wrapping ErrCorrupt",
			rec.CNID, rec.DataFork.LogicalSize, err)
	}
}

// ---------------------------------------------------------------------------
// HFS-30: a key that sorts back does not end a keyed search early
// ---------------------------------------------------------------------------

// TestKeyedSearchPastAKeyThatSortsBack: HFS-25 with the damaged key filed
// under a parent before the folder's own instead of after it. The search took
// any key outside the folder for the end of its run, and the keys after this
// one ascend from it, so the check HFS-25 added confirmed the end: the folder's
// later files were absent to a lookup and missing from its listing, with no
// error.
func TestKeyedSearchPastAKeyThatSortsBack(t *testing.T) {
	checkSearchPastDamagedKeyParent(t, rootFolderCNID)
}

// ---------------------------------------------------------------------------
// HFS-31: a search's end is checked in the volume's order, not by code unit
// ---------------------------------------------------------------------------

// TestKeyedSearchKeepsTheVolumesNameOrder: names in a case-insensitive catalog
// sort as the volume folds them, not by UTF-16 code unit. The check that a
// search ended where it should compared the names after its end by code unit,
// so a sound folder whose names sort differently by case made every search
// that ended just ahead of it fall back to reading the whole catalog.
func TestKeyedSearchKeepsTheVolumesNameOrder(t *testing.T) {
	ref := vtReference(t)
	var listed uint32
	var cased vtEntry
	for i := 0; i+3 < len(ref) && listed == 0; i++ {
		last, thread, first, second := ref[i], ref[i+1], ref[i+2], ref[i+3]
		if last.rec.Type != CatalogRecordFile || thread.rec.Type != CatalogRecordFolderThread || first.isThread() || second.isThread() ||
			first.keyParent() != thread.keyParent() || second.keyParent() != thread.keyParent() {
			continue
		}
		listed, cased = last.keyParent(), second
	}
	if listed == 0 {
		t.Fatal("the valid tree has no folder whose run is followed by another folder with two children")
	}
	img := buildValidCatalogImage(t)
	// Upper case sorts ahead of lower by code unit, and with it folded this
	// name still sorts after the one before it, as the volume needs.
	renameKey(t, vtNode(img, cased.leaf), cased.slot, strings.ToUpper(cased.rec.Name))
	vol := openImage(t, img)

	var want, got []uint32
	for _, e := range ref {
		if !e.isThread() && e.keyParent() == listed {
			want = append(want, e.rec.CNID)
		}
	}
	if err := vol.WalkDirCNID(listed, func(d DirEntry) error {
		got = append(got, d.CNID)
		return nil
	}); err != nil {
		t.Fatalf("WalkDirCNID(%d): %v", listed, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("WalkDirCNID(%d) listed %v, want %v", listed, got, want)
	}
	if a := vol.Anomalies(); len(a) != 0 {
		t.Errorf("a sound catalog recorded %+v: the search fell back to a full read", a)
	}
}

// ---------------------------------------------------------------------------
// HFS-32: the hard-link store is the folder Apple's name names
// ---------------------------------------------------------------------------

// TestHardLinkStoreIsFoundByItsOwnName: a sound volume with a folder of its
// user's at the root whose name contains "HFS+ Private". The store was the
// first root folder whose name contained that text. On HFS+ the store's four
// leading NULs fold to 0xFFFF and sort after every other name, so the user's
// folder came first, and a hard link resolved to a file of the same name in
// it.
func TestHardLinkStoreIsFoundByItsOwnName(t *testing.T) {
	const (
		decoyCNID      = uint32(17)
		decoyInodeCNID = uint32(18)
		decoyName      = "HFS+ Private notes"
	)
	img := buildLinkImageWith(t, func(recs [][]byte) [][]byte {
		recs = insertRecords(recs, lnkRecordIndex(t, recs, buildCatalogKey(rootFolderCNID, lnkPrivDirName)),
			append(buildCatalogKey(rootFolderCNID, decoyName), buildFolderRecord(decoyCNID, 1)...))
		return insertRecords(recs, lnkRecordIndex(t, recs, buildCatalogKey(lnkInodeCNID, "")),
			append(buildCatalogKey(decoyCNID, ""),
				buildThreadRecord(catalogRecordFolderThread, rootFolderCNID, decoyName)...),
			append(buildCatalogKey(decoyCNID, lnkInodeName),
				buildLinkFileRecord(decoyInodeCNID, 0, 0, sIFREG|0644, 1, 0, 0)...),
			append(buildCatalogKey(decoyInodeCNID, ""),
				buildThreadRecord(catalogRecordFileThread, decoyCNID, lnkInodeName)...))
	})
	vol := openImage(t, img)

	rec, err := vol.OpenCNID(lnkHardCNID)
	if want := uint64(len(lnkInodePayload())); err != nil || rec.DataFork.LogicalSize != want {
		t.Errorf("OpenCNID of the hard link = CNID %d with a %d-byte fork, %v; want the inode's %d bytes",
			rec.CNID, rec.DataFork.LogicalSize, err, want)
	}
}

// TestWalkPathsNamesTwoThreadsForWhatTheyAre: a folder with a second thread
// record beside its own, as damage to another thread's key makes. The folder
// is filed under a parent with a higher CNID, so the walk meets its file
// before the record that places it and climbs through its thread. The climb
// refuses, as it must, but the walk reported that as read-error, a node that
// could not be read, when every node read. Two records under one key are
// bad-record, and the error says where both are.
func TestWalkPathsNamesTwoThreadsForWhatTheyAre(t *testing.T) {
	img := buildMovedDirImageWith(t, false, func(entries []catalogEntry) []catalogEntry {
		for i, e := range entries {
			if bytes.Equal(e.key, buildCatalogKey(movedInnerCNID, "")) {
				second := catalogEntry{e.key, buildThreadRecord(catalogRecordFolderThread, rootFolderCNID, "elsewhere")}
				return append(entries[:i+1], append([]catalogEntry{second}, entries[i+1:]...)...)
			}
		}
		t.Fatal("the moved tree files no thread for its inner folder")
		return nil
	})
	vol := openImage(t, img)

	if p, err := vol.PathForCNID(movedFileCNID); !errors.Is(err, ErrCorrupt) {
		t.Errorf("PathForCNID of the file = %q, %v; want an error wrapping ErrCorrupt for two threads", p, err)
	}

	heard := 0
	err := vol.WalkPathsWithOptions(context.Background(), WalkOptions{
		OnSkip: func(_ string, at SkipLocation, reason SkipReason, err error) error {
			if at.CNID != movedFileCNID {
				return nil
			}
			heard++
			if reason != SkipBadRecord || !errors.Is(err, ErrCorrupt) {
				t.Errorf("OnSkip(%+v, %s, %v): want bad-record wrapping ErrCorrupt", at, reason, err)
			}
			return nil
		},
	}, func(string, CatalogRecord) error { return nil })
	if err != nil {
		t.Fatalf("lenient WalkPathsWithOptions: %v", err)
	}
	if heard != 1 {
		t.Errorf("OnSkip heard the file %d times, want once: its folder has two threads", heard)
	}
}

// ---------------------------------------------------------------------------
// HFS-34: a search checks the leaf before the one it lands on
// ---------------------------------------------------------------------------

// TestKeyedSearchPlacesTheLeafItLandsOn: descent sent past the leaf that holds
// its target, onto one whose first key sorts at or before the target only
// because it was damaged, or onto one the header calls the first leaf. The
// landing check asked no more of the leaf than that, and the scan went on from
// there calling every record in the leaves before it absent: with the root
// moved, the root folder listed no entries and returned no error. Each case is
// two damaged bytes, the most the fuzz targets make; FuzzLookups found the
// first.
func TestKeyedSearchPlacesTheLeafItLandsOn(t *testing.T) {
	ref := vtReference(t)
	children := make(map[uint32]map[string]bool)
	for _, e := range ref {
		if e.isThread() || e.path == "" || e.rec.CNID == rootFolderCNID {
			continue
		}
		if children[e.rec.ParentCNID] == nil {
			children[e.rec.ParentCNID] = make(map[string]bool)
		}
		children[e.rec.ParentCNID][e.rec.Name] = true
	}
	// A folder's thread with one of the folder's own children after it in a
	// leaf that is not the first. Descent for the thread's key lands on that
	// leaf, so damage that sends it to the next one hides the child from a
	// listing and a lookup, not only the thread.
	var thread vtEntry
	for i, e := range ref[:len(ref)-1] {
		next := ref[i+1]
		if e.rec.Type == CatalogRecordFolderThread && e.leaf > packedFirstLeaf &&
			next.leaf == e.leaf && next.keyParent() == e.rec.ThreadCNID {
			thread = e
			break
		}
	}
	if thread.leaf == 0 {
		t.Fatal("the valid tree has no folder thread with a child after it in a later leaf")
	}
	landing := thread.leaf + 1
	sortFirst := func(img []byte) { setKeyParent(vtNode(img, landing), 0, 0) }
	header := func(img []byte) []byte { return img[fixtureCatalogBase+btreeNodeDescSize:] }

	cases := []struct {
		name    string
		damage  func(img []byte)
		damaged bool // whether the landing leaf's first record was damaged
	}{
		{"root moved onto a leaf whose first key sorts first", func(img []byte) {
			binary.BigEndian.PutUint32(header(img)[btHdrRootNode:], landing)
			sortFirst(img)
		}, true},
		{"root and first leaf moved onto one leaf", func(img []byte) {
			binary.BigEndian.PutUint32(header(img)[btHdrRootNode:], landing)
			binary.BigEndian.PutUint32(header(img)[btHdrFirstLeafNode:], landing)
		}, false},
		{"index entry sent to the next leaf, whose first key sorts first", func(img []byte) {
			idx := vtNode(img, packedIndexNode)
			binary.BigEndian.PutUint32(idx[hfsPlusBodyAt(idx, int(thread.leaf-packedFirstLeaf)):], landing)
			sortFirst(img)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := buildValidCatalogImage(t)
			tc.damage(img)
			vol := openImage(t, img)
			var lost vtEntry // the record whose key the damage moved, if any
			for _, e := range ref {
				if tc.damaged && e.leaf == landing && e.slot == 0 {
					lost = e
				}
			}
			for _, e := range ref {
				if e.isThread() || e.path == "" || e == lost {
					continue
				}
				checkPlacedLookups(t, vol, e, children[e.rec.CNID], lost.rec.Name)
			}
		})
	}
}

// checkPlacedLookups fails t if a lookup of e, or a listing of it when it is a
// folder, calls something on the volume absent or answers wrongly without an
// error. want is the folder's children; moved names one whose key damage moved
// out of the folder, which a listing may leave out.
func checkPlacedLookups(t *testing.T, vol *Volume, e vtEntry, want map[string]bool, moved string) {
	t.Helper()
	id := identityOf(e.rec)
	rec, err := vol.OpenCNID(e.rec.CNID)
	if msg := lookupBroken(fmt.Sprintf("OpenCNID(%d)", e.rec.CNID), rec, err, id); msg != "" {
		t.Error(msg)
	}
	rec, err = vol.OpenPath(e.path)
	if msg := lookupBroken(fmt.Sprintf("OpenPath(%q)", e.path), rec, err, id); msg != "" {
		t.Error(msg)
	}
	if p, err := vol.PathForCNID(e.rec.CNID); errors.Is(err, ErrNotFound) || (err == nil && p != e.path) {
		t.Errorf("PathForCNID(%d) = %q, %v; want %q", e.rec.CNID, p, err, e.path)
	}
	if e.rec.Type != CatalogRecordFolder {
		return
	}
	entries, err := vol.ReadDirCNID(e.rec.CNID)
	if errors.Is(err, ErrNotFound) {
		t.Errorf("ReadDirCNID(%d) called the folder absent: %v", e.rec.CNID, err)
		return
	}
	if err != nil {
		return
	}
	got := make(map[string]bool, len(entries))
	for _, d := range entries {
		got[d.Name] = true
	}
	delete(got, moved)
	expected := make(map[string]bool, len(want))
	for name := range want {
		expected[name] = true
	}
	delete(expected, moved)
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("ReadDirCNID(%d) listed %d entries and no error, want %d", e.rec.CNID, len(got), len(expected))
	}
}
