package libhfs

import (
	"sort"
)

// extractNodeRecords returns the live records of a B-tree node, salvaging what
// it can from a damaged one and saying nothing about what it could not.
// [nodeRecordSlots] is the form that says.
func extractNodeRecords(node []byte, desc BTreeNodeDescriptor) [][]byte {
	slots, _, err := nodeRecordSlots(node, desc)
	if err != nil || len(slots) == 0 {
		return nil
	}
	out := make([][]byte, len(slots))
	for i, s := range slots {
		out[i] = s.raw
	}
	return out
}

// recordSlot is one live record of a node and the offset-table slot it came
// from. The slot is what places the record in key order.
type recordSlot struct {
	slot int
	raw  []byte
}

// nodeRecordSlots returns the live records of a B-tree node in on-disk order,
// the slots it had to drop, and an error when the offset table itself is
// unusable.
//
// The offset array holds NumRecords+1 entries. The final entry marks the start
// of the node's free space, which is NOT a record — it is the region records
// are deleted into. HFS+ does not zero it, so it routinely still holds an
// intact copy of a deleted record's bytes. Returning it as a record made
// deleted files reappear in live directory listings and inflated the volume's
// file and folder counts; on the corpus image, 36 such regions decoded as
// valid catalog records.
//
// Those bytes are recoverable evidence and are the intended source for the
// node-slack recovery pass in deleted.go, but they must be surfaced
// deliberately through the deleted-record API rather than leaking into live
// results.
//
// Out-of-order offsets are tolerated, and a slot whose offset lies outside the
// records or repeats another's is dropped rather than failing the node:
// damaged nodes are normal on forensic images, and salvaging what parses beats
// discarding the node. A dropped slot is still a lost record, which is why it
// is returned rather than skipped.
func nodeRecordSlots(node []byte, desc BTreeNodeDescriptor) ([]recordSlot, []int, error) {
	offs, err := parseNodeRecordOffsets(node, desc.NumRecords)
	if err != nil {
		return nil, nil, err
	}

	// Records end where free space begins.
	limit := len(node)
	if n := int(desc.NumRecords); n < len(offs) {
		if fo := int(offs[n]); fo >= btreeNodeDescSize && fo <= len(node) {
			limit = fo
		}
	}

	type start struct{ slot, at int }
	starts := make([]start, 0, desc.NumRecords)
	seen := make(map[int]struct{}, desc.NumRecords)
	var dropped []int
	for i := range int(desc.NumRecords) {
		at := int(offs[i])
		if at < btreeNodeDescSize || at >= limit {
			dropped = append(dropped, i)
			continue
		}
		if _, ok := seen[at]; ok {
			dropped = append(dropped, i)
			continue
		}
		seen[at] = struct{}{}
		starts = append(starts, start{slot: i, at: at})
	}
	// Each record runs to the next one's start, so the starts must be in
	// address order. They are unique, which makes the order total.
	sort.Slice(starts, func(a, b int) bool { return starts[a].at < starts[b].at })

	out := make([]recordSlot, len(starts))
	for i, s := range starts {
		end := limit
		if i+1 < len(starts) {
			end = starts[i+1].at
		}
		out[i] = recordSlot{slot: s.slot, raw: node[s.at:end]}
	}
	return out, dropped, nil
}
